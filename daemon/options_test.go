package daemon

import (
	"testing"

	"github.com/adrum/mcp-hub/config"
)

// The hub's skills live in its own layout's store, not the default one: an
// app embedding the hub (Butler) must not see the standalone app's store.
func TestSkillsHomeFollowsTheLayout(t *testing.T) {
	l := config.ButlerLayout(t.TempDir())
	if got := (Options{Layout: l}).skillsHome().Store; got != l.SkillsDir {
		t.Fatalf("store %s, want %s", got, l.SkillsDir)
	}
}
