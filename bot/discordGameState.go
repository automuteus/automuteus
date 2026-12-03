package bot

import (
	"fmt"
	"github.com/automuteus/automuteus/v8/pkg/amongus"
	"github.com/automuteus/automuteus/v8/pkg/settings"
	"github.com/bwmarrin/discordgo"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"log"
	"unicode/utf16"
)

// GameState represents a full record of the entire current game's state. It is intended to be fully JSON-serializable,
// so that any shard/worker can pick up the game state and operate upon it (using locks as necessary)
type GameState struct {
	GuildID string `json:"guildID"`

	ConnectCode string `json:"connectCode"`

	Linked     bool `json:"linked"`
	Running    bool `json:"running"`
	Subscribed bool `json:"subscribed"`

	// CaptureKind and CaptureVersion describe the linked capture client; empty when it didn't report them.
	CaptureKind    string `json:"captureKind,omitempty"`
	CaptureVersion string `json:"captureVersion,omitempty"`

	MatchID        int64 `json:"matchID"`
	MatchStartUnix int64 `json:"matchStartUnix"`

	UserData     UserDataSet `json:"userData"`
	VoiceChannel string      `json:"voiceChannel"`

	GameStateMsg GameStateMessage `json:"gameStateMessage"`

	GameData amongus.GameData `json:"amongUsData"`

	// Reminder is shown at the bottom of the status message for the whole game; see reminders.go.
	Reminder *Reminder `json:"reminder,omitempty"`
	// SlowMutes counts this game's slow rounds of mutes, toward ReminderSlowMutes.
	SlowMutes int `json:"slowMutes,omitempty"`
}

func NewDiscordGameState(guildID string) *GameState {
	dgs := GameState{GuildID: guildID}
	dgs.Reset()
	return &dgs
}

func (dgs *GameState) Reset() {
	// Explicitly does not reset the GuildID!
	dgs.ConnectCode = ""
	dgs.Linked = false
	dgs.CaptureKind = ""
	dgs.CaptureVersion = ""
	dgs.Running = false
	dgs.Subscribed = false
	dgs.MatchID = -1
	dgs.MatchStartUnix = -1
	dgs.UserData = map[string]UserData{}
	dgs.VoiceChannel = ""
	dgs.GameStateMsg = MakeGameStateMessage()
	dgs.GameData = amongus.NewGameData()
	dgs.Reminder = nil
	dgs.SlowMutes = 0
}

func (dgs *GameState) checkCacheAndAddUser(g *discordgo.Guild, s DiscordClient, userID string) (UserData, bool) {
	if g == nil {
		return UserData{}, false
	}
	// check and see if they're cached first
	for _, v := range g.Members {
		if v.User != nil && v.User.ID == userID {
			user := MakeUserDataFromDiscordUser(v.User, v.Nick)
			dgs.UserData[v.User.ID] = user
			return user, true
		}
	}
	mem, err := s.GuildMember(g.ID, userID)
	if err != nil {
		log.Println(err)
		return UserData{}, false
	}
	user := MakeUserDataFromDiscordUser(mem.User, mem.Nick)
	dgs.UserData[mem.User.ID] = user
	return user, true
}

// embedFieldNameMax is the longest name Discord accepts for an embed field.
const embedFieldNameMax = 256

// embedFieldName cuts a name down to what Discord accepts as an embed field's name; a longer one gets the whole
// message refused. Length is counted in UTF-16 code units, the strictest way Discord could be counting it.
func embedFieldName(name string) string {
	units := 0
	for i, r := range name {
		units += utf16.RuneLen(r)
		if units > embedFieldNameMax {
			return name[:i]
		}
	}
	return name
}

func (dgs *GameState) ToEmojiEmbedFields(emojis AlivenessEmojis, sett *settings.GuildSettings) []*discordgo.MessageEmbedField {
	unsorted := make([]*discordgo.MessageEmbedField, 18)

	for _, player := range dgs.GameData.PlayerData {
		// Role mods can add colors past the game's own, which have no emoji or slot here.
		if player.Color < 0 || player.Color > 17 {
			continue
		}
		for _, userData := range dgs.UserData {
			if userData.IsLinkedTo(player) {
				emoji := emojis[player.IsAlive][player.Color]
				unsorted[player.Color] = &discordgo.MessageEmbedField{
					Name:   embedFieldName(player.Name),
					Value:  fmt.Sprintf("%s <@!%s>", emoji.FormatForInline(), userData.GetID()),
					Inline: true,
				}
				break
			}
		}
		// no player matched; unlinked player
		if unsorted[player.Color] == nil {
			emoji := emojis[player.IsAlive][player.Color]
			unsorted[player.Color] = &discordgo.MessageEmbedField{
				Name: embedFieldName(player.Name),
				Value: fmt.Sprintf("%s **%s**", emoji.FormatForInline(), sett.LocalizeMessage(&i18n.Message{
					ID:    "discordGameState.ToEmojiEmbedFields.Unlinked",
					Other: "Unlinked",
				})),
				Inline: true,
			}
		}
	}

	// Sized by the colors in use, not the players: two players recorded with one color share a slot, and counting
	// both left a nil field at the end of the list, which Discord refuses.
	sorted := make([]*discordgo.MessageEmbedField, 0, len(unsorted))
	for _, field := range unsorted {
		if field != nil {
			sorted = append(sorted, field)
		}
	}
	// balance out the last row of embeds with an extra inline field
	if len(sorted)%3 == 2 {
		sorted = append(sorted, &discordgo.MessageEmbedField{
			Name:   "\u200b",
			Value:  "\u200b",
			Inline: true,
		})
	}
	return sorted
}
