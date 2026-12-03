package bot

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/automuteus/automuteus/v8/pkg/amongus"
	"github.com/automuteus/automuteus/v8/pkg/game"
	"github.com/automuteus/automuteus/v8/pkg/settings"
	"github.com/bwmarrin/discordgo"
)

const gameStateFixturePath = "testdata/game_state_v8.json"

// jsonShape reduces decoded JSON to its structure: objects become a map of key -> child shape, arrays become "[]",
// and scalars become ".". Comparing shapes catches renamed, added, or removed fields without caring about values.
func jsonShape(v interface{}) interface{} {
	switch val := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(val))
		for k, child := range val {
			out[k] = jsonShape(child)
		}
		return out
	case []interface{}:
		return "[]"
	default:
		return "."
	}
}

func loadGameStateFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(gameStateFixturePath)
	if err != nil {
		t.Fatalf("failed to read fixture: %v", err)
	}
	return data
}

// TestGameState_DecodeV8Fixture decodes a game state blob exactly the way RedisInterface.getDiscordGameState does
// (into a zero-value struct) and checks every field made it through. GameState is shared between shards via
// Redis, so a field rename here breaks games in progress across a rolling deploy.
func TestGameState_DecodeV8Fixture(t *testing.T) {
	var dgs GameState
	if err := json.Unmarshal(loadGameStateFixture(t), &dgs); err != nil {
		t.Fatalf("failed to decode fixture: %v", err)
	}

	if dgs.GuildID != "123456789012345678" {
		t.Errorf("GuildID = %q", dgs.GuildID)
	}
	if dgs.ConnectCode != "ABCDEFGH" {
		t.Errorf("ConnectCode = %q", dgs.ConnectCode)
	}
	if !dgs.Linked || !dgs.Running || !dgs.Subscribed {
		t.Errorf("flags: linked=%v running=%v subscribed=%v, want all true", dgs.Linked, dgs.Running, dgs.Subscribed)
	}
	if dgs.MatchID != 4242 || dgs.MatchStartUnix != 1700000000 {
		t.Errorf("MatchID=%d MatchStartUnix=%d", dgs.MatchID, dgs.MatchStartUnix)
	}
	if dgs.VoiceChannel != "333333333333333333" {
		t.Errorf("VoiceChannel = %q", dgs.VoiceChannel)
	}

	// user data: note the JSON keys are capitalized and InGameName is stored as "PlayerName"
	if got := len(dgs.UserData); got != 2 {
		t.Fatalf("UserData has %d entries, want 2", got)
	}
	soup, err := dgs.GetUser("111111111111111111")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if soup.GetNickName() != "Soup" || soup.GetUserName() != "soupdev" || soup.GetID() != "111111111111111111" {
		t.Errorf("Soup user = %+v", soup.User)
	}
	if !soup.ShouldBeMute || !soup.ShouldBeDeaf {
		t.Errorf("Soup should be mute+deaf, got mute=%v deaf=%v", soup.ShouldBeMute, soup.ShouldBeDeaf)
	}
	if soup.GetPlayerName() != "Soup" {
		t.Errorf("Soup InGameName = %q", soup.GetPlayerName())
	}
	bot, err := dgs.GetUser("222222222222222222")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if bot.GetPlayerName() != amongus.UnlinkedPlayerName {
		t.Errorf("music bot InGameName = %q, want unlinked", bot.GetPlayerName())
	}
	if got := dgs.GetCountLinked(); got != 1 {
		t.Errorf("GetCountLinked = %d, want 1", got)
	}

	// game state message
	if !dgs.GameStateMsg.Exists() {
		t.Error("GameStateMsg should exist")
	}
	if dgs.GameStateMsg.MessageID != "444444444444444444" || dgs.GameStateMsg.MessageChannelID != "555555555555555555" {
		t.Errorf("GameStateMsg = %+v", dgs.GameStateMsg)
	}
	if dgs.GameStateMsg.LeaderID != "111111111111111111" || dgs.GameStateMsg.CreationTimeUnix != 1700000001 {
		t.Errorf("GameStateMsg = %+v", dgs.GameStateMsg)
	}

	// among us data
	if got := dgs.GameData.GetPhase(); got != game.TASKS {
		t.Errorf("phase = %d, want TASKS", got)
	}
	room, region, playMap := dgs.GameData.GetRoomRegionMap()
	if room != "ABCDEF" || region != "North America" || playMap != game.POLUS {
		t.Errorf("room/region/map = %q/%q/%d", room, region, playMap)
	}
	if got := dgs.GameData.GetNumDetectedPlayers(); got != 2 {
		t.Fatalf("detected players = %d, want 2", got)
	}
	if p, ok := dgs.GameData.GetByName("Soup"); !ok || p.IsAlive || p.Color != game.Cyan {
		t.Errorf("Soup player data = %+v (found=%v)", p, ok)
	}
	if p, ok := dgs.GameData.GetByName("Dev"); !ok || !p.IsAlive || p.Color != game.Red {
		t.Errorf("Dev player data = %+v (found=%v)", p, ok)
	}
}

// TestGameState_JSONShapeMatchesFixture fails when a field is added to, removed from, or renamed on GameState
// (or UserData, GameStateMessage, amongus.GameData) without updating the fixture. That is deliberate: the blob
// lives in Redis and is read by every shard, so a shape change needs a compatibility plan.
func TestGameState_JSONShapeMatchesFixture(t *testing.T) {
	var fixture interface{}
	if err := json.Unmarshal(loadGameStateFixture(t), &fixture); err != nil {
		t.Fatalf("failed to decode fixture: %v", err)
	}

	// build a fresh state with one user and one player so the nested shapes are populated
	dgs := NewDiscordGameState("1")
	dgs.UserData["2"] = UserData{User: User{UserID: "2"}}
	dgs.GameData.UpdatePlayer(game.Player{Name: "p", Color: game.Red})
	encoded, err := json.Marshal(dgs)
	if err != nil {
		t.Fatalf("failed to encode game state: %v", err)
	}
	var current interface{}
	if err := json.Unmarshal(encoded, &current); err != nil {
		t.Fatalf("failed to decode encoded game state: %v", err)
	}

	// the user/player maps are keyed by ID/name, so compare one representative entry from each
	normalize := func(v interface{}) interface{} {
		shape := jsonShape(v).(map[string]interface{})
		for _, mapKey := range []string{"userData"} {
			if m, ok := shape[mapKey].(map[string]interface{}); ok {
				shape[mapKey] = firstValue(m)
			}
		}
		if au, ok := shape["amongUsData"].(map[string]interface{}); ok {
			if m, ok := au["playerData"].(map[string]interface{}); ok {
				au["playerData"] = firstValue(m)
			}
		}
		return shape
	}

	if want, got := normalize(fixture), normalize(current); !reflect.DeepEqual(want, got) {
		t.Errorf("GameState JSON shape changed.\n  fixture: %v\n  current: %v\nUpdate %s if this change is intentional, and consider games in progress during a rolling deploy.",
			want, got, gameStateFixturePath)
	}
}

func firstValue(m map[string]interface{}) interface{} {
	for _, v := range m {
		return v
	}
	return nil
}

// A decode -> encode -> decode cycle must be lossless, since the state is rewritten to Redis on every event.
func TestGameState_RoundTrip(t *testing.T) {
	var dgs GameState
	if err := json.Unmarshal(loadGameStateFixture(t), &dgs); err != nil {
		t.Fatalf("failed to decode fixture: %v", err)
	}
	encoded, err := json.Marshal(&dgs)
	if err != nil {
		t.Fatalf("failed to encode: %v", err)
	}

	var want, got map[string]interface{}
	if err := json.Unmarshal(loadGameStateFixture(t), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Errorf("round trip altered the game state.\n  want: %v\n  got:  %v", want, got)
	}
}

// Reset must clear everything except the guild ID, since the same GameState is reused across games in a guild.
func TestGameState_ResetKeepsGuildID(t *testing.T) {
	var dgs GameState
	if err := json.Unmarshal(loadGameStateFixture(t), &dgs); err != nil {
		t.Fatalf("failed to decode fixture: %v", err)
	}
	dgs.Reset()

	fresh := NewDiscordGameState("123456789012345678")
	if !reflect.DeepEqual(&dgs, fresh) {
		t.Errorf("Reset state differs from a fresh state.\n  reset: %+v\n  fresh: %+v", dgs, *fresh)
	}
}

// A player with a color the bot doesn't know, such as one a role mod adds, is left out of the player list without
// taking anyone else with them.
func TestGameState_ToEmojiEmbedFieldsSkipsUnknownColors(t *testing.T) {
	dgs := NewDiscordGameState("123456789012345678")
	dgs.GameData.PlayerData = map[string]amongus.PlayerData{
		"modded": {Name: "modded", Color: 18, IsAlive: true},
	}
	for color := game.Red; color <= game.Coral; color++ {
		name := game.GetColorStringForInt(color)
		dgs.GameData.PlayerData[name] = amongus.PlayerData{Name: name, Color: color, IsAlive: true}
	}

	// Map order is random, so the modded player lands at a different point in the loop on each run.
	for i := 0; i < 20; i++ {
		fields := dgs.ToEmojiEmbedFields(GlobalAlivenessEmojis, settings.MakeGuildSettings())
		if len(fields) != 18 {
			t.Fatalf("got %d fields, want all 18 known colors", len(fields))
		}
		for _, field := range fields {
			if field.Name == "modded" {
				t.Fatal("the player with an unknown color was listed")
			}
		}
	}
}

// A game's players are keyed by name, so two of them can be recorded with one color, and in production some were. The
// list used to count both and fill one slot, leaving a nil field at its end. Discord refuses a new status message
// over that ("List item values of ModelType are required"), and the bot's own check silently dropped every edit.
func TestGameState_ToEmojiEmbedFieldsWithASharedColorLeavesNoGaps(t *testing.T) {
	dgs := NewDiscordGameState("123456789012345678")
	dgs.GameData.PlayerData = map[string]amongus.PlayerData{
		"alice":   {Name: "alice", Color: game.Red, IsAlive: true},
		"alice-2": {Name: "alice-2", Color: game.Red, IsAlive: true},
		"bob":     {Name: "bob", Color: game.Blue, IsAlive: true},
		"carol":   {Name: "carol", Color: game.Green, IsAlive: true},
	}

	// Map order is random, so which of the two is listed differs between runs.
	for i := 0; i < 20; i++ {
		fields := dgs.ToEmojiEmbedFields(GlobalAlivenessEmojis, settings.MakeGuildSettings())
		if len(fields) != 3 {
			t.Fatalf("got %d fields, want one for each of the 3 colors in use", len(fields))
		}
		for n, field := range fields {
			if field == nil {
				t.Fatalf("field %d of %d is nil", n, len(fields))
			}
		}
		if !ValidFields(&discordgo.MessageEmbed{Fields: fields}) {
			t.Fatalf("fields would not be sent: %+v", fields)
		}
	}
}

// Discord refuses an embed with a field name over 256 characters ("Must be 256 or fewer in length"). A player's name
// is the field name, and a modded game can report one of any length.
func TestGameState_ToEmojiEmbedFieldsShortensOverlongNames(t *testing.T) {
	for name, playerName := range map[string]string{
		"ascii":             strings.Repeat("a", 300),
		"two units a piece": strings.Repeat("\U0001F600", 200),
		"mixed":             "a" + strings.Repeat("\U0001F600", 200),
	} {
		t.Run(name, func(t *testing.T) {
			dgs := NewDiscordGameState("123456789012345678")
			dgs.GameData.PlayerData = map[string]amongus.PlayerData{
				playerName: {Name: playerName, Color: game.Red, IsAlive: true},
			}

			fields := dgs.ToEmojiEmbedFields(GlobalAlivenessEmojis, settings.MakeGuildSettings())

			if len(fields) != 1 {
				t.Fatalf("got %d fields, want 1", len(fields))
			}
			got := fields[0].Name
			if units := len(utf16.Encode([]rune(got))); units > 256 {
				t.Errorf("field name is %d characters as Discord counts them, want at most 256", units)
			}
			if got == "" || !utf8.ValidString(got) || !strings.HasPrefix(playerName, got) {
				t.Errorf("field name %q is not a clean start of the player's name", got)
			}
		})
	}

	short := "alice"
	dgs := NewDiscordGameState("123456789012345678")
	dgs.GameData.PlayerData = map[string]amongus.PlayerData{short: {Name: short, Color: game.Red, IsAlive: true}}
	if got := dgs.ToEmojiEmbedFields(GlobalAlivenessEmojis, settings.MakeGuildSettings())[0].Name; got != short {
		t.Errorf("field name = %q, want an ordinary name left alone: %q", got, short)
	}
}
