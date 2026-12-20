//go:build !windows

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
	if got["tools"]["shareable"] != true || got["tools"]["mode"] != nil || got["docs"]["shareable"] != true || got["docs"]["transport"] != "http" {
		t.Fatal(got)
	}
	// Servers that can't serve every session from one process move with
	// the mode they need.
	for name, mode := range map[string]string{"porthole": "per-session", "boost": "per-project", "repl": "per-session", "herd": "per-session"} {
		if got[name]["shareable"] != true || got[name]["mode"] != mode || got[name]["caution"] == nil {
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
	if r["exitError"] != nil || len(r["results"].([]any)) != 6 {
		t.Fatal(r)
	}
	var hubNames []string
	for _, sv := range e.cli("servers")["servers"].([]any) {
		hubNames = append(hubNames, dig(sv, "name").(string))
	}
	slices.Sort(hubNames)
	if !slices.Equal(hubNames, []string{"boost", "docs", "herd", "porthole", "repl", "tools"}) {
		t.Fatal(hubNames)
	}
	if st := e.serverState("porthole"); st["mode"] != "per-session" {
		t.Fatalf("porthole's mode: %v", st)
	}
	if st := e.serverState("boost"); st["mode"] != "per-project" {
		t.Fatalf("boost's mode: %v", st)
	}
	after := agentServers(e, "claude-code")
	if _, ok := after["tools"]; ok {
		t.Fatal("tools still in Claude Code")
	}
	if after["mcp-hub"]["isHub"] != true || after["porthole"] != nil || after["docs"] != nil {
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

// Messages name the embedding app and its command, not MCP Hub's.
func TestAgentMessagesUseTheEmbeddersName(t *testing.T) {
	e := newEnv(t)
	e.fakeAgents()
	e.bin = embedBin
	e.extra = []string{"EMBED_APP_NAME=Butler"}
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"docs":    map[string]any{"type": "http", "url": "https://example.com/mcp"},
		"mcp-hub": map[string]any{"type": "stdio", "command": embedBin},
	}})
	os.WriteFile(filepath.Join(e.userHome(), ".claude.json"), b, 0o644)
	got := agentServers(e, "claude-code")
	caution, _ := got["docs"]["caution"].(string)
	if !strings.Contains(caution, "Sign In in Butler") || !strings.Contains(caution, "servers login docs") || strings.Contains(caution, "MCP Hub") {
		t.Fatalf("caution: %q", caution)
	}
	if got["mcp-hub"]["why"] != "this is Butler" {
		t.Fatalf("why: %v", got["mcp-hub"])
	}
	// The instructions agents get name it too.
	e.writeConfig(e.fake("alpha", []string{"echo", "crash"}))
	e.startDaemon()
	s := e.shim()
	if ins, _ := dig(s.initialize(), "result", "instructions").(string); !strings.HasPrefix(ins, "Butler serves") {
		t.Fatalf("instructions: %q", ins)
	}
	// Errors agents get name it too.
	if got := fmt.Sprint(s.call("alpha_crash", map[string]any{})); !strings.Contains(got, "Butler is restarting it") || strings.Contains(got, "mcp-hub") {
		t.Fatalf("crash: %s", got)
	}
}

// Grok Build's terminal tool: its servers are read from config.toml and
// changed with `grok mcp`; it also loads Claude Code's, which the report
// says, so the hub isn't added a second time.
func TestGrokBuildCLI(t *testing.T) {
	e := newEnv(t)
	e.fakeAgents()
	os.MkdirAll(filepath.Join(e.userHome(), ".grok"), 0o755)
	os.WriteFile(filepath.Join(e.userHome(), ".grok", "config.toml"), []byte(`
disabled_mcp_servers = ["off"]

[mcp_servers.docs]
command = "docs-mcp"
args = ["--fast"]
env = { TOKEN = "t" }

[mcp_servers.off]
command = "off-mcp"

[mcp_servers.far]
url = "https://example.com/mcp"
headers = { A = "b" }
`), 0o644)

	got := agentServers(e, "grok")
	if got["docs"]["command"] != "docs-mcp" || dig(got["docs"], "env", "TOKEN") != "t" || got["off"]["enabled"] != false || got["far"]["transport"] != "http" || got["far"]["url"] != "https://example.com/mcp" {
		t.Fatal(got)
	}

	// Add and remove go through `grok mcp`.
	if r := e.cli("agents", "servers", "add", "grok", "notes", "--env", "K=v", "--", "/bin/echo", "hi"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if s := agentServers(e, "grok-build")["notes"]; s["command"] != "/bin/echo" || dig(s, "env", "K") != "v" {
		t.Fatal(s)
	}
	if r := e.cli("agents", "servers", "remove", "grok", "notes"); r["exitError"] != nil {
		t.Fatal(r)
	}

	// Claude Code's hub entry is Grok's too, unless Grok turned that off.
	agentsOf := func() map[string]any {
		for _, a := range e.cli("agents")["agents"].([]any) {
			if m := a.(map[string]any); m["name"] == "grok" {
				return m
			}
		}
		t.Fatal("no grok in the report")
		return nil
	}
	if g := agentsOf(); g["hubVia"] != nil || len(g["inheritsFrom"].([]any)) != 2 {
		t.Fatal(g)
	}
	e.cli("agents", "add", "claude-code")
	g := agentsOf()
	if via := g["hubVia"].([]any); len(via) != 1 || via[0] != "claude-code" || g["configured"] != false {
		t.Fatal(g)
	}
	f := filepath.Join(e.userHome(), ".grok", "config.toml")
	b, _ := os.ReadFile(f)
	os.WriteFile(f, append(b, "\n[compat.claude]\nmcps = false\n"...), 0o644)
	if g := agentsOf(); g["hubVia"] != nil || len(g["inheritsFrom"].([]any)) != 1 {
		t.Fatal(g)
	}

	// Import reads the TOML, and leaves it alone.
	before, _ := os.ReadFile(f)
	out, err := e.cliRaw("import", "--from", f)
	if err != nil || !strings.Contains(string(out), "+ docs") || !strings.Contains(string(out), "+ off") || strings.Contains(string(out), "claude mcp") {
		t.Fatalf("%v\n%s", err, out)
	}
	if e.serverState("docs")["command"] != "docs-mcp --fast" || e.serverState("off")["enabled"] != false {
		t.Fatal(e.cli("servers"))
	}
	if after, _ := os.ReadFile(f); string(after) != string(before) {
		t.Fatalf("config.toml changed:\n%s", after)
	}
}
