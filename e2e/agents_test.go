package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func agentServers(e *env, agent string) map[string]map[string]any {
	rep := e.cli("agents", "servers", agent)
	out := map[string]map[string]any{}
	for _, s := range dig(rep, "agents", 0, "servers").([]any) {
		m := s.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

// Claude Code's and Codex's own servers: listed against the hub, added,
// changed and removed through their CLIs (configs backed up), and moved to
// the hub.
func TestAgentServersAreManagedAndMovedToTheHub(t *testing.T) {
	e := newEnv(t)
	e.fakeAgents()
	claudeJSON := map[string]any{"numStartups": 7, "mcpServers": map[string]any{
		"tools":    map[string]any{"type": "stdio", "command": fakeBin, "args": []any{"--name", "tools", "--tools", "a"}},
		"porthole": map[string]any{"type": "stdio", "command": "/Applications/Porthole.app/Contents/MacOS/porthole-mcp"},
		"docs":     map[string]any{"type": "http", "url": "https://example.com/mcp"},
		"boost":    map[string]any{"type": "stdio", "command": "php", "args": []any{"artisan", "boost:mcp"}},
		"repl":     map[string]any{"type": "stdio", "command": "/Applications/ChatGPT.app/Contents/Resources/node_repl"},
		"herd":     map[string]any{"type": "stdio", "command": "php", "args": []any{"/Applications/Herd.app/Contents/Resources/herd-mcp.phar"}},
	}}
	b, _ := json.Marshal(claudeJSON)
	os.WriteFile(filepath.Join(e.userHome(), ".claude.json"), b, 0o644)

	got := agentServers(e, "claude-code")
	if got["tools"]["shareable"] != true || got["porthole"]["shareable"] != false || got["docs"]["shareable"] != true || got["docs"]["transport"] != "http" {
		t.Fatal(got)
	}
	for name, why := range map[string]string{"boost": "artisan", "repl": "ChatGPT", "herd": "Herd"} {
		if got[name]["shareable"] != false || !strings.Contains(fmt.Sprint(got[name]["why"]), why) {
			t.Fatal(name, got[name])
		}
	}

	// Add, change, remove on Codex.
	if r := e.cli("agents", "servers", "add", "codex", "notes", "--env", "K=v", "--", "/bin/echo", "hi"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if s := agentServers(e, "codex")["notes"]; s["command"] != "/bin/echo" || dig(s, "env", "K") != "v" {
		t.Fatal(s)
	}
	e.cli("agents", "servers", "set", "codex", "notes", "--", "/bin/echo", "bye")
	if s := agentServers(e, "codex")["notes"]; dig(s, "args", 0) != "bye" || s["env"] != nil {
		t.Fatal(s)
	}
	e.cli("agents", "servers", "remove", "codex", "notes")
	if _, ok := agentServers(e, "codex")["notes"]; ok {
		t.Fatal("still there")
	}
	if r := e.cli("agents", "servers", "set", "codex", "nope", "--", "x"); r["error"] == nil {
		t.Fatal(r)
	}

	// Move everything shareable from Claude Code to the hub.
	r := e.cli("agents", "servers", "move", "claude-code", "--all")
	if r["exitError"] != nil || len(r["results"].([]any)) != 2 {
		t.Fatal(r)
	}
	var hubNames []string
	for _, sv := range e.cli("servers")["servers"].([]any) {
		hubNames = append(hubNames, dig(sv, "name").(string))
	}
	slices.Sort(hubNames)
	if !slices.Equal(hubNames, []string{"docs", "tools"}) {
		t.Fatal(hubNames)
	}
	after := agentServers(e, "claude-code")
	if _, ok := after["tools"]; ok {
		t.Fatal("tools still in Claude Code")
	}
	if after["mcp-hub"]["isHub"] != true || after["porthole"] == nil || after["docs"] != nil {
		t.Fatal(after)
	}
	if rep := e.cli("agents", "servers", "claude-code"); dig(rep, "agents", 0, "hubAdded") != true {
		t.Fatal(rep)
	}
	// Claude Code's other settings survived, and its config was backed up.
	b, _ = os.ReadFile(filepath.Join(e.userHome(), ".claude.json"))
	if !strings.Contains(string(b), `"numStartups"`) {
		t.Fatal("lost other settings")
	}
	backups, _ := os.ReadDir(filepath.Join(e.home(), "Data", "backups"))
	if len(backups) == 0 {
		t.Fatal("no backups")
	}
	// Porthole can't be moved yet.
	if r := e.cli("agents", "servers", "move", "claude-code", "porthole"); !strings.Contains(r["error"].(string), "per-session") {
		t.Fatal(r)
	}
	// The agents report sees the hub in Claude Code, not Codex.
	agentsRep := e.cli("agents")
	var names []string
	for _, a := range agentsRep["agents"].([]any) {
		if dig(a, "configured") == true {
			names = append(names, dig(a, "name").(string))
		}
	}
	if !slices.Equal(names, []string{"claude-code"}) {
		t.Fatal(agentsRep)
	}
	if r := e.cli("agents", "add", "codex"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if agentServers(e, "codex")["mcp-hub"]["isHub"] != true {
		t.Fatal("hub not in codex")
	}
}
