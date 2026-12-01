package bot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/automuteus/automuteus/v8/internal/server"
	"github.com/automuteus/automuteus/v8/pkg/game"
	"github.com/automuteus/automuteus/v8/pkg/lock"
	"github.com/automuteus/automuteus/v8/pkg/premium"
	"github.com/automuteus/automuteus/v8/pkg/rediskey"
	"github.com/bwmarrin/discordgo"
	"github.com/go-redis/redis/v8"
)

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

type lockAttempt struct {
	kind   server.LockKind
	op     string
	result server.LockResult
}

type lockRelease struct {
	kind    server.LockKind
	op      string
	expired bool
}

// recordingLockMetrics keeps every lock observation the store reports.
type recordingLockMetrics struct {
	mu       sync.Mutex
	attempts []lockAttempt
	releases []lockRelease
}

func (r *recordingLockMetrics) RecordLockAttempt(kind server.LockKind, op string, result server.LockResult, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts = append(r.attempts, lockAttempt{kind, op, result})
}

func (r *recordingLockMetrics) RecordLockReleased(kind server.LockKind, op string, _ time.Duration, expired bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releases = append(r.releases, lockRelease{kind, op, expired})
}

// redisStore is the production store on a miniredis server, recording its lock observations.
func redisStore(t *testing.T) (*RedisInterface, *miniredis.Miniredis, *recordingLockMetrics) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	metrics := &recordingLockMetrics{}
	return &RedisInterface{client: client, locks: metrics}, mr, metrics
}

func TestTrackedLock_LogsExpiryOnlyOnce(t *testing.T) {
	store, mr, metrics := redisStore(t)
	buf := captureSlog(t)

	tracked, err := store.obtainLock(server.LockGameState, "k:lock", 250*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	mr.FastForward(time.Second)

	if err := tracked.Release(ctx); err == nil {
		t.Fatal("expected ErrLockNotHeld after expiry")
	}
	// a second release must not log again, record again, or report an error
	if err := tracked.Release(ctx); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if n := strings.Count(buf.String(), "lock expired before release"); n != 1 {
		t.Fatalf("expected 1 expiry log, got %d:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "op=TestTrackedLock_LogsExpiryOnlyOnce") {
		t.Errorf("expiry log does not name the function that held the lock:\n%s", buf.String())
	}
	want := lockRelease{server.LockGameState, "TestTrackedLock_LogsExpiryOnlyOnce", true}
	if len(metrics.releases) != 1 || metrics.releases[0] != want {
		t.Errorf("releases = %+v, want exactly %+v", metrics.releases, want)
	}
}

func TestTrackedLock_DoubleReleaseBeforeExpiryIsSilent(t *testing.T) {
	store, _, metrics := redisStore(t)
	buf := captureSlog(t)

	tracked, err := store.obtainLock(server.LockGameState, "k:lock", 250*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tracked.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tracked.Release(ctx); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected no logs, got:\n%s", buf.String())
	}
	want := lockRelease{server.LockGameState, "TestTrackedLock_DoubleReleaseBeforeExpiryIsSilent", false}
	if len(metrics.releases) != 1 || metrics.releases[0] != want {
		t.Errorf("releases = %+v, want exactly %+v", metrics.releases, want)
	}
}

func TestLockSnowflake_SecondTakerIsRecordedAsContended(t *testing.T) {
	store, _, metrics := redisStore(t)

	first := store.LockSnowflake("event")
	if first == nil {
		t.Fatal("first taker did not get the lock")
	}
	if second := store.LockSnowflake("event"); second != nil {
		t.Fatal("second taker got a lock that is already held")
	}

	const op = "TestLockSnowflake_SecondTakerIsRecordedAsContended"
	want := []lockAttempt{
		{server.LockSnowflake, op, server.LockObtained},
		{server.LockSnowflake, op, server.LockContended},
	}
	if len(metrics.attempts) != 2 || metrics.attempts[0] != want[0] || metrics.attempts[1] != want[1] {
		t.Errorf("attempts = %+v, want %+v", metrics.attempts, want)
	}
}

func TestLockAttempt_UnreachableRedisIsRecordedAsError(t *testing.T) {
	store, mr, metrics := redisStore(t)
	mr.Close()

	if l := store.LockSnowflake("event"); l != nil {
		t.Fatal("got a lock from an unreachable Redis")
	}
	if len(metrics.attempts) != 1 || metrics.attempts[0].result != server.LockError {
		t.Errorf("attempts = %+v, want one error", metrics.attempts)
	}
}

// A state request that resolves to no game used to lock the key ":lock", which every such request in every guild
// shared.
func TestGetDiscordGameStateAndLock_NoGameLocksOnlyItsGuild(t *testing.T) {
	store, mr, metrics := redisStore(t)

	first, _ := store.GetDiscordGameStateAndLock(GameStateRequest{GuildID: "guild-1", TextChannel: "text-1"})
	if first == nil {
		t.Fatal("could not lock a guild with no game")
	}
	if mr.Exists(":lock") {
		t.Fatal("a request with no game took the lock shared by every guild")
	}
	if !mr.Exists(rediskey.NoGameLock("guild-1")) {
		t.Fatalf("expected the guild's own lock, have keys %v", mr.Keys())
	}

	// the first guild still holds its lock; another guild must not have to wait for it
	start := time.Now()
	second, _ := store.GetDiscordGameStateAndLock(GameStateRequest{GuildID: "guild-2", TextChannel: "text-2"})
	if second == nil {
		t.Fatal("a second guild could not lock while the first held its lock")
	}
	if waited := time.Since(start); waited >= LinearBackoffMs*time.Millisecond {
		t.Errorf("second guild waited %s, as if it were contending with the first", waited)
	}

	for _, attempt := range metrics.attempts {
		if attempt.kind != server.LockNoGame || attempt.result != server.LockObtained {
			t.Errorf("attempt = %+v, want an obtained no_game lock", attempt)
		}
	}
	store.SetDiscordGameState(nil, first)
	store.SetDiscordGameState(nil, second)
	if mr.Exists(rediskey.NoGameLock("guild-1")) || mr.Exists(rediskey.NoGameLock("guild-2")) {
		t.Errorf("locks were not released, have keys %v", mr.Keys())
	}
}

func TestGetDiscordGameStateAndLock_ExistingGameLocksThatGame(t *testing.T) {
	store, mr, metrics := redisStore(t)
	dgs := NewDiscordGameState("guild-1")
	dgs.ConnectCode = "ABCDEFGH"
	dgs.VoiceChannel = "voice-1"
	store.SetDiscordGameState(dgs, nil)

	l, got := store.GetDiscordGameStateAndLock(GameStateRequest{GuildID: "guild-1", VoiceChannel: "voice-1"})
	if l == nil || got == nil || got.ConnectCode != "ABCDEFGH" {
		t.Fatalf("lock = %v, state = %+v, want the stored game locked", l, got)
	}
	if !mr.Exists(rediskey.ConnectCodeData("guild-1", "ABCDEFGH") + ":lock") {
		t.Fatalf("expected the game's own lock, have keys %v", mr.Keys())
	}
	if mr.Exists(rediskey.NoGameLock("guild-1")) {
		t.Error("a request that resolved to a game also took the guild's no-game lock")
	}
	if len(metrics.attempts) != 1 || metrics.attempts[0].kind != server.LockGameState {
		t.Errorf("attempts = %+v, want one game_state lock", metrics.attempts)
	}
}

func TestShortFuncName(t *testing.T) {
	for full, want := range map[string]string{
		"github.com/automuteus/automuteus/v8/bot.(*Bot).processTransition":              "processTransition",
		"github.com/automuteus/automuteus/v8/bot.(*Bot).handleInteractionCreate.func1":  "handleInteractionCreate",
		"github.com/automuteus/automuteus/v8/bot.(*Bot).consumeQueue.func2.1":           "consumeQueue",
		"github.com/automuteus/automuteus/v8/bot.(*Bot).handleVoiceStateChange.gowrap1": "handleVoiceStateChange",
		"github.com/automuteus/automuteus/v8/bot.(*Bot).forceEndGame.deferwrap1":        "forceEndGame",
		"github.com/automuteus/automuteus/v8/bot.linkPlayer":                            "linkPlayer",
		"github.com/automuteus/automuteus/v8/bot.Bot.byValue":                           "byValue",
		"main.main":  "main",
		"main.func1": "func1",
		"":           "unknown",
	} {
		if got := shortFuncName(full); got != want {
			t.Errorf("shortFuncName(%q) = %q, want %q", full, got, want)
		}
	}
}

// The op label has to survive the store's own wrappers and the closures callers lock from.
func TestLockCaller_NamesTheFunctionOutsideTheStore(t *testing.T) {
	store, _, metrics := redisStore(t)
	gsr := GameStateRequest{GuildID: "guild-1", TextChannel: "text-1"}

	l, _ := store.GetDiscordGameStateAndLockRetries(gsr, 1)
	store.SetDiscordGameState(nil, l)
	func() {
		l, _ := store.GetDiscordGameStateAndLock(gsr)
		store.SetDiscordGameState(nil, l)
	}()

	if len(metrics.attempts) != 2 {
		t.Fatalf("attempts = %+v, want 2", metrics.attempts)
	}
	for _, attempt := range metrics.attempts {
		if attempt.op != "TestLockCaller_NamesTheFunctionOutsideTheStore" {
			t.Errorf("op = %q, want the test function", attempt.op)
		}
	}
}

// lockSpyStore counts the locks handlers ask a store for, and how many of the state and voice locks came back.
type lockSpyStore struct {
	GameStateStore
	mu            sync.Mutex
	snowflakes    int
	stateLocks    int
	released      int
	voiceLocks    int
	voiceReleased int
	// held is how many state locks are out right now, and maxHeld the most there ever were. A real lock is exclusive:
	// asking for it while it is held waits for the holder's to expire.
	held    int
	maxHeld int
	// voiceBusy makes every voice lock attempt fail, as when another process holds it
	voiceBusy bool
}

type spyVoiceLock struct{ store *lockSpyStore }

func (l spyVoiceLock) Release(context.Context) error {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	l.store.voiceReleased++
	return nil
}

func (s *lockSpyStore) LockVoiceChanges(string, time.Duration) lock.Lock {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.voiceLocks++
	if s.voiceBusy {
		return nil
	}
	return spyVoiceLock{s}
}

type spyLock struct {
	store *lockSpyStore
	done  bool
}

func (l *spyLock) Release(context.Context) error {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	l.store.released++
	if !l.done {
		l.done = true
		l.store.held--
	}
	return nil
}

func (s *lockSpyStore) LockSnowflake(snowflake string) lock.Lock {
	s.mu.Lock()
	s.snowflakes++
	s.mu.Unlock()
	return s.GameStateStore.LockSnowflake(snowflake)
}

func (s *lockSpyStore) GetDiscordGameStateAndLock(gsr GameStateRequest) (lock.Lock, *GameState) {
	s.mu.Lock()
	s.stateLocks++
	s.held++
	if s.held > s.maxHeld {
		s.maxHeld = s.held
	}
	s.mu.Unlock()
	_, dgs := s.GameStateStore.GetDiscordGameStateAndLock(gsr)
	return &spyLock{store: s}, dgs
}

// SetDiscordGameState releases the lock like the Redis store does; the in-memory store ignores it.
func (s *lockSpyStore) SetDiscordGameState(dgs *GameState, l lock.Lock) {
	s.GameStateStore.SetDiscordGameState(dgs, l)
	if l != nil {
		_ = l.Release(ctx)
	}
}

func voiceEvent(channelID, userID string) *discordgo.VoiceStateUpdate {
	return &discordgo.VoiceStateUpdate{VoiceState: &discordgo.VoiceState{
		GuildID: scenarioGuild, ChannelID: channelID, UserID: userID, SessionID: "sess",
	}}
}

// voiceEventWith is voiceEvent for a user Discord reports as server muted and deafened as given.
func voiceEventWith(channelID, userID string, mute, deaf bool) *discordgo.VoiceStateUpdate {
	m := voiceEvent(channelID, userID)
	m.Mute, m.Deaf = mute, deaf
	return m
}

// The bot hears every voice event in every guild it is in, and nearly all of them are in channels with no game.
func TestHandleVoiceStateChange_NoGameTakesNoLocks(t *testing.T) {
	bot, deps := newTestBot(t)
	// a game exists, but in another voice channel
	deps.store.put(runningGame(deps, game.TASKS, inChannel("10", trackedChannel)))
	spy := &lockSpyStore{GameStateStore: deps.store}
	bot.store = spy

	bot.handleVoiceStateChange(nil, voiceEvent("some-other-channel", "11"))
	bot.handleVoiceStateChange(nil, voiceEvent("", "11")) // leaving voice altogether

	if spy.snowflakes != 0 || spy.stateLocks != 0 {
		t.Errorf("took %d snowflake and %d state locks for voice events outside any game", spy.snowflakes, spy.stateLocks)
	}
	if reqs := deps.voice.all(); len(reqs) != 0 {
		t.Errorf("issued voice changes outside any game: %+v", reqs)
	}
}

// After the bot mutes a round of players, Discord reports each of those mutes back as a voice event. In production
// all but a handful of a game's voice events were these, and each one took the game's locks to change nothing.
func TestHandleVoiceStateChange_EventThatNeedsNothingTakesNoLocks(t *testing.T) {
	bot, deps := newTestBot(t)
	mute, deaf := deps.settings.GetVoiceState(true, true, game.TASKS)
	dgs := runningGame(deps, game.TASKS, inChannel("10", trackedChannel))
	addLinkedUser(dgs, "10", "alice", true, mute, deaf)
	addUnlinkedUser(dgs, "20", false, false) // a music bot: known to the game, linked to no player
	deps.store.put(dgs)
	spy := &lockSpyStore{GameStateStore: deps.store}
	bot.store = spy

	bot.handleVoiceStateChange(nil, voiceEventWith(trackedChannel, "10", mute, deaf)) // Discord confirming the bot's mute
	bot.handleVoiceStateChange(nil, voiceEventWith(trackedChannel, "10", !mute, !deaf))
	bot.handleVoiceStateChange(nil, voiceEvent(trackedChannel, "20"))

	if spy.snowflakes != 0 || spy.stateLocks != 0 || spy.voiceLocks != 0 {
		t.Errorf("took %d snowflake, %d state and %d voice locks for events that change nothing",
			spy.snowflakes, spy.stateLocks, spy.voiceLocks)
	}
	if reqs := deps.voice.all(); len(reqs) != 0 {
		t.Errorf("issued voice changes: %+v", reqs)
	}
}

func TestHandleVoiceStateChange_CorrectionTakesEachLockOnceAndReleasesIt(t *testing.T) {
	bot, deps := newTestBot(t)
	dgs := runningGame(deps, game.TASKS, inChannel("10", trackedChannel))
	addLinkedUser(dgs, "10", "alice", true, true, true)
	addLinkedUser(dgs, "11", "bob", true, false, false) // linked, joining the tracked channel mid-round
	deps.store.put(dgs)
	spy := &lockSpyStore{GameStateStore: deps.store}
	bot.store = spy

	bot.handleVoiceStateChange(nil, voiceEvent(trackedChannel, "11"))

	if reqs := deps.voice.all(); len(reqs) != 1 {
		t.Fatalf("voice requests = %+v, want one change for bob", reqs)
	}
	if spy.snowflakes != 1 || spy.stateLocks != 1 || spy.voiceLocks != 1 {
		t.Errorf("took %d snowflake, %d state and %d voice locks, want 1 of each", spy.snowflakes, spy.stateLocks, spy.voiceLocks)
	}
	if spy.released == 0 {
		t.Error("the game's state lock was never released")
	}
	if spy.voiceReleased != 1 {
		t.Errorf("the voice lock was released %d times, want 1", spy.voiceReleased)
	}
}

// Someone the game has never seen has to be added to it, which needs the game's lock but changes nobody's voice.
func TestHandleVoiceStateChange_NewUserIsAddedWithoutTheVoiceLock(t *testing.T) {
	bot, deps := newTestBot(t)
	dgs := runningGame(deps, game.TASKS, inChannel("10", trackedChannel))
	addLinkedUser(dgs, "10", "alice", true, true, true)
	deps.store.put(dgs)
	if err := deps.guilds.MemberAdd(&discordgo.Member{GuildID: scenarioGuild, User: &discordgo.User{ID: "12", Username: "carol"}}); err != nil {
		t.Fatal(err)
	}
	spy := &lockSpyStore{GameStateStore: deps.store}
	bot.store = spy

	bot.handleVoiceStateChange(nil, voiceEvent(trackedChannel, "12"))

	if _, err := deps.store.get().GetUser("12"); err != nil {
		t.Errorf("the new user was not added to the game: %v", err)
	}
	if spy.stateLocks != 1 || spy.released == 0 {
		t.Errorf("took %d state locks and released %d, want the game locked once and released", spy.stateLocks, spy.released)
	}
	if spy.voiceLocks != 0 {
		t.Errorf("took %d voice locks to add a user", spy.voiceLocks)
	}

	// now that the game knows them, the same event settles without a lock
	bot.handleVoiceStateChange(nil, voiceEvent(trackedChannel, "12"))
	if spy.stateLocks != 1 {
		t.Errorf("took %d state locks, want no more once the user is known", spy.stateLocks)
	}
}

// A correction that cannot get the voice lock is dropped whole: recording the intent without issuing the change would
// make every later event for that user look already handled.
func TestHandleVoiceStateChange_BusyVoiceLockLeavesTheGameUntouched(t *testing.T) {
	bot, deps := newTestBot(t)
	dgs := runningGame(deps, game.TASKS, inChannel("10", trackedChannel))
	addLinkedUser(dgs, "10", "alice", true, true, true)
	addLinkedUser(dgs, "11", "bob", true, false, false)
	deps.store.put(dgs)
	spy := &lockSpyStore{GameStateStore: deps.store, voiceBusy: true}
	bot.store = spy

	bot.handleVoiceStateChange(nil, voiceEvent(trackedChannel, "11"))

	if reqs := deps.voice.all(); len(reqs) != 0 {
		t.Errorf("issued voice changes without the voice lock: %+v", reqs)
	}
	if u, _ := deps.store.get().GetUser("11"); u.ShouldBeMute || u.ShouldBeDeaf {
		t.Errorf("recorded an intent that was never issued: %+v", u)
	}
	if spy.stateLocks != 1 || spy.released == 0 {
		t.Errorf("took %d state locks and released %d, want the game locked once and released", spy.stateLocks, spy.released)
	}
}

// Most rounds change nobody: a repeated phase, or a player event that leaves everyone as they were.
func TestHandleTrackedMembers_RoundWithNoChangesTakesNoVoiceLock(t *testing.T) {
	bot, deps := newTestBot(t)
	mute, deaf := deps.settings.GetVoiceState(true, true, game.TASKS)
	dgs := runningGame(deps, game.TASKS, inChannel("10", trackedChannel))
	addLinkedUser(dgs, "10", "alice", true, mute, deaf)
	deps.store.put(dgs)
	spy := &lockSpyStore{GameStateStore: deps.store}
	bot.store = spy

	bot.handleTrackedMembers(deps.settings, premium.FreeTier, 2, NoPriority, GameStateRequest{GuildID: scenarioGuild, ConnectCode: scenarioConnectCode})

	if reqs := deps.voice.all(); len(reqs) != 0 {
		t.Fatalf("voice requests = %+v, want none: the test needs a round with nothing to change", reqs)
	}
	if spy.voiceLocks != 0 {
		t.Errorf("took %d voice locks for a round with no changes", spy.voiceLocks)
	}
}

func TestHandleTrackedMembers_RoundWithChangesReleasesTheVoiceLock(t *testing.T) {
	// alice is alive and bob is dead, so each priority splits the round differently; each split releases the lock
	// in its own branch
	for name, tc := range map[string]struct {
		priority HandlePriority
		bobAlive bool
		requests int
	}{
		"all at once":          {NoPriority, false, 1},
		"alive first":          {AlivePriority, false, 2},
		"dead first":           {DeadPriority, false, 2},
		"everyone is priority": {AlivePriority, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			bot, deps := newTestBot(t)
			dgs := runningGame(deps, game.DISCUSS, inChannel("10", trackedChannel), inChannel("11", trackedChannel))
			addLinkedUser(dgs, "10", "alice", true, true, true)
			addLinkedUserWithColor(dgs, "11", "bob", game.Blue, tc.bobAlive, !tc.bobAlive, true)
			deps.store.put(dgs)
			spy := &lockSpyStore{GameStateStore: deps.store}
			bot.store = spy

			bot.handleTrackedMembers(deps.settings, premium.FreeTier, 0, tc.priority, GameStateRequest{GuildID: scenarioGuild, ConnectCode: scenarioConnectCode})

			if reqs := deps.voice.all(); len(reqs) != tc.requests {
				t.Fatalf("voice requests = %+v, want %d", reqs, tc.requests)
			}
			if spy.voiceLocks != 1 || spy.voiceReleased != 1 {
				t.Errorf("took %d voice locks and released %d, want 1 and 1", spy.voiceLocks, spy.voiceReleased)
			}
		})
	}
}

// An unreadable game is not a missing game, but the handler cannot act on it either, and must not take locks to try.
func TestHandleVoiceStateChange_UnreadableGameTakesNoLocks(t *testing.T) {
	bot, deps := newTestBot(t)
	spy := &lockSpyStore{GameStateStore: lifecycleReadStore{GameStateStore: deps.store, read: func(GameStateRequest) (*GameState, error) {
		return nil, errors.New("temporary Redis failure")
	}}}
	bot.store = spy

	bot.handleVoiceStateChange(nil, voiceEvent(trackedChannel, "10"))

	if spy.snowflakes != 0 || spy.stateLocks != 0 {
		t.Errorf("took %d snowflake and %d state locks after a failed read", spy.snowflakes, spy.stateLocks)
	}
	if !strings.Contains(deps.logs.String(), "failed to read game for voice state change") {
		t.Errorf("failed read was not logged:\n%s", deps.logs.String())
	}
}

// /refresh in a channel with no game used to return still holding the lock, leaving it to expire.
func TestRefreshGameStateMessage_NoGameReleasesItsLock(t *testing.T) {
	bot, deps := newTestBot(t)
	spy := &lockSpyStore{GameStateStore: deps.store}
	bot.store = spy

	if bot.RefreshGameStateMessage(GameStateRequest{GuildID: scenarioGuild, TextChannel: scenarioTextChannel}, deps.settings) {
		t.Fatal("refreshed a status message in a channel with no game")
	}
	if spy.stateLocks != 1 || spy.released != 1 {
		t.Errorf("took %d state locks and released %d, want 1 and 1", spy.stateLocks, spy.released)
	}
}

// Replacing a status message takes the game's lock. processPlayer used to ask for the replacement while holding that
// lock itself, so in production each one sat for 250ms until processPlayer's lock expired under it.
func TestProcessPlayer_ReplacesAStaleStatusMessageOnlyAfterReleasingTheLock(t *testing.T) {
	s := newPlayerScenario(t, game.LOBBY, func(dgs *GameState) {
		dgs.GameStateMsg.CreationTimeUnix = time.Now().Add(-2 * time.Hour).Unix()
	})
	spy := &lockSpyStore{GameStateStore: s.deps.store}
	s.bot.store = spy

	s.send(game.Player{Action: game.JOINED, Name: "alice", Color: game.Red})

	if len(s.deps.discord.deleted) != 1 {
		t.Fatalf("deleted = %v, want the stale status message replaced", s.deps.discord.deleted)
	}
	if spy.maxHeld != 1 {
		t.Errorf("%d game locks were held at once, want 1: the replacement asked for a lock its caller still held", spy.maxHeld)
	}
	if spy.held != 0 {
		t.Errorf("%d game locks were never released", spy.held)
	}
}
