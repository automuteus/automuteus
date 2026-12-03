package bot

import (
	"context"
	"errors"
	"fmt"
	"github.com/automuteus/automuteus/v8/bot/command"
	"github.com/automuteus/automuteus/v8/bot/tokenprovider"
	"github.com/automuteus/automuteus/v8/internal/server"
	"github.com/automuteus/automuteus/v8/pkg/amongus"
	"github.com/automuteus/automuteus/v8/pkg/discord"
	"github.com/automuteus/automuteus/v8/pkg/game"
	"github.com/automuteus/automuteus/v8/pkg/notice"
	"github.com/automuteus/automuteus/v8/pkg/premium"
	"github.com/automuteus/automuteus/v8/pkg/rediskey"
	"github.com/automuteus/automuteus/v8/pkg/settings"
	storageutils "github.com/automuteus/automuteus/v8/pkg/storage"
	"github.com/automuteus/automuteus/v8/pkg/token"
	"github.com/automuteus/automuteus/v8/storage"
	"github.com/bwmarrin/discordgo"
	"log"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type Bot struct {
	version  string
	botToken string
	commit   string
	official bool
	url      string
	// webURL is the public dashboard URL (WEB_URL) that /settings links to.
	webURL string

	// mapping of socket connections to the game connect codes
	ConnsToGames map[string]string

	StatusEmojis AlivenessEmojis

	EndGameChannels map[string]chan EndGameMessage

	ChannelsMapLock sync.RWMutex

	PrimarySession *discordgo.Session

	// seams used by the game-event path; see deps.go
	store         GameStateStore
	settings      SettingsSource
	voice         VoiceModifier
	premiumSource PremiumSource
	recorder      GameRecorder
	discord       DiscordClient
	guilds        GuildReader
	metrics       Metrics
	sleep         func(time.Duration)
	log           *slog.Logger
	notices       NoticeSource
	workers       WorkerInventory
	reminders     ReminderStore

	// games this shard is subscribed to, keyed by connect code; guarded by ChannelsMapLock
	activeGameRequests map[string]GameStateRequest

	RedisInterface *RedisInterface

	StorageInterface *storage.StorageInterface

	PostgresInterface *storageutils.PsqlInterface

	logPath string

	captureTimeout int

	// draining is set once shutdown begins; see Drain. inflight counts handlers that must finish before the
	// process exits.
	draining atomic.Bool
	inflight atomic.Int64
}

// MakeBot builds one shard's Bot with its Discord session configured but not yet connected. Start connects it.
// The split matters: the voice provider must be installed (SetTokenProvider) before the gateway opens, because a
// pod adopts its twin's running games within seconds of connecting and mutes through that provider.
// TODO collapse these fields into proper structs?
func MakeBot(version, commit, botToken, url, webURL, emojiGuildID string, numShards, shardID int, redisInterface *RedisInterface, storageInterface *storage.StorageInterface, psql *storageutils.PsqlInterface, logPath string) *Bot {
	dg, err := discordgo.New("Bot " + botToken)
	if err != nil {
		log.Println("error creating Discord session,", err)
		return nil
	}

	if numShards > 1 {
		log.Printf("Identifying to the Discord API with %d total shards, and shard ID=%d\n", numShards, shardID)
		dg.ShardCount = numShards
		dg.ShardID = shardID
	}

	bot := Bot{
		version:      version,
		commit:       commit,
		official:     os.Getenv("AUTOMUTEUS_OFFICIAL") != "",
		url:          url,
		webURL:       webURL,
		ConnsToGames: make(map[string]string),
		StatusEmojis: emptyStatusEmojis(),

		EndGameChannels:    make(map[string]chan EndGameMessage),
		activeGameRequests: make(map[string]GameStateRequest),
		ChannelsMapLock:    sync.RWMutex{},
		PrimarySession:     dg,
		RedisInterface:     redisInterface,
		StorageInterface:   storageInterface,
		PostgresInterface:  psql,
		logPath:            logPath,
		captureTimeout:     GameTimeoutSeconds,
	}
	bot.useProductionDeps(dg, redisInterface, storageInterface, psql)
	// informational includes the reconnect lifecycle and REST rate limits (with retry-after), which are what an
	// outage or a slow mute batch needs explaining; the pure bookkeeping at that level is dropped by the bridge
	dg.LogLevel = discordgo.LogInformational
	installDiscordgoLogger()

	dg.AddHandler(bot.handleVoiceStateChange)
	dg.AddHandler(bot.newGuild(emojiGuildID))
	dg.AddHandler(bot.leaveGuild)
	dg.AddHandler(bot.rateLimitEventCallback)
	// Slash commands
	dg.AddHandler(bot.handleInteractionCreate)

	dg.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		log.Println("Bot is now online according to discord Ready handler")
	})

	dg.Identify.Intents = discordgo.MakeIntent(discordgo.IntentsGuildVoiceStates | discordgo.IntentsGuilds)
	configureStateTracking(dg)

	bot.botToken = botToken

	return &bot
}

func (bot *Bot) InitTokenProvider(tp *tokenprovider.TokenProvider) {
	tp.Init(bot.RedisInterface.client, bot.PrimarySession)
}

// Start identifies the shard to Discord and begins serving: platform events, game discovery, and the status line.
// The voice provider must already be installed; see MakeBot.
func (bot *Bot) Start() error {
	if bot.voice == nil {
		return errors.New("bot started without a voice provider; call SetTokenProvider first")
	}
	dg := bot.PrimarySession
	token.WaitForToken(bot.RedisInterface.client, bot.botToken)
	token.LockForToken(bot.RedisInterface.client, bot.botToken)
	// Open a websocket connection to Discord and begin listening.
	if err := dg.Open(); err != nil {
		return fmt.Errorf("could not connect to the Discord gateway: %w", err)
	}

	log.Println("Finished identifying to the Discord API. Now ready for incoming events")

	go bot.listenForNotices(notice.Subscribe(ctx, bot.RedisInterface.client))
	go bot.discoverGames()

	listeningTo := os.Getenv("AUTOMUTEUS_LISTENING")
	if listeningTo == "" {
		listeningTo = "/help"
	}

	// pretty sure this needs to happen per-shard
	status := &discordgo.UpdateStatusData{
		IdleSince: nil,
		Activities: []*discordgo.Activity{&discordgo.Activity{
			Name: listeningTo,
			Type: discordgo.ActivityTypeListening,
		}},
		AFK:    false,
		Status: "",
	}
	if err := dg.UpdateStatusComplex(*status); err != nil {
		log.Println(err)
	}

	return nil
}

func (bot *Bot) Close() {
	bot.PrimarySession.Close()
	bot.RedisInterface.Close()
}

var EmojiLock = sync.Mutex{}

func (bot *Bot) newGuild(emojiGuildID string) func(s *discordgo.Session, m *discordgo.GuildCreate) {
	return func(s *discordgo.Session, m *discordgo.GuildCreate) {
		gid, err := strconv.ParseUint(m.Guild.ID, 10, 64)
		if err != nil {
			log.Println(err)
		}

		go func() {
			_, err = bot.PostgresInterface.EnsureGuildExists(gid, m.Guild.Name)
			if err != nil {
				log.Println(err)
			}
		}()

		log.Printf("Added to new Guild, id %s, name %s", m.Guild.ID, m.Guild.Name)
		bot.RedisInterface.AddUniqueGuildCounter(m.Guild.ID)

		if emojiGuildID == "" {
			log.Println("[This is not an error] No explicit guildID provided for emojis; using the current guild default")
			emojiGuildID = m.Guild.ID
		}
		// only check/add emojis to the server denoted for emojis, OR, this server that we picked as a fallback above ^
		uploadMissingEmojis := emojiGuildID == m.Guild.ID

		EmojiLock.Lock()
		// only add the emojis if they haven't been added already. Saves api calls for bots in guilds
		if bot.StatusEmojis.isEmpty() {
			allEmojis, err := s.GuildEmojis(emojiGuildID)
			if err != nil {
				log.Println(err)
			} else {
				bot.verifyEmojis(s, emojiGuildID, true, allEmojis, uploadMissingEmojis)
				bot.verifyEmojis(s, emojiGuildID, false, allEmojis, uploadMissingEmojis)
			}
		}
		EmojiLock.Unlock()

		games := bot.RedisInterface.LoadAllActiveGames(m.Guild.ID)

		for _, connCode := range games {
			gsr := GameStateRequest{
				GuildID:     m.Guild.ID,
				ConnectCode: connCode,
			}
			if bot.attachToGame(gsr, server.AdoptGuildCreate) {
				log.Println("Resubscribing to Redis events for an old game: " + connCode)
			}
		}
	}
}

func (bot *Bot) leaveGuild(_ *discordgo.Session, m *discordgo.GuildDelete) {
	if m.Unavailable {
		return
	} // A temporary Discord outage is not a guild removal.
	bot.RedisInterface.LeaveUniqueGuildCounter(m.ID)
	if bot.RedisInterface.leftForInactivity(m.ID) {
		// The guild did not ask the bot to go, so its settings wait for it to invite the bot back.
		log.Println("Bot left inactive Guild " + m.ID)
		return
	}
	log.Println("Bot was removed from Guild " + m.ID)

	err := bot.StorageInterface.DeleteGuildSettings(m.ID)
	if err != nil {
		log.Println(err)
	}
}

func (bot *Bot) forceEndGame(gsr GameStateRequest) {
	// lock because we don't want anyone else modifying while we delete
	lock, dgs := bot.store.GetDiscordGameStateAndLock(gsr)

	for lock == nil {
		lock, dgs = bot.store.GetDiscordGameStateAndLock(gsr)
	}

	deleted := dgs.DeleteGameStateMsg(bot.discord, true)
	if deleted {
		bot.metrics.RecordDiscordRequests(server.MessageCreateDelete, 1)
	}

	bot.store.SetDiscordGameState(dgs, lock)

	bot.store.RemoveOldGame(dgs.GuildID, dgs.ConnectCode)

	// Note, this shouldn't be necessary with the TTL of the keys, but it can't hurt to clean up...
	bot.store.DeleteDiscordGameState(dgs)
}

func MessageDeleteWorker(s DiscordClient, msgChannelID, msgID string, waitDur time.Duration) {
	log.Printf("Message worker is sleeping for %s before deleting message", waitDur.String())
	time.Sleep(waitDur)
	err := s.ChannelMessageDelete(msgChannelID, msgID)
	if err != nil {
		log.Println(err)
	}
}

func (bot *Bot) RefreshGameStateMessage(gsr GameStateRequest, sett *settings.GuildSettings) bool {
	lock, dgs := bot.store.GetDiscordGameStateAndLock(gsr)
	for lock == nil {
		lock, dgs = bot.store.GetDiscordGameStateAndLock(gsr)
	}

	// don't try to edit this message, because we're about to delete it
	RemovePendingDGSEdit(dgs.GameStateMsg.MessageID)

	// note, this checks the variables being set, not whether or not the actual Discord message still exists
	gameExists := dgs.GameStateMsg.Exists()
	if !gameExists {
		bot.store.SetDiscordGameState(nil, lock) // only releases the lock
		return false                             // no-op; no active game to refresh
	}

	deleted := dgs.DeleteGameStateMsg(bot.discord, false) // delete the old message
	created := dgs.CreateMessage(bot.discord, bot.statusContent(dgs, sett), dgs.GameStateMsg.MessageChannelID, dgs.GameStateMsg.LeaderID)

	if deleted && created {
		bot.metrics.RecordDiscordRequests(server.MessageCreateDelete, 2)
	} else if deleted || created {
		bot.metrics.RecordDiscordRequests(server.MessageCreateDelete, 1)
	}

	bot.store.SetDiscordGameState(dgs, lock)
	// if for whatever reason the message failed to create, this would catch it
	return dgs.GameStateMsg.Exists()
}

func (bot *Bot) getInfo() command.BotInfo {
	ctx := context.Background()
	activeGames := rediskey.GetActiveGames(ctx, bot.RedisInterface.client, GameTimeoutSeconds)

	totalGuilds, err := rediskey.CountGuilds(ctx, bot.RedisInterface.client, bot.PostgresInterface.Pool)
	if err != nil {
		log.Println(err)
	}

	totalUsers, err := rediskey.CountTotalUsers(ctx, bot.RedisInterface.client, bot.PostgresInterface.Pool)
	if err != nil {
		log.Println(err)
	}
	totalGames, err := rediskey.CountTotalGames(ctx, bot.RedisInterface.client, bot.PostgresInterface.Pool)
	if err != nil {
		log.Println(err)
	}
	return command.BotInfo{
		Version:     bot.version,
		Commit:      bot.commit,
		ShardID:     bot.PrimarySession.ShardID,
		ShardCount:  bot.PrimarySession.ShardCount,
		TotalGuilds: totalGuilds,
		ActiveGames: activeGames,
		TotalUsers:  totalUsers,
		TotalGames:  totalGames,
	}
}

func linkPlayer(redis *RedisInterface, dgs *GameState, userID, color string) (command.LinkStatus, error) {
	var auData amongus.PlayerData
	found := false
	if game.IsColorString(color) {
		auData, found = dgs.GameData.GetByColor(color)
	}
	if found {
		foundID := dgs.AttemptPairingByUserIDs(auData, map[string]interface{}{userID: struct{}{}})
		if foundID != "" {
			err := redis.AddUsernameLink(dgs.GuildID, userID, auData.Name)
			if err != nil {
				log.Println(err)
			}
			// remember the account too, so they're relinked even if they come back under another name
			if auData.FriendCode != "" {
				err = redis.AddUsernameLink(dgs.GuildID, userID, amongus.FriendCodeCacheKey(auData.FriendCode))
				if err != nil {
					log.Println(err)
				}
			}
			return command.LinkSuccess, nil
		} else {
			err := fmt.Sprintf("No player in the current game was found matching %s", discord.MentionByUserID(userID))
			return command.LinkNoPlayer, errors.New(err)
		}
	} else {
		err := fmt.Errorf("no game data found for player %s and color %s", discord.MentionByUserID(userID), color)
		return command.LinkNoGameData, err
	}
}

func unlinkPlayer(dgs *GameState, userID string) command.UnlinkStatus {
	// if we found the player and cleared their data
	success := dgs.ClearPlayerData(userID)
	if success {
		return command.UnlinkSuccess
	} else {
		return command.UnlinkNoPlayer
	}
}

func getTrackingChannel(guild *discordgo.Guild, userID string) string {
	// loop over all the channels in the discord and cross-reference with the one that the .au new author is in
	for _, v := range guild.VoiceStates {
		// if the User who typed au new is in a voice channel
		if v.UserID == userID {
			return v.ChannelID
		}
	}
	return ""
}

func (bot *Bot) newGame(dgs *GameState) (_ command.NewStatus, activeGames int64) {
	if dgs.GameStateMsg.Exists() {
		bot.ChannelsMapLock.RLock()
		v, ok := bot.EndGameChannels[dgs.ConnectCode]
		bot.ChannelsMapLock.RUnlock()
		if ok {
			v <- EndGameMessage{}
		}

		dgs.Reset()
	} else {
		premStatus, days, err := bot.PostgresInterface.GetGuildPremiumStatus(
			context.Background(), bot.official, dgs.GuildID)
		if err != nil {
			log.Println("Error in /newgame get premium:", err)
		}
		premTier := premium.FreeTier
		if !premium.IsExpired(premStatus, days) {
			premTier = premStatus
		}

		// Premium users should always be allowed to start new games; only check the free guilds
		if premTier == premium.FreeTier {
			activeGames = rediskey.GetActiveGames(context.Background(), bot.RedisInterface.client, GameTimeoutSeconds)
			if activeGames > command.DefaultMaxActiveGames {
				return command.NewLockout, activeGames
			}
		}
	}

	dgs.ConnectCode = generateConnectCode(dgs.GuildID)
	dgs.Subscribed = true

	return command.NewSuccess, activeGames
}
