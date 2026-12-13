package daemon

import (
	"path/filepath"
	"testing"

	"github.com/adrum/mcp-hub/config"
)

// The hub's skills live in its own layout's store, not the default one: an
// app embedding the hub (Butler) must not see the standalone app's store.
func TestSkillsHomeFollowsTheLayout(t *testing.T) {
	l := testLayout(t.TempDir())
	if got := (Options{Layout: l}).skillsHome().Store; got != l.SkillsDir {
		t.Fatalf("store %s, want %s", got, l.SkillsDir)
	}
}

// testLayout is a layout with everything under root.
func testLayout(root string) config.Layout {
	return config.Layout{
		ConfigFile: filepath.Join(root, "Config", "servers.json"),
		CacheDir:   filepath.Join(root, "Data", "cache"),
		SkillsDir:  filepath.Join(root, "Data", "skills"),
		Socket:     filepath.Join(root, "Run", "hub.sock"),
		LogFile:    filepath.Join(root, "Logs", "hub.log"),
	}
}
