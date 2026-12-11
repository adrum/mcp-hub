//go:build !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeRemote is a Streamable HTTP MCP server: it wants an API key, hands
// out a session, answers tools/list as server-sent events and tools/call as
// JSON, and records what the hub sent.
type fakeRemote struct {
	mu       sync.Mutex
	sessions []string
	versions []string
	deleted  bool
}

func (f *fakeRemote) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		case http.MethodDelete:
			f.mu.Lock()
			f.deleted = true
			f.mu.Unlock()
			return
		}
		f.mu.Lock()
		f.sessions = append(f.sessions, r.Header.Get("Mcp-Session-Id"))
		f.versions = append(f.versions, r.Header.Get("MCP-Protocol-Version"))
		f.mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		var msg map[string]any
		json.Unmarshal(b, &msg)
		id, hasID := msg["id"]
		if !hasID {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		reply := func(result any) map[string]any { return map[string]any{"jsonrpc": "2.0", "id": id, "result": result} }
		switch msg["method"] {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-1")
			json.NewEncoder(w).Encode(reply(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "remote", "version": "1"}}))
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			b, _ := json.Marshal(reply(map[string]any{"tools": []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}))
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		case "tools/call":
			params, _ := msg["params"].(map[string]any)
			args, _ := params["arguments"].(map[string]any)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": "remote " + fmt.Sprint(args["text"])}}}))
		default:
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "nope"}})
		}
	})
}

func TestRemoteServersThroughTheHub(t *testing.T) {
	e := newEnv(t)
	f := &fakeRemote{}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	e.startDaemon()
	if r := e.cli("servers", "add", "docs", "--url", srv.URL, "--header", "Authorization=Bearer good"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if show := e.cli("servers", "show", "docs"); show["url"] != srv.URL || dig(show, "headers", "Authorization") != "Bearer good" {
		t.Fatal(show)
	}
	s := e.shim()
	s.initialize()
	if got := s.toolNames(); !slices.Equal(got, []string{"docs_echo"}) {
		t.Fatal(got)
	}
	if got := text(t, s.call("docs_echo", map[string]any{"text": "hi"})); got != "remote hi" {
		t.Fatal(got)
	}
	st := e.serverState("docs")
	if st["state"] != "running" || st["remote"] != true {
		t.Fatal(st)
	}
	f.mu.Lock()
	if f.sessions[0] != "" || !slices.Contains(f.sessions, "sess-1") || !slices.Contains(f.versions, "2025-06-18") {
		t.Fatal(f.sessions, f.versions)
	}
	f.mu.Unlock()

	// A refused key says why.
	e.cli("servers", "set", "docs", "--header", "Authorization=Bearer bad")
	waitFor(t, "the new header", func() bool { return e.serverState("docs")["state"] != "running" })
	r := s.call("docs_echo", map[string]any{"text": "x"})
	if !isError(r) || !strings.Contains(text(t, r), "API key") {
		t.Fatal(r)
	}

	// Stopping ends the remote session.
	e.cli("servers", "set", "docs", "--header", "Authorization=Bearer good")
	waitFor(t, "a good call", func() bool { return !isError(s.call("docs_echo", map[string]any{"text": "y"})) })
	e.cli("servers", "restart", "docs")
	waitFor(t, "the session to end", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.deleted })
}

func TestRemoteAgentServersMoveToTheHub(t *testing.T) {
	e := newEnv(t)
	e.fakeAgents()
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"docs": map[string]any{"type": "http", "url": "https://example.com/mcp", "headers": map[string]any{"X-Key": "k"}},
	}})
	os.WriteFile(filepath.Join(e.userHome(), ".claude.json"), b, 0o644)
	got := agentServers(e, "claude-code")["docs"]
	if got["shareable"] != true || !strings.Contains(fmt.Sprint(got["caution"]), "OAuth") {
		t.Fatal(got)
	}
	if r := e.cli("agents", "servers", "move", "claude-code", "docs"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if show := e.cli("servers", "show", "docs"); show["url"] != "https://example.com/mcp" || dig(show, "headers", "X-Key") != "k" {
		t.Fatal(show)
	}
}
