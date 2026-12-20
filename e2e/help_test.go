//go:build !windows

package e2e

import (
	"strings"
	"testing"
)

// An embedding app's help names its own command and app.
func TestHelpNamesTheEmbeddingApp(t *testing.T) {
	e := newEnv(t)
	e.bin = embedBin
	e.extra = []string{"EMBED_PARENT=butler", "EMBED_APP_NAME=Butler"}
	for _, args := range [][]string{{"ai"}, {"ai", "skills"}, {"ai", "skills", "export"}, {"ai", "skills", "add"}, {"ai", "servers", "add"}} {
		out, err := e.cliRaw(append(args, "--help")...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if s := string(out); strings.Contains(s, "mcp-hub ") || strings.Contains(s, "MCP Hub") {
			t.Errorf("%v:\n%s", args, s)
		}
	}
	out, _ := e.cliRaw("ai", "skills", "export", "--help")
	if !strings.Contains(string(out), "butler ai skills export swiftui-specialist") {
		t.Errorf("%s", out)
	}
}
