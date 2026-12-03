package command

import (
	"strings"
	"testing"

	"github.com/automuteus/automuteus/v8/pkg/settings"
)

func TestDmResponsePointsToAvailableCommands(t *testing.T) {
	resp := DmResponse(settings.MakeGuildSettings())

	if resp.Data.Content == "" {
		t.Fatal("DM response should have content")
	}
	for _, want := range []string{"/help", "/info"} {
		if !strings.Contains(resp.Data.Content, want) {
			t.Errorf("DM response should point users to %s, got %q", want, resp.Data.Content)
		}
	}
	if strings.Contains(resp.Data.Content, "don't respond") {
		t.Errorf("DM response should no longer claim the bot ignores DMs, got %q", resp.Data.Content)
	}
}
