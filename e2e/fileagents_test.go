//go:build !windows

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeJSONFile(t *testing.T, path, body string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Claude Desktop, Cursor and VS Code keep their servers in JSON files: the
// hub lists, adds, removes and moves them there, keeping the files' other
// settings and order, and won't rewrite a file with comments.
func TestFileAgentsAreManaged(t *testing.T) {
	e := newEnv(t)
	for _, app := range []string{"Claude", "Cursor", "Visual Studio Code"} {
		os.MkdirAll(filepath.Join(e.userHome(), "Applications", app+".app"), 0o755)
	}
	support := filepath.Join(e.userHome(), "Library", "Application Support")
	desktop := filepath.Join(support, "Claude", "claude_desktop_config.json")
	cursor := filepath.Join(e.userHome(), ".cursor", "mcp.json")
	vscode := filepath.Join(support, "Code", "User", "mcp.json")
	writeJSONFile(t, desktop, `{"globalShortcut": "Cmd+Space", "mcpServers": {"tools": {"command": "`+fakeBin+`", "args": ["--name", "tools"]}}}`)
	toolsJSON, _ := json.Marshal(fakeBin)
	writeJSONFile(t, cursor, `{
  "mcpServers": {
    "tools": {"command": `+string(toolsJSON)+`, "args": ["--name", "tools", "--tools", "a"]},
    "docs": {"url": "https://example.com/mcp", "headers": {"X-Key": "k"}}
  },
  "zzz": 1
}`)
	writeJSONFile(t, vscode, `{
  // my servers
  "servers": {
    "gh": {"type": "http", "url": "https://api.example.com/mcp/"},
    "local": {"type": "stdio", "command": "/bin/echo", "args": ["hi"],},
  },
  "inputs": []
}`)

	if s := agentServers(e, "claude-desktop"); s["tools"]["command"] != fakeBin || s["tools"]["shareable"] != true {
		t.Fatal(s)
	}
	cs := agentServers(e, "cursor")
	if cs["docs"]["transport"] != "http" || dig(cs["docs"], "headers", "X-Key") != "k" || cs["tools"]["transport"] != "stdio" {
		t.Fatal(cs)
	}
	vs := agentServers(e, "vscode")
	if vs["gh"]["transport"] != "http" || dig(vs["local"], "args", 0) != "hi" {
		t.Fatal(vs)
	}

	// Remote servers can't go in Claude Desktop's file.
	if r := e.cli("agents", "servers", "add", "claude-desktop", "docs", "--url", "https://example.com/mcp"); !strings.Contains(r["error"].(string), "Connectors") {
		t.Fatal(r)
	}
	// VS Code's file has comments: listed, never rewritten.
	before, _ := os.ReadFile(vscode)
	if r := e.cli("agents", "servers", "add", "vscode", "x", "--", "/bin/echo"); !strings.Contains(r["error"].(string), "comments") {
		t.Fatal(r)
	}
	if after, _ := os.ReadFile(vscode); string(after) != string(before) {
		t.Fatal("VS Code's file changed")
	}
	// An empty file has no servers (VS Code leaves one behind).
	writeJSONFile(t, vscode, "")
	if s := agentServers(e, "vscode"); len(s) != 0 {
		t.Fatal(s)
	}
	writeJSONFile(t, vscode, `{"servers": {}, "inputs": []}`)
	if r := e.cli("agents", "add", "vscode"); r["exitError"] != nil {
		t.Fatal(r)
	}
	b, _ := os.ReadFile(vscode)
	var vdoc map[string]any
	json.Unmarshal(b, &vdoc)
	if dig(vdoc, "servers", "mcp-hub", "type") != "stdio" || vdoc["inputs"] == nil {
		t.Fatalf("VS Code entry: %s", b)
	}

	// Move Cursor's servers to the hub: the hub gets them, Cursor gets the
	// hub, and its other settings stay where they were.
	if r := e.cli("agents", "servers", "move", "cursor", "--all"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if len(e.serverState("tools")) == 0 || len(e.serverState("docs")) == 0 {
		t.Fatal("not in the hub")
	}
	cs = agentServers(e, "cursor")
	if cs["mcp-hub"]["isHub"] != true || cs["tools"] != nil || cs["docs"] != nil {
		t.Fatal(cs)
	}
	b, _ = os.ReadFile(cursor)
	if text := string(b); !strings.Contains(text, `"zzz": 1`) || strings.Index(text, "mcpServers") > strings.Index(text, "zzz") {
		t.Fatalf("Cursor's file: %s", text)
	}

	// Claude Desktop: add the hub, remove the duplicate.
	if r := e.cli("agents", "add", "claude-desktop"); r["exitError"] != nil {
		t.Fatal(r)
	}
	e.cli("agents", "servers", "remove", "claude-desktop", "tools")
	b, _ = os.ReadFile(desktop)
	var ddoc map[string]any
	json.Unmarshal(b, &ddoc)
	if ddoc["globalShortcut"] != "Cmd+Space" || dig(ddoc, "mcpServers", "tools") != nil || dig(ddoc, "mcpServers", "mcp-hub", "command") == nil {
		t.Fatalf("Claude Desktop's file: %s", b)
	}
	backups, _ := os.ReadDir(filepath.Join(e.home(), "Data", "backups"))
	if len(backups) < 4 {
		t.Fatalf("backups: %d", len(backups))
	}
}

// Hub servers move back to an agent: added there as the hub ran them, and
// taken out of the hub unless kept.
func TestServersMoveBackToAnAgent(t *testing.T) {
	e := newEnv(t)
	for _, app := range []string{"Claude", "Cursor"} {
		os.MkdirAll(filepath.Join(e.userHome(), "Applications", app+".app"), 0o755)
	}
	tools := e.fake("tools", []string{"echo"})
	tools["env"] = map[string]any{"K": "v"}
	e.writeConfig(tools, map[string]any{"name": "docs", "url": "https://example.com/mcp", "headers": map[string]any{"X-Key": "k"}})

	if r := e.cli("servers", "move", "tools", "--to", "cursor"); r["exitError"] != nil {
		t.Fatal(r)
	}
	cs := agentServers(e, "cursor")
	if cs["tools"]["command"] != fakeBin || dig(cs["tools"], "env", "K") != "v" {
		t.Fatalf("in Cursor: %v", cs["tools"])
	}
	if len(e.serverState("tools")) != 0 {
		t.Fatal("still in the hub")
	}

	// Claude Desktop can't take a remote server; nothing changes.
	if r := e.cli("servers", "move", "docs", "--to", "claude-desktop"); r["exitError"] == nil {
		t.Fatal(r)
	}
	if len(e.serverState("docs")) == 0 {
		t.Fatal("docs left the hub after a failed move")
	}
	// --keep leaves it in the hub; a second move finds it already there.
	for range 2 {
		if r := e.cli("servers", "move", "docs", "--to", "cursor", "--keep"); r["exitError"] != nil {
			t.Fatal(r)
		}
	}
	if s := agentServers(e, "cursor")["docs"]; s["url"] != "https://example.com/mcp" || dig(s, "headers", "X-Key") != "k" || len(e.serverState("docs")) == 0 {
		t.Fatalf("docs: %v", s)
	}
	// A different server of that name in the agent stops the move.
	e.cli("servers", "add", "tools", "--command-line", "/bin/echo other")
	if r := e.cli("servers", "move", "tools", "--to", "cursor"); r["exitError"] == nil || len(e.serverState("tools")) == 0 {
		t.Fatalf("moved over a different server: %v", r)
	}
}

// agents servers move --keep copies into the hub and leaves the agent's
// config exactly as it was (it doesn't get the hub either).
func TestAgentServersMoveKeep(t *testing.T) {
	e := newEnv(t)
	os.MkdirAll(filepath.Join(e.userHome(), "Applications", "Cursor.app"), 0o755)
	cursor := filepath.Join(e.userHome(), ".cursor", "mcp.json")
	toolsJSON, _ := json.Marshal(fakeBin)
	writeJSONFile(t, cursor, `{"mcpServers": {"tools": {"command": `+string(toolsJSON)+`, "args": ["--name", "tools"]}}}`)
	before, _ := os.ReadFile(cursor)
	r := e.cli("agents", "servers", "move", "cursor", "tools", "--keep")
	if r["exitError"] != nil || dig(r, "results", 0, "status") != "copied" {
		t.Fatal(r)
	}
	if len(e.serverState("tools")) == 0 {
		t.Fatal("not in the hub")
	}
	if after, _ := os.ReadFile(cursor); string(after) != string(before) {
		t.Fatalf("Cursor's config changed: %s", after)
	}
	if backups, _ := os.ReadDir(filepath.Join(e.home(), "Data", "backups")); len(backups) != 0 {
		t.Fatal("backed up a config it didn't change")
	}
}

// OpenCode keeps its servers under "mcp", with the command as one list.
func TestOpenCodeAgent(t *testing.T) {
	e := newEnv(t)
	bin := filepath.Join(e.userHome(), ".opencode", "bin", "opencode")
	writeJSONFile(t, bin, "")
	file := filepath.Join(e.userHome(), ".config", "opencode", "opencode.json")
	writeJSONFile(t, file, `{"$schema": "https://opencode.ai/config.json",
  "mcp": {
    "tools": {"type": "local", "command": ["`+fakeBin+`", "--name", "tools"], "environment": {"K": "v"}},
    "docs": {"type": "remote", "url": "https://example.com/mcp", "enabled": false}
  },
  "provider": {}}`)
	s := agentServers(e, "opencode")
	if s["tools"]["command"] != fakeBin || dig(s["tools"], "args", 1) != "tools" || dig(s["tools"], "env", "K") != "v" || s["docs"]["transport"] != "http" || s["docs"]["enabled"] != false {
		t.Fatal(s)
	}
	if r := e.cli("agents", "servers", "add", "opencode", "echo", "--", "/bin/echo", "hi"); r["error"] != nil {
		t.Fatal(r)
	}
	var doc map[string]any
	b, _ := os.ReadFile(file)
	json.Unmarshal(b, &doc)
	if got := dig(doc, "mcp", "echo"); got == nil || dig(got, "type") != "local" || dig(got, "command", 1) != "hi" || doc["provider"] == nil {
		t.Fatalf("opencode.json = %s", b)
	}
	// Connecting OpenCode to the hub adds the hub as a local server.
	if r := e.cli("agents", "add", "opencode"); r["exitError"] != nil {
		t.Fatal(r)
	}
	b, _ = os.ReadFile(file)
	doc = nil
	json.Unmarshal(b, &doc)
	hub := dig(doc, "mcp", "mcp-hub")
	if hub == nil || dig(hub, "type") != "local" || dig(hub, "command", 0) == nil {
		t.Fatalf("hub entry: %s", b)
	}
}

// Cursor is Grok Build now; a new install has only the new app name.
func TestGrokBuild(t *testing.T) {
	e := newEnv(t)
	os.MkdirAll(filepath.Join(e.userHome(), "Applications", "Grok Build.app"), 0o755)
	os.MkdirAll(filepath.Join(e.userHome(), ".cursor"), 0o755)
	os.WriteFile(filepath.Join(e.userHome(), ".cursor", "mcp.json"), []byte(`{"mcpServers":{"docs":{"command":"docs-mcp"}}}`), 0o644)
	if r := e.cli("agents", "servers", "move", "grok-build", "docs", "--keep"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if e.serverState("docs")["command"] != "docs-mcp" {
		t.Fatal(e.cli("servers"))
	}
	out, err := e.cliRaw("agents", "servers")
	if err != nil || !strings.Contains(string(out), "Grok Build (") || strings.Contains(string(out), "Grok Build: not installed") {
		t.Fatalf("%v\n%s", err, out)
	}
}
