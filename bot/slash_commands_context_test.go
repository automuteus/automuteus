package bot

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestInteractionLogContext(t *testing.T) {
	cases := []struct {
		name string
		i    *discordgo.InteractionCreate
		want string
	}{
		{"guild slash command", &discordgo.InteractionCreate{
			Interaction: &discordgo.Interaction{
				ID:        "111",
				Type:      discordgo.InteractionApplicationCommand,
				GuildID:   "222",
				ChannelID: "333",
				Data:      discordgo.ApplicationCommandInteractionData{ID: "111", Name: "help"},
				Member:    &discordgo.Member{User: &discordgo.User{ID: "444"}},
			},
		}, `interaction=111 type=ApplicationCommand trigger="/help" user=444 guild=222 channel=333`},
		{"dm slash command", &discordgo.InteractionCreate{
			Interaction: &discordgo.Interaction{
				ID:   "777",
				Type: discordgo.InteractionApplicationCommand,
				Data: discordgo.ApplicationCommandInteractionData{ID: "777", Name: "info"},
				User: &discordgo.User{ID: "888"},
			},
		}, `interaction=777 type=ApplicationCommand trigger="/info" user=888 guild= channel=`},
		{"message component click", &discordgo.InteractionCreate{
			Interaction: &discordgo.Interaction{
				ID:        "555",
				Type:      discordgo.InteractionMessageComponent,
				GuildID:   "222",
				ChannelID: "333",
				Data:      discordgo.MessageComponentInteractionData{CustomID: "color-select"},
				Member:    &discordgo.Member{User: &discordgo.User{ID: "666"}},
			},
		}, `interaction=555 type=MessageComponent trigger="color-select" user=666 guild=222 channel=333`},
		{"command type with component data", &discordgo.InteractionCreate{
			Interaction: &discordgo.Interaction{
				ID:   "321",
				Type: discordgo.InteractionApplicationCommand,
				Data: discordgo.MessageComponentInteractionData{CustomID: "color-select"},
				User: &discordgo.User{ID: "888"},
			},
		}, `interaction=321 type=ApplicationCommand trigger="color-select" user=888 guild= channel=`},
		{"unknown user", &discordgo.InteractionCreate{
			Interaction: &discordgo.Interaction{
				ID:        "123",
				Type:      discordgo.InteractionApplicationCommand,
				GuildID:   "222",
				ChannelID: "333",
				Data:      discordgo.ApplicationCommandInteractionData{ID: "123", Name: "new"},
			},
		}, `interaction=123 type=ApplicationCommand trigger="/new" user=<unknown> guild=222 channel=333`},
		{"unknown interaction type", &discordgo.InteractionCreate{
			Interaction: &discordgo.Interaction{
				ID:        "999",
				GuildID:   "222",
				ChannelID: "333",
				Member:    &discordgo.Member{User: &discordgo.User{ID: "444"}},
			},
		}, `interaction=999 type=InteractionType(0) trigger="unknown" user=444 guild=222 channel=333`},
	}
	for _, c := range cases {
		if got := interactionLogContext(c.i); got != c.want {
			t.Errorf("%s: context = %q, want %q", c.name, got, c.want)
		}
	}
}
