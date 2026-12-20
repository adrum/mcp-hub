//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportFromOpenCode(t *testing.T) {
	e := newEnv(t)
	from := filepath.Join(e.root, "opencode.jsonc")
	original := []byte(`{
	  // comments and trailing commas are allowed here
	  "mcp": {
	    "docs": {"type": "local", "command": ["npx", "-y", "docs-mcp"], "environment": {"TOKEN": "t"}},
	    "off": {"type": "local", "command": ["off-mcp"], "enabled": false},
	    "far": {"type": "remote", "url": "https://example.com/mcp"},
	  },
	}`)
	os.WriteFile(from, original, 0o644)
	out, err := e.cliRaw("import", "--from", from)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"+ docs", "+ off", "- far (remote)"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "claude mcp") {
		t.Errorf("Claude Code's commands for OpenCode:\n%s", out)
	}
	if got := e.serverState("docs")["command"]; got != "npx -y docs-mcp" {
		t.Errorf("docs runs %v", got)
	}
	if got := e.serverState("off")["enabled"]; got != false {
		t.Errorf("off is enabled: %v", got)
	}
	if b, _ := os.ReadFile(e.configFile()); !strings.Contains(string(b), `"TOKEN"`) {
		t.Errorf("environment lost:\n%s", b)
	}
	if b, _ := os.ReadFile(from); string(b) != string(original) {
		t.Error("OpenCode's config changed")
	}
}
