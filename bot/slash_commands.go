package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/automuteus/automuteus/v8/internal/server"

	"github.com/automuteus/automuteus/v8/bot/command"
	redis_common "github.com/automuteus/automuteus/v8/common"
	"github.com/automuteus/automuteus/v8/pkg/notice"
	"github.com/automuteus/automuteus/v8/pkg/premium"
	"github.com/automuteus/automuteus/v8/pkg/settings"
	"github.com/bwmarrin/discordgo"
	"github.com/nicksnyder/go-i18n/v2/i18n"
)

var RequiredPermissions = []int64{
	discordgo.PermissionViewChannel, discordgo.PermissionSendMessages,
	discordgo.PermissionManageMessages, discordgo.PermissionEmbedLinks,
	discordgo.PermissionUseExternalEmojis,
}

var VoicePermissions = []int64{
	discordgo.PermissionVoiceMuteMembers, discordgo.PermissionVoiceDeafenMembers,
}

func (bot *Bot) handleInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	// count this handler as in flight before checking for a drain, so shutdown never sees zero handlers
	// while one is about to start; a draining process leaves the interaction to its twin, which wins the snowflake lock and answers
	defer bot.beginWork()()
	if bot.Draining() {
		return
	}

	respondChan := make(chan *discordgo.InteractionResponse)
	ticker := time.NewTicker(time.Second * 2)
	var followUpMsg *discordgo.Message
	var err error
	// the user's rate limit is reserved at admission and lifted again if the response never reaches Discord
	pending := &rateLimitReservation{client: bot.redisClient()}

	// get the result in the background
	go func() {
		respondChan <- bot.slashCommandHandler(s, i, pending)
	}()

	for {
		select {
		case <-ticker.C:
			// only followup the first time
			if followUpMsg == nil {
				err = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
					Type: discordgo.InteractionResponseChannelMessageWithSource,
					Data: &discordgo.InteractionResponseData{
						Flags:   1 << 6,
						Content: "Give me just a little bit to make a proper response :)",
					},
				})
				if err != nil {
					log.Println("err issuing wait response ", err)
				}
				followUpMsg, err = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
					Content: Hourglass,
				})
				if err != nil {
					log.Println("Error creating followup message: ", err)
				}
			}
			// don't return here

		case resp := <-respondChan:
			if followUpMsg != nil {
				if resp != nil && resp.Data != nil {
					content := resp.Data.Content
					if content == "" {
						content = "\u200b"
					}
					followUpMsg, err = s.FollowupMessageEdit(i.Interaction, followUpMsg.ID, &discordgo.WebhookEdit{
						Content:    &content,
						Components: &resp.Data.Components,
						Embeds:     &resp.Data.Embeds,
					})
					if err != nil {
						log.Println("error editing followup message: ", err)
						pending.release()
					} else {
						pending.commit()
					}
				} else {
					log.Printf("received a nil response, or resp.data was nil: %s", interactionLogContext(i))
				}
			} else if resp != nil {
				err = s.InteractionRespond(i.Interaction, resp)
				if err != nil {
					log.Println("error issuing interaction response: ", err)
					iBytes, err := json.Marshal(i.Interaction)
					if err != nil {
						log.Println(err)
					} else {
						log.Println(string(iBytes))
					}
					pending.release()
				} else {
					pending.commit()
				}
			}
			ticker.Stop()
			// no matter what we get back, return
			return
		}
	}
}

func (bot *Bot) slashCommandHandler(s *discordgo.Session, i *discordgo.InteractionCreate, pending *rateLimitReservation) *discordgo.InteractionResponse {
	// a DM interaction has no member, only the user; bans apply on both paths
	sender := i.User
	if sender == nil && i.Member != nil {
		sender = i.Member.User
	}
	if sender != nil && redis_common.IsUserBanned(bot.RedisInterface.client, sender.ID) {
		return nil
	}

	// lock this particular interaction message so no other shard tries to process it
	interactionLock := bot.RedisInterface.LockSnowflake(i.ID)
	// couldn't obtain lock; bail bail bail!
	if interactionLock == nil {
		return nil
	}
	defer bot.metrics.RecordDiscordRequests(server.MessageCreateDelete, 1)
	defer interactionLock.Release(ctx)

	// a DM interaction has no guild settings to load: help and info answer for real there, everything else is declined
	if i.GuildID == "" || i.Member == nil || i.Member.User == nil {
		return bot.dmInteractionResponse(i, pending)
	}

	sett, settingsErr := bot.StorageInterface.LoadGuildSettings(ctx, i.GuildID)
	if settingsErr != nil {
		log.Println(settingsErr)
		return &discordgo.InteractionResponse{Type: discordgo.InteractionResponseChannelMessageWithSource, Data: &discordgo.InteractionResponseData{Content: "Unable to load guild settings. Please try again.", Flags: discordgo.MessageFlagsEphemeral}}
	}

	if redis_common.IsUserRateLimitedGeneral(bot.RedisInterface.client, i.Member.User.ID) {
		banned := redis_common.IncrementRateLimitExceed(bot.RedisInterface.client, i.Member.User.ID)
		return softbanResponse(banned, sett)
	}

	g, err := s.State.Guild(i.GuildID)
	if err != nil {
		log.Println(err)
		return command.PrivateErrorResponse("get-guild", err, sett)
	}
	perm, err := bot.PrimarySession.State.UserChannelPermissions(s.State.User.ID, i.ChannelID)
	if err != nil {
		log.Println(err)
		return command.PrivateErrorResponse("get-permissions", err, sett)
	}
	missingPerms := checkPermissions(perm, RequiredPermissions)
	if missingPerms > 0 {
		return command.ReinviteMeResponse(missingPerms, i.ChannelID, sett)
	}

	isAdmin, isPermissioned := commandAccess(sett, g.OwnerID, i.Member)

	// common gsr, but not necessarily used by all commands
	gsr := GameStateRequest{
		GuildID:     i.GuildID,
		TextChannel: i.ChannelID,
	}

	if i.Type == discordgo.InteractionApplicationCommand {
		if redis_common.IsUserRateLimitedSpecific(bot.RedisInterface.client, i.Member.User.ID, i.ApplicationCommandData().Name) {
			banned := redis_common.IncrementRateLimitExceed(bot.RedisInterface.client, i.Member.User.ID)
			return softbanResponse(banned, sett)
		}
		var cmdRatelimitTimeout = redis_common.GlobalUserRateLimitDuration
		// /new has a longer ratelimit window than other commands (it's an expensive operation)
		if i.ApplicationCommandData().Name == command.New.Name {
			cmdRatelimitTimeout = redis_common.NewGameRateLimitDuration
		}
		pending.reserve(i.Member.User.ID, i.ApplicationCommandData().Name, cmdRatelimitTimeout)
		switch i.ApplicationCommandData().Name {
		case command.Help.Name:
			return command.HelpResponse(sett, i.ApplicationCommandData().Options)

		case command.Info.Name:
			botInfo := bot.getInfo()
			return command.InfoResponse(botInfo, i.GuildID, sett)

		case command.Link.Name:
			if !isPermissioned {
				return command.InsufficientPermissionsResponse(sett)
			}
			userID, color := command.GetLinkParams(s, i.ApplicationCommandData().Options)

			lock, dgs := bot.RedisInterface.GetDiscordGameStateAndLockRetries(gsr, 5)
			if lock == nil {
				log.Printf("No lock could be obtained when linking for guild %s, channel %s\n", i.GuildID, i.ChannelID)
				return command.DeadlockGameStateResponse(command.Link.Name, sett)
			}
			resp, success := bot.linkOrUnlinkAndRespond(dgs, userID, color, sett)
			if success {
				bot.RedisInterface.SetDiscordGameState(dgs, lock)
				bot.DispatchRefreshOrEdit(dgs, gsr, sett)
			} else {
				// release the lock
				bot.RedisInterface.SetDiscordGameState(nil, lock)
			}
			return resp

		case command.Unlink.Name:
			if !isPermissioned {
				return command.InsufficientPermissionsResponse(sett)
			}
			userID := command.GetUnlinkParams(s, i.ApplicationCommandData().Options)

			lock, dgs := bot.RedisInterface.GetDiscordGameStateAndLock(gsr)
			if lock == nil {
				log.Printf("No lock could be obtained when unlinking for guild %s, channel %s\n", i.GuildID, i.ChannelID)
				return command.DeadlockGameStateResponse(command.Unlink.Name, sett)
			}
			resp, success := bot.linkOrUnlinkAndRespond(dgs, userID, "", sett)
			if success {
				bot.RedisInterface.SetDiscordGameState(dgs, lock)
				bot.DispatchRefreshOrEdit(dgs, gsr, sett)
			} else {
				// release the lock
				bot.RedisInterface.SetDiscordGameState(nil, lock)
			}
			return resp

		case command.Settings.Name:
			// Settings are managed on the web dashboard; the same people who may change them there get the link.
			if !isAdmin {
				return command.InsufficientPermissionsResponse(sett)
			}
			return command.SettingsResponse(bot.webURL, i.GuildID, sett)

		case command.New.Name:
			if !isPermissioned {
				return command.InsufficientPermissionsResponse(sett)
			}

			if n := bot.activeNotice(); n != nil && n.Severity == notice.Critical {
				return command.NewResponse(command.NewMaintenance, command.NewInfo{Notice: noticeText(n, sett)}, sett)
			}

			voiceChannelID := getTrackingChannel(g, i.Member.User.ID)
			if voiceChannelID == "" {
				return command.NewResponse(command.NewNoVoiceChannel, command.NewInfo{}, sett)
			}

			perm, err = bot.PrimarySession.State.UserChannelPermissions(s.State.User.ID, voiceChannelID)
			missingPerms = checkPermissions(perm, VoicePermissions)
			if missingPerms > 0 {
				return command.ReinviteMeResponse(missingPerms, voiceChannelID, sett)
			}

			lock, dgs := bot.RedisInterface.GetDiscordGameStateAndLockRetries(gsr, 5)
			if lock == nil {
				log.Printf("No lock could be obtained when making a new game for guild %s, channel %s\n", i.GuildID, i.ChannelID)
				return command.DeadlockGameStateResponse(command.New.Name, sett)
			}

			status, activeGames := bot.newGame(dgs)
			if status == command.NewSuccess {
				// release the lock
				bot.RedisInterface.SetDiscordGameState(dgs, lock)

				bot.RedisInterface.RefreshActiveGame(dgs.GuildID, dgs.ConnectCode)
				bot.RedisInterface.MarkGuildUsed(dgs.GuildID)

				killChan := make(chan EndGameMessage, 1)

				bot.ChannelsMapLock.Lock()
				bot.EndGameChannels[dgs.ConnectCode] = killChan
				bot.ChannelsMapLock.Unlock()
				go bot.SubscribeToGameByConnectCode(i.GuildID, dgs.ConnectCode, killChan)
				bot.announceGame(i.GuildID, dgs.ConnectCode) // so twins subscribe as standbys from the start
				bot.metrics.RecordGameStarted()

				hyperlink, apiHyperlink, minimalURL := formCaptureURL(bot.url, dgs.ConnectCode)

				bot.handleGameStartMessage(i.GuildID, i.ChannelID, voiceChannelID, i.Member.User.ID, sett, g, dgs.ConnectCode)

				return command.NewResponse(status, command.NewInfo{
					Hyperlink:    hyperlink,
					ApiHyperlink: apiHyperlink,
					MinimalURL:   minimalURL,
					ConnectCode:  dgs.ConnectCode,
					ActiveGames:  activeGames, // not actually needed for Success messages
				}, sett)
			} else {
				// release the lock
				bot.RedisInterface.SetDiscordGameState(nil, lock)
				return command.NewResponse(status, command.NewInfo{
					ActiveGames: activeGames, // only field we need for success messages
				}, sett)
			}
		case command.Refresh.Name:
			if bot.RefreshGameStateMessage(gsr, sett) {
				return command.PrivateResponse(ThumbsUp)
			} else {
				return command.NoGameResponse(sett)
			}

		case command.Pause.Name:
			if !isPermissioned {
				return command.InsufficientPermissionsResponse(sett)
			}
			lock, dgs := bot.RedisInterface.GetDiscordGameStateAndLockRetries(gsr, 5)
			if lock == nil {
				log.Printf("No lock could be obtained when pausing game for guild %s, channel %s\n", i.GuildID, i.ChannelID)
				return command.DeadlockGameStateResponse(command.Pause.Name, sett)
			}
			if !dgs.GameStateMsg.Exists() {
				bot.RedisInterface.SetDiscordGameState(nil, lock)
				return command.NoGameResponse(sett)
			}

			dgs.Running = !dgs.Running

			bot.RedisInterface.SetDiscordGameState(dgs, lock)
			// if we paused the game, unmute/undeafen all players
			if !dgs.Running {
				err = bot.applyToAll(dgs, bot.premiumTier(i.GuildID), false, false)
			}
			bot.DispatchRefreshOrEdit(dgs, gsr, sett)
			if err != nil {
				return command.PrivateErrorResponse(command.Pause.Name, err, sett)
			}
			return command.PrivateResponse(ThumbsUp)

		case command.End.Name:
			if !isPermissioned {
				return command.InsufficientPermissionsResponse(sett)
			}
			dgs := bot.RedisInterface.GetReadOnlyDiscordGameState(gsr)
			if dgs != nil {
				if !dgs.GameStateMsg.Exists() {
					return command.NoGameResponse(sett)
				}

				bot.gameLog(gsr).Info("game end requested", "user", i.Member.User.ID)
				if err := bot.stopGame(gsr, server.EndReasonManual, ""); err != nil {
					return command.PrivateErrorResponse(command.End.Name, err, sett)
				}
				return command.PrivateResponse(ThumbsUp)
			}
			return command.DeadlockGameStateResponse(command.End.Name, sett)

		case command.Privacy.Name:
			privArg := command.GetPrivacyParam(i.ApplicationCommandData().Options)
			switch privArg {
			case command.PrivacyInfo:
				return command.PrivacyResponse(privArg, nil, nil, nil, sett)

			case command.PrivacyOptOut:
				err = bot.RedisInterface.DeleteLinksByUserID(i.GuildID, i.Member.User.ID)
				if err != nil {
					return command.PrivacyResponse(privArg, nil, nil, err, sett)
				}
				fallthrough
			case command.PrivacyOptIn:
				err = bot.PostgresInterface.OptUserByString(i.Member.User.ID, privArg == command.PrivacyOptIn)
				if err == nil && privArg == command.PrivacyOptOut {
					// Opting out deletes the user's rows in every guild, so no cached stats page is safe.
					bot.announceStatsChanged()
				}
				return command.PrivacyResponse(privArg, nil, nil, err, sett)

			case command.PrivacyShowMe:
				cached, _ := bot.RedisInterface.GetUsernameOrUserIDMappings(i.GuildID, i.Member.User.ID)
				user, err := bot.PostgresInterface.GetUserByString(i.Member.User.ID)
				return command.PrivacyResponse(privArg, cached, user, err, sett)
			}

		case command.Map.Name:
			mapType, detailed := command.GetMapParams(i.ApplicationCommandData().Options)
			return command.MapResponse(mapType, detailed)

		case command.Stats.Name:
			// Stats are viewed and reset on the web dashboard, which any member of the server may open.
			return command.StatsResponse(bot.webURL, i.GuildID, sett)

		case command.Premium.Name:
			premArg := command.GetPremiumParams(i.ApplicationCommandData().Options)
			premStatus, days, err := bot.PostgresInterface.GetGuildPremiumStatus(ctx, bot.official, i.GuildID)
			if err != nil {
				log.Println("Err in /premium get guild prem:", err)
			}
			if premium.IsExpired(premStatus, days) {
				premStatus = premium.FreeTier
			}
			return command.PremiumResponse(i.GuildID, premStatus, days, premArg, isAdmin, bot.workerStatus(i.GuildID), sett)

		case command.Debug.Name:
			action, opType, id := command.GetDebugParams(bot.PrimarySession, i.Member.User.ID, i.ApplicationCommandData().Options)
			if action == command.View {
				if opType == command.User {
					cached, err := bot.RedisInterface.GetUsernameOrUserIDMappings(i.GuildID, id)
					log.Println("View user cache")
					return command.DebugResponse(command.View, cached, nil, id, err, sett)
				} else if opType == command.GameState {
					state := bot.RedisInterface.GetReadOnlyDiscordGameState(gsr)
					if state != nil {
						jBytes, err := json.MarshalIndent(state, "", "  ")
						return command.DebugResponse(command.View, nil, jBytes, id, err, sett)
					} else {
						return command.DeadlockGameStateResponse(command.Debug.Name, sett)
					}
				}
			} else if action == command.Clear {
				if opType == command.User {
					if id != i.Member.User.ID {
						if !isAdmin {
							return command.InsufficientPermissionsResponse(sett)
						}
					}
					err := bot.RedisInterface.DeleteLinksByUserID(i.GuildID, id)
					return command.DebugResponse(command.Clear, nil, nil, id, err, sett)
				}
			} else if action == command.Unmute {
				// prob shouldn't be constructing the GameState explicitly like this... okay so long as we don't reuse it
				dgs := GameState{
					GuildID:     i.GuildID,
					ConnectCode: i.GuildID + "-unmute",
				}
				// admins can always unmute no matter what
				if isAdmin {
					err = bot.applyToSingle(&dgs, bot.premiumTier(i.GuildID), id, false, false)
					if err != nil {
						return command.PrivateErrorResponse(command.Unmute, err, sett)
					}
					return command.PrivateResponse(ThumbsUp)
				}

				for _, v := range g.VoiceStates {
					if v.UserID == id {
						// fetch the game state purely by the voice channel ID
						gsr.TextChannel = ""
						gsr.VoiceChannel = v.ChannelID
						log.Println("fetching game by id ", v.ChannelID)

						// no game is happening in this voice channel, so we're safe to unmute
						if bot.RedisInterface.getDiscordGameStateKey(gsr) == "" {
							err = bot.applyToSingle(&dgs, bot.premiumTier(i.GuildID), id, false, false)
							if err != nil {
								return command.PrivateErrorResponse(command.Unmute, err, sett)
							}
							return command.PrivateResponse(ThumbsUp)
						} else {
							// there's a game happening, so we can't unmute
							return command.DebugResponse(command.Unmute, nil, nil, id, errors.New(""), sett)
						}
					}
				}
				return command.PrivateErrorResponse(command.Unmute, errors.New("user is not in a voice channel"), sett)
			} else if action == command.UnmuteAll {
				dgs := bot.RedisInterface.GetReadOnlyDiscordGameState(gsr)
				if dgs != nil {
					err = bot.applyToAll(dgs, bot.premiumTier(i.GuildID), false, false)
					if err != nil {
						return command.PrivateErrorResponse(command.UnmuteAll, err, sett)
					}
					return command.PrivateResponse(ThumbsUp)
				}
				return command.DeadlockGameStateResponse(command.UnmuteAll, sett)
			}
		}

	} else if i.Type == discordgo.InteractionMessageComponent {
		if redis_common.IsUserRateLimitedSpecific(bot.RedisInterface.client, i.Member.User.ID, i.MessageComponentData().CustomID) {
			banned := redis_common.IncrementRateLimitExceed(bot.RedisInterface.client, i.Member.User.ID)
			return softbanResponse(banned, sett)
		}
		pending.reserve(i.Member.User.ID, i.MessageComponentData().CustomID, redis_common.GlobalUserRateLimitDuration)

		switch i.MessageComponentData().CustomID {
		case colorSelectID:
			if len(i.MessageComponentData().Values) > 0 {
				value := i.MessageComponentData().Values[0]
				lock, dgs := bot.RedisInterface.GetDiscordGameStateAndLockRetries(gsr, 5)
				if lock == nil {
					log.Printf("No lock could be obtained when linking for guild %s, channel %s\n", i.GuildID, i.ChannelID)
					return command.DeadlockGameStateResponse(command.Link.Name, sett)
				}
				if value == UnlinkEmojiName {
					value = ""
				}
				resp, success := bot.linkOrUnlinkAndRespond(dgs, i.Member.User.ID, value, sett)
				if success {
					bot.RedisInterface.SetDiscordGameState(dgs, lock)
					bot.DispatchRefreshOrEdit(dgs, gsr, sett)
				} else {
					// only release the lock; no changes
					bot.RedisInterface.SetDiscordGameState(nil, lock)
				}
				return resp
			}

		case dismissReminderID:
			if !isAdmin {
				return command.InsufficientPermissionsResponse(sett)
			}
			return bot.dismissReminder(gsr, sett)
		}
	}

	// no command or handler matched somehow
	return nil
}

func (bot *Bot) linkOrUnlinkAndRespond(dgs *GameState, userID, testValue string, sett *settings.GuildSettings) (*discordgo.InteractionResponse, bool) {
	if testValue != "" {
		// don't care if it's successful, just always unlink before linking
		unlinkPlayer(dgs, userID)
		status, err := linkPlayer(bot.RedisInterface, dgs, userID, testValue)
		if err != nil {
			log.Println(err)
		}
		return command.LinkResponse(status, userID, testValue, sett), status == command.LinkSuccess
	} else {
		status := unlinkPlayer(dgs, userID)
		return command.UnlinkResponse(status, userID, sett), status == command.UnlinkSuccess
	}
}

// dmInteractionResponse answers the slash commands that work in DMs (help, info) and declines the rest.
// Guild-bound interactions never reach this: the handler answers them with real guild settings.
func (bot *Bot) dmInteractionResponse(i *discordgo.InteractionCreate, pending *rateLimitReservation) *discordgo.InteractionResponse {
	// a DM has no guild, so the settings are the built-in defaults
	sett := settings.MakeGuildSettings()

	// a malformed interaction without any user has nothing to rate limit, just decline
	if i.User == nil {
		return command.DmResponse(sett)
	}

	if redis_common.IsUserRateLimitedGeneral(bot.RedisInterface.client, i.User.ID) {
		banned := redis_common.IncrementRateLimitExceed(bot.RedisInterface.client, i.User.ID)
		return softbanResponse(banned, sett)
	}

	if i.Type == discordgo.InteractionApplicationCommand {
		switch i.ApplicationCommandData().Name {
		case command.Help.Name:
			pending.reserve(i.User.ID, command.Help.Name, redis_common.GlobalUserRateLimitDuration)
			return command.HelpResponse(sett, i.ApplicationCommandData().Options)

		case command.Info.Name:
			pending.reserve(i.User.ID, command.Info.Name, redis_common.GlobalUserRateLimitDuration)
			return command.InfoResponse(bot.getInfo(), i.GuildID, sett)
		}
	}

	return command.DmResponse(sett)
}

func softbanResponse(banned bool, sett *settings.GuildSettings) *discordgo.InteractionResponse {
	if banned {
		return &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Flags: 1 << 6, //private message
				Content: sett.LocalizeMessage(&i18n.Message{
					ID:    "softban.ignoring",
					Other: "I'm ignoring you for the next 5 minutes, stop spamming",
				}),
			},
		}
	}
	return &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: 1 << 6, //private message
			Content: sett.LocalizeMessage(&i18n.Message{
				ID:    "softban.warning",
				Other: "Please stop spamming commands",
			}),
		},
	}
}

func checkPermissions(perm int64, perms []int64) (a int64) {
	for _, v := range perms {
		if v&perm != v {
			a |= v
		}
	}
	return
}

// commandAccess decides what a member may do with the bot's slash commands. isAdmin unlocks the admin-only
// commands (settings, other players' stats, and so on); isPermissioned unlocks game control (new,
// pause, end, link, unlink).
//
// Admin is purely a Discord permission: the guild owner, Administrator, or Manage Server. That is the same rule
// the API's WriteSettings policy and the web settings page apply, so whoever can change settings anywhere can
// change them everywhere, and nobody else can. Discord resolves the member's permissions into every interaction
// (Administrator resolves to every bit), so no extra lookup is needed. The stored admin user ID list is legacy
// and no longer consulted.
//
// Game control comes from the operator roles, or everyone when that list is empty. Admin is the greater
// privilege, so it implies game control even without an operator role.
func commandAccess(sett *settings.GuildSettings, ownerID string, member *discordgo.Member) (isAdmin, isPermissioned bool) {
	if member == nil || member.User == nil {
		return false, false
	}
	isAdmin = ownerID == member.User.ID || member.Permissions&settingsPermissions != 0
	isPermissioned = isAdmin || len(sett.PermissionRoleIDs) == 0 || sett.HasRolePerms(member)
	return isAdmin, isPermissioned
}

// settingsPermissions are the Discord permissions that make a member a bot admin. Administrator implies Manage
// Server, but Discord's computed member permissions already reflect that; both bits are listed for clarity.
const settingsPermissions = discordgo.PermissionAdministrator | discordgo.PermissionManageServer

// interactionLogContext describes an interaction for log lines: id, type, what triggered it (slash command or
// component custom ID), who triggered it, and where. The type switch on the raw data keeps malformed interactions
// (where Type and Data disagree) from panicking on the accessors.
func interactionLogContext(i *discordgo.InteractionCreate) string {
	trigger := "unknown"
	switch data := i.Data.(type) {
	case discordgo.ApplicationCommandInteractionData:
		trigger = "/" + data.Name
	case discordgo.MessageComponentInteractionData:
		trigger = data.CustomID
	}
	user := "<unknown>"
	if i.Member != nil && i.Member.User != nil {
		user = i.Member.User.ID
	} else if i.User != nil {
		user = i.User.ID
	}
	return fmt.Sprintf("interaction=%s type=%s trigger=%q user=%s guild=%s channel=%s",
		i.ID, i.Type.String(), trigger, user, i.GuildID, i.ChannelID)
}
