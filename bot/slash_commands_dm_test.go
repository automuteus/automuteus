package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/automuteus/automuteus/v8/bot/command"
	redis_common "github.com/automuteus/automuteus/v8/common"
	"github.com/automuteus/automuteus/v8/pkg/rediskey"
	storageutils "github.com/automuteus/automuteus/v8/pkg/storage"
	"github.com/bwmarrin/discordgo"
)

// dmCommandInteraction builds a slash-command interaction sent in a DM: no member, only the user.
func dmCommandInteraction(id, cmdName string, options []*discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:   id,
			Type: discordgo.InteractionApplicationCommand,
			Data: discordgo.ApplicationCommandInteractionData{
				ID:      id,
				Name:    cmdName,
				Options: options,
			},
			User: &discordgo.User{ID: "10"},
		},
	}
}

func TestSlashCommand_DMHelpResponds(t *testing.T) {
	bot, _ := newTestBot(t)
	withRedis(t, bot)
	pending := &rateLimitReservation{client: bot.RedisInterface.client}

	resp := bot.slashCommandHandler(nil, dmCommandInteraction("1", command.Help.Name, nil), pending)
	if resp == nil || resp.Data == nil || len(resp.Data.Embeds) != 1 {
		t.Fatalf("help in a DM should answer with the help embed, got %+v", resp)
	}
	if !strings.Contains(resp.Data.Embeds[0].Title, "AutoMuteUs Bot Commands") {
		t.Errorf("help embed title = %q, want the commands overview", resp.Data.Embeds[0].Title)
	}
}

func TestSlashCommand_DMInfoResponds(t *testing.T) {
	bot, _ := newTestBot(t)
	_, client := withRedis(t, bot)
	bot.PrimarySession = &discordgo.Session{}
	bot.PostgresInterface = &storageutils.PsqlInterface{}
	// seed the cached counters so getInfo never touches the nil pool
	for _, key := range []string{rediskey.TotalGuilds, rediskey.TotalUsers, rediskey.TotalGames} {
		if err := client.Set(context.Background(), key, 5, time.Hour).Err(); err != nil {
			t.Fatalf("seeding %s: %v", key, err)
		}
	}
	pending := &rateLimitReservation{client: bot.RedisInterface.client}

	resp := bot.slashCommandHandler(nil, dmCommandInteraction("2", command.Info.Name, nil), pending)
	if resp == nil || resp.Data == nil || len(resp.Data.Embeds) != 1 {
		t.Fatalf("info in a DM should answer with the info embed, got %+v", resp)
	}
	embed := resp.Data.Embeds[0]
	if !strings.Contains(embed.Title, "Bot Info") || len(embed.Fields) != 12 {
		t.Errorf("info embed title = %q, fields = %d, want the bot info with 12 fields", embed.Title, len(embed.Fields))
	}
}

func TestSlashCommand_DMOtherCommandDeclined(t *testing.T) {
	bot, _ := newTestBot(t)
	withRedis(t, bot)
	pending := &rateLimitReservation{client: bot.RedisInterface.client}

	resp := bot.slashCommandHandler(nil, dmCommandInteraction("3", command.New.Name, nil), pending)
	if resp == nil || resp.Data == nil {
		t.Fatalf("a game command in a DM should still get a response, got %+v", resp)
	}
	if !strings.Contains(resp.Data.Content, "server text channel") {
		t.Errorf("a game command in a DM should point to a server text channel, got %q", resp.Data.Content)
	}
	for _, cmd := range []string{"/help", "/info"} {
		if !strings.Contains(resp.Data.Content, cmd) {
			t.Errorf("DM response should mention %s, got %q", cmd, resp.Data.Content)
		}
	}
}

func TestSlashCommand_DMBannedUserIgnored(t *testing.T) {
	bot, _ := newTestBot(t)
	_, client := withRedis(t, bot)
	if err := client.Set(context.Background(), redis_common.UserSoftbanKey("10"), "", time.Hour).Err(); err != nil {
		t.Fatalf("seeding softban: %v", err)
	}
	pending := &rateLimitReservation{client: bot.RedisInterface.client}

	resp := bot.slashCommandHandler(nil, dmCommandInteraction("4", command.Help.Name, nil), pending)
	if resp != nil {
		t.Errorf("a banned user should be ignored in DMs too, got %+v", resp)
	}
}

func TestSlashCommand_DMRateLimitedUserWarned(t *testing.T) {
	bot, _ := newTestBot(t)
	_, client := withRedis(t, bot)
	if err := client.Set(context.Background(), redis_common.UserRateLimitGeneralKey("10"), "1", time.Minute).Err(); err != nil {
		t.Fatalf("seeding rate limit: %v", err)
	}
	pending := &rateLimitReservation{client: bot.RedisInterface.client}

	resp := bot.slashCommandHandler(nil, dmCommandInteraction("5", command.Help.Name, nil), pending)
	if resp == nil || resp.Data == nil || !strings.Contains(resp.Data.Content, "stop spamming") {
		t.Fatalf("a rate-limited user should get the softban warning, got %+v", resp)
	}
}
