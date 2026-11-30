package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/automuteus/automuteus/v8/internal/server"
	"github.com/automuteus/automuteus/v8/pkg/lock"
	"github.com/automuteus/automuteus/v8/pkg/rediskey"
	"github.com/automuteus/automuteus/v8/storage"
	"github.com/bsm/redislock"
	"github.com/bwmarrin/discordgo"
	"github.com/go-redis/redis/v8"
	"log"
	"strings"
	"time"
)

var ctx = context.Background()

const LockTimeoutMs = 250
const LinearBackoffMs = 100
const MaxRetries = 10
const SnowflakeLockMs = 3000

// 15 minute timeout
const GameTimeoutSeconds = rediskey.ActiveGameTimeoutSeconds

type RedisInterface struct {
	client *redis.Client
	// locks receives lock timings; nil records nothing. Init points it at server.DefaultMetrics.
	locks LockMetrics
}

func (redisInterface *RedisInterface) Init(params interface{}) error {
	redisParams := params.(storage.RedisParameters)
	rdb := redis.NewClient(&redis.Options{
		Addr:     redisParams.Addr,
		Username: redisParams.Username,
		Password: redisParams.Password,
		DB:       0, // use default DB
	})
	redisInterface.client = rdb
	redisInterface.locks = server.DefaultMetrics
	return nil
}

func (bot *Bot) refreshGameLiveness(code string) {
	t := time.Now()
	bot.RedisInterface.client.ZAdd(ctx, rediskey.ActiveGamesZSet, &redis.Z{
		Score:  float64(t.Unix()),
		Member: code,
	})
	before := t.Add(-time.Second * GameTimeoutSeconds)
	go bot.RedisInterface.client.ZRemRangeByScore(context.Background(), rediskey.ActiveGamesZSet, "-inf", fmt.Sprintf("%d", before.Unix()))
}

// rateLimitEventCallback records a 429 from Discord's REST API. discordgo sleeps for retry_after and retries the
// request on its own; this is the only place the wait, the bucket, and the URL are visible.
func (bot *Bot) rateLimitEventCallback(_ *discordgo.Session, rl *discordgo.RateLimit) {
	l := bot.log.With("component", "discordgo", "url", rl.URL)
	if rl.TooManyRequests != nil {
		l = l.With("bucket", rl.Bucket, "retry_after", rl.RetryAfter, "message", rl.Message)
	}
	l.Warn("rate limited by Discord")
	bot.metrics.RecordDiscordRequests(server.RateLimited, 1)
}

func (redisInterface *RedisInterface) AddUniqueGuildCounter(guildID string) {
	_, err := redisInterface.client.SAdd(ctx, rediskey.TotalGuildsSet, string(rediskey.HashGuildID(guildID))).Result()
	if err != nil {
		log.Println(err)
	}
}

func (redisInterface *RedisInterface) LeaveUniqueGuildCounter(guildID string) {
	_, err := redisInterface.client.SRem(ctx, rediskey.TotalGuildsSet, string(rediskey.HashGuildID(guildID))).Result()
	if err != nil {
		log.Println(err)
	}
}

// TODO this can technically be a race condition? what happens if one of these is updated while we're fetching...
func (redisInterface *RedisInterface) getDiscordGameStateKey(gsr GameStateRequest) string {
	key := redisInterface.CheckPointer(rediskey.ConnectCodePtr(gsr.GuildID, gsr.ConnectCode))
	if key == "" {
		key = redisInterface.CheckPointer(rediskey.TextChannelPtr(gsr.GuildID, gsr.TextChannel))
		if key == "" {
			key = redisInterface.CheckPointer(rediskey.VoiceChannelPtr(gsr.GuildID, gsr.VoiceChannel))
		}
	}
	return key
}

type GameStateRequest struct {
	GuildID      string
	TextChannel  string
	VoiceChannel string
	ConnectCode  string
}

func (redisInterface *RedisInterface) LockVoiceChanges(connectCode string, dur time.Duration) lock.Lock {
	lock, err := redisInterface.obtainLock(server.LockVoice, rediskey.VoiceChangesForGameCodeLock(connectCode), dur, &redislock.Options{
		RetryStrategy: redislock.LimitRetry(redislock.LinearBackoff(time.Millisecond*LinearBackoffMs), MaxRetries),
		Metadata:      "",
	})
	if errors.Is(err, redislock.ErrNotObtained) {
		return nil
	} else if err != nil {
		log.Println(err)
		return nil
	}

	return lock
}

// need at least one of these fields to fetch
func (redisInterface *RedisInterface) GetReadOnlyDiscordGameState(gsr GameStateRequest) *GameState {
	dgs := redisInterface.getDiscordGameState(gsr, false)
	i := 0
	for dgs == nil {
		i++
		if i > 10 {
			log.Println("RETURNING NIL GAMESTATE FOR READONLY FETCH")
			return nil
		}
		dgs = redisInterface.getDiscordGameState(gsr, false)
	}
	return dgs
}

// ReadDiscordGameState distinguishes a missing game (nil, nil) from an unavailable
// or corrupt game. Lifecycle decisions must not treat a failed read as deletion.
func (redisInterface *RedisInterface) ReadDiscordGameState(gsr GameStateRequest) (*GameState, error) {
	var pointers []string
	if gsr.ConnectCode != "" {
		pointers = append(pointers, rediskey.ConnectCodePtr(gsr.GuildID, gsr.ConnectCode))
	}
	if gsr.TextChannel != "" {
		pointers = append(pointers, rediskey.TextChannelPtr(gsr.GuildID, gsr.TextChannel))
	}
	if gsr.VoiceChannel != "" {
		pointers = append(pointers, rediskey.VoiceChannelPtr(gsr.GuildID, gsr.VoiceChannel))
	}
	var key string
	for _, pointer := range pointers {
		value, err := redisInterface.client.Get(ctx, pointer).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read game pointer: %w", err)
		}
		if value != "" {
			key = value
			break
		}
	}
	if key == "" {
		return nil, nil
	}
	data, err := redisInterface.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read game state: %w", err)
	}
	var dgs GameState
	if err := json.Unmarshal(data, &dgs); err != nil {
		return nil, fmt.Errorf("decode game state: %w", err)
	}
	return &dgs, nil
}

func (redisInterface RedisInterface) GetDiscordGameStateAndLockRetries(gsr GameStateRequest, retries int) (lock.Lock, *GameState) {
	lock, state := redisInterface.GetDiscordGameStateAndLock(gsr)
	var i int
	for lock == nil && i < retries {
		lock, state = redisInterface.GetDiscordGameStateAndLock(gsr)
		i++
	}
	return lock, state
}

func (redisInterface *RedisInterface) GetDiscordGameStateAndLock(gsr GameStateRequest) (lock.Lock, *GameState) {
	kind, lockKey := server.LockGameState, redisInterface.getDiscordGameStateKey(gsr)+":lock"
	if lockKey == ":lock" {
		// No game resolved. Lock the guild rather than one key shared by every guild, so guilds never wait on each
		// other; requests in the same guild still take turns, which keeps two /new commands from racing.
		kind, lockKey = server.LockNoGame, rediskey.NoGameLock(gsr.GuildID)
	}
	lock, err := redisInterface.obtainLock(kind, lockKey, time.Millisecond*LockTimeoutMs, &redislock.Options{
		RetryStrategy: redislock.LimitRetry(redislock.LinearBackoff(time.Millisecond*LinearBackoffMs), MaxRetries),
		Metadata:      "",
	})
	if errors.Is(err, redislock.ErrNotObtained) {
		return nil, nil
	} else if err != nil {
		log.Println(err)
		return nil, nil
	}

	return lock, redisInterface.getDiscordGameState(gsr, true)
}

func (redisInterface *RedisInterface) getDiscordGameState(gsr GameStateRequest, createOnNil bool) *GameState {
	key := redisInterface.getDiscordGameStateKey(gsr)

	jsonStr, err := redisInterface.client.Get(ctx, key).Result()
	switch {
	case errors.Is(err, redis.Nil):
		if createOnNil {
			dgs := NewDiscordGameState(gsr.GuildID)
			dgs.ConnectCode = gsr.ConnectCode
			dgs.GameStateMsg.MessageChannelID = gsr.TextChannel
			dgs.VoiceChannel = gsr.VoiceChannel
			redisInterface.SetDiscordGameState(dgs, nil)
			return dgs
		} else {
			return nil
		}
	case err != nil:
		log.Println(err)
		return nil
	default:
		dgs := GameState{}
		err := json.Unmarshal([]byte(jsonStr), &dgs)
		if err != nil {
			log.Println(err)
			return nil
		}
		return &dgs
	}
}

func (redisInterface *RedisInterface) CheckPointer(pointer string) string {
	key, err := redisInterface.client.Get(ctx, pointer).Result()
	if err != nil {
		return ""
	}
	return key
}

func (redisInterface *RedisInterface) SetDiscordGameState(data *GameState, lock lock.Lock) {
	if data == nil {
		if lock != nil {
			lock.Release(ctx)
		}
		return
	}

	key := redisInterface.getDiscordGameStateKey(GameStateRequest{
		GuildID:      data.GuildID,
		TextChannel:  data.GameStateMsg.MessageChannelID,
		VoiceChannel: data.VoiceChannel,
		ConnectCode:  data.ConnectCode,
	})

	// connectCode is the 1 sole key we should ever rely on for tracking games. Because we generate it ourselves
	// randomly, it's unique to every single game, and the capture and bot BOTH agree on the linkage
	if key == "" && data.ConnectCode == "" {
		if lock != nil {
			lock.Release(ctx)
		}
		return
	}
	key = rediskey.ConnectCodeData(data.GuildID, data.ConnectCode)

	jBytes, err := json.Marshal(data)
	if err != nil {
		log.Println(err)
		if lock != nil {
			lock.Release(ctx)
		}
		return
	}

	err = redisInterface.client.Set(ctx, key, jBytes, GameTimeoutSeconds*time.Second).Err()
	if err != nil {
		log.Println(err)
	}

	if lock != nil {
		lock.Release(ctx)
	}

	if data.ConnectCode != "" {
		err = redisInterface.client.Set(ctx, rediskey.ConnectCodePtr(data.GuildID, data.ConnectCode), key, GameTimeoutSeconds*time.Second).Err()
		if err != nil {
			log.Println(err)
		}
	}

	if data.VoiceChannel != "" {
		err = redisInterface.client.Set(ctx, rediskey.VoiceChannelPtr(data.GuildID, data.VoiceChannel), key, GameTimeoutSeconds*time.Second).Err()
		if err != nil {
			log.Println(err)
		}
	}

	if data.GameStateMsg.MessageChannelID != "" {
		err = redisInterface.client.Set(ctx, rediskey.TextChannelPtr(data.GuildID, data.GameStateMsg.MessageChannelID), key, GameTimeoutSeconds*time.Second).Err()
		if err != nil {
			log.Println(err)
		}
	}
}

func (redisInterface *RedisInterface) RefreshActiveGame(guildID, connectCode string) {
	key := rediskey.ActiveGamesForGuild(guildID)
	t := time.Now()
	_, err := redisInterface.client.ZAdd(ctx, key, &redis.Z{
		Score:  float64(t.Unix()),
		Member: connectCode,
	}).Result()

	if err != nil {
		log.Println(err)
	}
	err = redisInterface.client.ZAdd(ctx, rediskey.ActiveGamesByGuildZSet, &redis.Z{
		Score:  float64(t.Unix()),
		Member: guildID + ":" + connectCode,
	}).Err()
	if err != nil {
		log.Println(err)
	}
	before := t.Add(-time.Second * GameTimeoutSeconds)
	go redisInterface.client.ZRemRangeByScore(context.Background(), rediskey.ActiveGamesZSet, "-inf", fmt.Sprintf("%d", before.Unix()))
}

// LoadRecentGames returns every game, in any guild, that saw activity within the game timeout, and trims older
// entries. It is one Redis call regardless of how many guilds a process serves.
func (redisInterface *RedisInterface) LoadRecentGames() []GameStateRequest {
	before := time.Now().Add(-time.Second * GameTimeoutSeconds).Unix()
	members, err := redisInterface.client.ZRangeByScore(ctx, rediskey.ActiveGamesByGuildZSet, &redis.ZRangeBy{
		Min: fmt.Sprintf("%d", before),
		Max: "+inf",
	}).Result()
	if err != nil {
		log.Println(err)
		return nil
	}
	go redisInterface.client.ZRemRangeByScore(context.Background(), rediskey.ActiveGamesByGuildZSet, "-inf", fmt.Sprintf("%d", before))

	games := make([]GameStateRequest, 0, len(members))
	for _, m := range members {
		guildID, code, ok := strings.Cut(m, ":")
		if !ok || guildID == "" || code == "" {
			continue
		}
		games = append(games, GameStateRequest{GuildID: guildID, ConnectCode: code})
	}
	return games
}

func (redisInterface *RedisInterface) RemoveOldGame(guildID, connectCode string) {
	key := rediskey.ActiveGamesForGuild(guildID)

	err := redisInterface.client.ZRem(ctx, key, connectCode).Err()
	if err != nil {
		log.Println(err)
	}
}

// only deletes from the guild's responsibility, NOT the entire guild counter!
func (redisInterface *RedisInterface) LoadAllActiveGames(guildID string) []string {
	hash := rediskey.ActiveGamesForGuild(guildID)

	before := time.Now().Add(-time.Second * GameTimeoutSeconds).Unix()

	games, err := redisInterface.client.ZRangeByScore(ctx, hash, &redis.ZRangeBy{
		Min:    fmt.Sprintf("%d", before),
		Max:    fmt.Sprintf("%d", time.Now().Unix()),
		Offset: 0,
		Count:  0,
	}).Result()

	if err != nil {
		log.Println(err)
		return []string{}
	}
	go redisInterface.client.ZRemRangeByScore(context.Background(), hash, "-inf", fmt.Sprintf("%d", before))

	return games
}

func (redisInterface *RedisInterface) DeleteDiscordGameState(dgs *GameState) {
	guildID := dgs.GuildID
	connCode := dgs.ConnectCode
	if guildID == "" || connCode == "" {
		log.Println("Can't delete DGS with null guildID or null ConnCode")
	}
	data := redisInterface.getDiscordGameState(GameStateRequest{
		GuildID:     guildID,
		ConnectCode: connCode,
	}, false)

	// couldn't find the game state; exit
	if data == nil {
		return
	}
	key := rediskey.ConnectCodeData(guildID, connCode)

	lock, err := redisInterface.obtainLock(server.LockGameState, key+":lock", time.Millisecond*LockTimeoutMs, &redislock.Options{
		RetryStrategy: redislock.LimitRetry(redislock.LinearBackoff(time.Millisecond*LinearBackoffMs), MaxRetries),
		Metadata:      "",
	})
	switch {
	case errors.Is(err, redislock.ErrNotObtained):
		fmt.Println("Could not obtain lock!")
	case err != nil:
		log.Fatalln(err)
	default:
		defer lock.Release(ctx)
	}

	// delete all the pointers to the underlying -actual- discord data
	err = redisInterface.client.Del(ctx, rediskey.TextChannelPtr(guildID, data.GameStateMsg.MessageChannelID)).Err()
	if err != nil {
		log.Println(err)
	}
	err = redisInterface.client.Del(ctx, rediskey.VoiceChannelPtr(guildID, data.VoiceChannel)).Err()
	if err != nil {
		log.Println(err)
	}
	err = redisInterface.client.Del(ctx, rediskey.ConnectCodePtr(guildID, data.ConnectCode)).Err()
	if err != nil {
		log.Println(err)
	}

	err = redisInterface.client.Del(ctx, key).Err()
	if err != nil {
		log.Println(err)
	}
}

func (redisInterface *RedisInterface) GetUsernameOrUserIDMappings(guildID, key string) (map[string]interface{}, error) {
	cacheHash := rediskey.GuildCacheHash(guildID)

	value, err := redisInterface.client.HGet(ctx, cacheHash, key).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			return map[string]interface{}{}, err
		}
		// redis.Nil (not found) is not *actually* an error, so return nil
		return map[string]interface{}{}, nil
	}
	var ret map[string]interface{}
	err = json.Unmarshal([]byte(value), &ret)
	if err != nil {
		return map[string]interface{}{}, err
	}

	return ret, nil
}

func (redisInterface *RedisInterface) AddUsernameLink(guildID, userID, userName string) error {
	err := redisInterface.appendToHashedEntry(guildID, userID, userName)
	if err != nil {
		return err
	}
	return redisInterface.appendToHashedEntry(guildID, userName, userID)
}

func (redisInterface *RedisInterface) DeleteLinksByUserID(guildID, userID string) error {
	// over all the usernames associated with just this userID, delete the underlying mapping of username->userID
	usernames, err := redisInterface.GetUsernameOrUserIDMappings(guildID, userID)
	if err != nil {
		log.Println(err)
	} else {
		for username := range usernames {
			err := redisInterface.deleteHashSubEntry(guildID, username, userID)
			if err != nil {
				log.Println(err)
			}
		}
	}

	// now delete the userID->username list entirely
	cacheHash := rediskey.GuildCacheHash(guildID)
	return redisInterface.client.HDel(ctx, cacheHash, userID).Err()
}

func (redisInterface *RedisInterface) appendToHashedEntry(guildID, key, value string) error {
	resp, err := redisInterface.GetUsernameOrUserIDMappings(guildID, key)
	if err != nil {
		log.Println(err)
	}

	resp[value] = struct{}{}

	return redisInterface.setUsernameOrUserIDMappings(guildID, key, resp)
}

func (redisInterface *RedisInterface) deleteHashSubEntry(guildID, key, entry string) error {
	entries, err := redisInterface.GetUsernameOrUserIDMappings(guildID, key)
	if err != nil {
		log.Println(err)
	} else {
		delete(entries, entry)
	}

	return redisInterface.setUsernameOrUserIDMappings(guildID, key, entries)
}

func (redisInterface *RedisInterface) setUsernameOrUserIDMappings(guildID, key string, values map[string]interface{}) error {
	cacheHash := rediskey.GuildCacheHash(guildID)

	jBytes, err := json.Marshal(values)
	if err != nil {
		return err
	}

	err = redisInterface.client.HSet(ctx, cacheHash, key, jBytes).Err()
	// 1 week TTL on username cache
	if err == nil {
		redisInterface.client.Expire(ctx, cacheHash, time.Hour*24*7)
	}

	return err
}

func (redisInterface *RedisInterface) LockSnowflake(snowflake string) lock.Lock {
	lock, err := redisInterface.obtainLock(server.LockSnowflake, rediskey.SnowflakeLockID(snowflake), time.Millisecond*SnowflakeLockMs, nil)
	if errors.Is(err, redislock.ErrNotObtained) {
		return nil
	} else if err != nil {
		log.Println(err)
		return nil
	}
	return lock
}

// Ping reports whether Redis is reachable. It is a readiness check for internal/server.Health.
func (redisInterface *RedisInterface) Ping(ctx context.Context) error {
	return redisInterface.client.Ping(ctx).Err()
}

func (redisInterface *RedisInterface) Close() error {
	return redisInterface.client.Close()
}

// GetRoomCode returns the Among Us room/lobby code most recently reported by the capture client for the given
// connect code, as written by Galactus under rediskey.RoomCodesForConnCode. It returns redis.Nil if no lobby has
// been reported (or the entry has expired).
func (redisInterface *RedisInterface) GetRoomCode(connectCode string) (string, error) {
	return redisInterface.client.Get(ctx, rediskey.RoomCodesForConnCode(connectCode)).Result()
}
