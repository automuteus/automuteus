package bot

import (
	"github.com/automuteus/automuteus/v8/pkg/settings"
	"strconv"
	"time"

	"github.com/automuteus/automuteus/v8/pkg/lock"
	"github.com/automuteus/automuteus/v8/pkg/task"

	"github.com/bwmarrin/discordgo"
)

// voiceStateChange handles more edge-case behavior for users moving between voice channels, and catches when
// relevant discord api requests are fully applied successfully. Otherwise, we can issue multiple requests for
// the same mute/unmute, erroneously
func (bot *Bot) handleVoiceStateChange(s *discordgo.Session, m *discordgo.VoiceStateUpdate) {
	// count this handler as in flight before checking for a drain, so shutdown never sees zero handlers
	// while one is about to start; a draining process leaves the event to its twin, which wins the snowflake lock and applies it
	defer bot.beginWork()()
	if bot.Draining() {
		return
	}

	gsr := GameStateRequest{
		GuildID:      m.GuildID,
		VoiceChannel: m.ChannelID,
	}
	// Nearly every voice event is in a channel with no game, where there is nothing to do. Find that out with one
	// read, before taking any lock: the bot receives these events for every guild it is in.
	current, err := bot.store.ReadDiscordGameState(gsr)
	if err != nil {
		bot.log.Error("failed to read game for voice state change", "guild", m.GuildID, "err", err)
		return
	} else if current == nil {
		return
	}

	sett, settingsErr := bot.settings.LoadGuildSettings(ctx, m.GuildID)
	if settingsErr != nil {
		bot.log.Error("failed to load guild settings", "guild", m.GuildID, "err", settingsErr)
		return
	}

	// Nearly every event in a game's channel needs nothing either: most are Discord reporting the mutes the bot
	// just applied, one per player, right when the game's locks are busiest. Settle those from the same read. A
	// user the game has not seen yet still goes on, to be added under the lock.
	if userData, err := current.GetUser(m.UserID); err == nil {
		if _, _, needed := voiceCorrection(current, sett, userData, m); !needed {
			return
		}
	}

	snowFlakeLock := bot.store.LockSnowflake(m.ChannelID + m.UserID + m.SessionID)
	// couldn't obtain lock; bail bail bail!
	if snowFlakeLock == nil {
		return
	}
	defer snowFlakeLock.Release(ctx)

	stateLock, dgs := bot.store.GetDiscordGameStateAndLock(gsr)
	if stateLock == nil {
		return
	}
	defer stateLock.Release(ctx)
	gl := bot.gameLog(GameStateRequest{GuildID: m.GuildID, ConnectCode: dgs.ConnectCode, VoiceChannel: m.ChannelID})

	g, err := bot.guilds.Guild(dgs.GuildID)

	if err != nil || g == nil {
		return
	}

	// fetch the userData from our userData data cache
	userData, err := dgs.GetUser(m.UserID)
	if err != nil {
		// the User doesn't exist in our userdata cache; add them
		userData, _ = dgs.checkCacheAndAddUser(g, s, m.UserID)
	}

	// the game may have moved on since the read above, so decide again on what the lock returned
	if mute, deaf, needed := voiceCorrection(dgs, sett, userData, m); needed {
		// Taken only once there is a change to issue, and handed to ModifyUsers, which releases it. Taking it for
		// every event and leaving it to expire kept it busy for a second at a time, with nothing being changed.
		var voiceLock lock.Lock
		if dgs.Running {
			voiceLock = bot.store.LockVoiceChanges(dgs.ConnectCode, time.Second)
			if voiceLock == nil {
				return
			}
		}

		userData.SetShouldBeMuteDeaf(mute, deaf)

		dgs.UpdateUserData(m.UserID, userData)

		if dgs.Running {
			gl.Info("voice state changed; applying voice change", "user", m.UserID, "mute", mute, "deaf", deaf)
			uid, _ := strconv.ParseUint(m.UserID, 10, 64)
			req := task.UserModifyRequest{
				Premium: bot.premiumTier(m.GuildID),
				Users: []task.UserModify{
					{
						UserID: uid,
						Mute:   mute,
						Deaf:   deaf,
					},
				},
			}
			_, err = bot.voice.ModifyUsers(m.GuildID, dgs.ConnectCode, req, voiceLock)
			if err != nil {
				gl.Error("failed to apply voice change", "user", m.UserID, "err", err)
			}
		}
	}
	bot.store.SetDiscordGameState(dgs, stateLock)
}

// voiceCorrection works out the mute/deafen state the user in a voice event should be in, and whether the event shows
// them out of it. It only reads the game, so it answers the same on a plain read as under the game's lock.
func voiceCorrection(dgs *GameState, sett *settings.GuildSettings, userData UserData, m *discordgo.VoiceStateUpdate) (mute, deaf, needed bool) {
	tracked := m.ChannelID != "" && dgs.VoiceChannel == m.ChannelID

	auData, found := dgs.LinkedPlayer(userData)

	var isAlive bool

	// only actually tracked if we're in a tracked channel AND linked to a player
	if !sett.GetMuteSpectator() {
		tracked = tracked && found
		isAlive = auData.IsAlive
	} else {
		if !found {
			// we just assume the spectator is dead
			isAlive = false
		} else {
			isAlive = auData.IsAlive
		}
	}
	mute, deaf = sett.GetVoiceState(isAlive, tracked, dgs.GameData.GetPhase())
	// check the userdata is linked here to not accidentally undeafen music bots, for example
	needed = found && (userData.ShouldBeDeaf != deaf || userData.ShouldBeMute != mute) && (mute != m.Mute || deaf != m.Deaf)
	return mute, deaf, needed
}

func (bot *Bot) handleGameStartMessage(guildID, textChannelID, voiceChannelID, userID string, sett *settings.GuildSettings, g *discordgo.Guild, connCode string) {
	reminder := bot.startReminder(guildID)
	lock, dgs := bot.store.GetDiscordGameStateAndLock(GameStateRequest{
		GuildID:     guildID,
		TextChannel: textChannelID,
		ConnectCode: connCode,
	})
	if lock == nil {
		bot.log.Warn("could not lock game state on game start", "guild", guildID, "code", connCode)
		return
	}
	dgs.GameData.Reset()

	dgs.UnlinkAllUsers()
	dgs.VoiceChannel = ""
	dgs.DeleteGameStateMsg(bot.discord, true)

	dgs.Running = true
	dgs.Reminder = reminder
	dgs.SlowMutes = 0

	if voiceChannelID != "" {
		dgs.VoiceChannel = voiceChannelID
		for _, v := range g.VoiceStates {
			if v.ChannelID == voiceChannelID {
				dgs.checkCacheAndAddUser(g, bot.discord, v.UserID)
			}
		}
	}

	_ = dgs.CreateMessage(bot.discord, bot.statusContent(dgs, sett), textChannelID, userID)

	// release the lock
	bot.store.SetDiscordGameState(dgs, lock)
}
