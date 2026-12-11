//go:build !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeModernRemote speaks only MCP 2026-07-28 over Streamable HTTP: every
// POST must carry the version, method and name headers matching the body;
// there are no sessions, GET or DELETE. tools/call echo streams progress
// over SSE; slow returns a task to a client that declared the tasks
// extension; subscriptions/listen holds an SSE stream for list changes.
type fakeModernRemote struct {
	mu        sync.Mutex
	problems  []string
	listeners []chan string
	tasks     int
	grown     bool
}

func (f *fakeModernRemote) problem(format string, args ...any) {
	f.mu.Lock()
	f.problems = append(f.problems, fmt.Sprintf(format, args...))
	f.mu.Unlock()
}

func (f *fakeModernRemote) changed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grown = true
	for _, ch := range f.listeners {
		select {
		case ch <- "notifications/tools/list_changed":
		default:
		}
	}
}

func (f *fakeModernRemote) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			f.problem("%s request", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "" {
			f.problem("session id sent")
		}
		b, _ := io.ReadAll(r.Body)
		var msg map[string]any
		json.Unmarshal(b, &msg)
		params, _ := msg["params"].(map[string]any)
		meta, _ := params["_meta"].(map[string]any)
		id := msg["id"]
		method, _ := msg["method"].(string)
		fail := func(status, code int, text string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": text}})
		}
		if meta["io.modelcontextprotocol/protocolVersion"] != "2026-07-28" {
			fail(http.StatusBadRequest, -32022, "unsupported protocol version")
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != "2026-07-28" || r.Header.Get("Mcp-Method") != method {
			f.problem("headers %v for %s", r.Header, method)
			fail(http.StatusBadRequest, -32020, "header mismatch")
			return
		}
		if method == "tools/call" && r.Header.Get("Mcp-Name") != params["name"] {
			f.problem("Mcp-Name %q for %v", r.Header.Get("Mcp-Name"), params["name"])
		}
		caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
		ext, _ := caps["extensions"].(map[string]any)
		_, wantsTasks := ext["io.modelcontextprotocol/tasks"]
		reply := func(result map[string]any) {
			if result["resultType"] == nil {
				result["resultType"] = "complete"
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		}
		sse := func(m map[string]any) {
			b, _ := json.Marshal(m)
			fmt.Fprintf(w, "data: %s\n\n", b)
			w.(http.Flusher).Flush()
		}
		switch method {
		case "server/discover":
			reply(map[string]any{"supportedVersions": []any{"2026-07-28"}, "capabilities": map[string]any{
				"tools": map[string]any{"listChanged": true}, "extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
				"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "neoweb", "version": "1"}}, "ttlMs": 0, "cacheScope": "public"})
		case "tools/list":
			tools := []any{
				map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "slow", "inputSchema": map[string]any{"type": "object"}},
			}
			f.mu.Lock()
			if f.grown {
				tools = append(tools, map[string]any{"name": "added", "inputSchema": map[string]any{"type": "object"}})
			}
			f.mu.Unlock()
			reply(map[string]any{"tools": tools})
		case "tools/call":
			args, _ := params["arguments"].(map[string]any)
			switch params["name"] {
			case "echo":
				w.Header().Set("Content-Type", "text/event-stream")
				if tok := dig(params, "_meta", "progressToken"); tok != nil {
					sse(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": tok, "progress": 1, "total": 1}})
				}
				sse(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": fmt.Sprint(args["text"])}}}})
			case "slow":
				if !wantsTasks {
					reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": "done now"}}})
					return
				}
				f.mu.Lock()
				f.tasks++
				f.mu.Unlock()
				reply(map[string]any{"resultType": "task", "taskId": "task-a", "status": "working", "ttlMs": 60000, "pollIntervalMs": 50})
			}
		case "tasks/get":
			reply(map[string]any{"taskId": params["taskId"], "status": "completed",
				"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "done later"}}}})
		case "subscriptions/listen":
			ch := make(chan string, 4)
			f.mu.Lock()
			f.listeners = append(f.listeners, ch)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			sse(map[string]any{"jsonrpc": "2.0", "method": "notifications/subscriptions/acknowledged", "params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": id}, "notifications": params["notifications"]}})
			for {
				select {
				case m := <-ch:
					sse(map[string]any{"jsonrpc": "2.0", "method": m, "params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": id}}})
				case <-r.Context().Done():
					return
				}
			}
		default:
			fail(http.StatusNotFound, -32601, "method not found")
		}
	})
}

// A remote server on MCP 2026-07-28: probed with server/discover, sent the
// version, method and name headers and no session, its SSE progress and
// list changes passed on, and its tasks handed to a modern session that
// declared the tasks extension (an older session gets the plain result).
func TestModernRemoteServer(t *testing.T) {
	f := &fakeModernRemote{}
	srv := httptest.NewServer(f.handler())
	e := newEnv(t)
	// The hub holds a listen stream open: stop it before the server.
	defer func() { e.stopDaemon(); srv.CloseClientConnections(); srv.Close() }()
	e.writeConfig(map[string]any{"name": "web", "url": srv.URL})
	e.startDaemon()
	legacy, modern := e.shim(), e.shim()
	legacy.initialize()

	legacy.send(map[string]any{"jsonrpc": "2.0", "id": "p", "method": "tools/call", "params": map[string]any{"name": "web_echo", "arguments": map[string]any{"text": "hi"}, "_meta": map[string]any{"progressToken": "tok"}}})
	if got := text(t, legacy.response("p")); got != "hi" {
		t.Fatal(got)
	}
	if p := legacy.take(isMethod("notifications/progress"), time.Second); p == nil || dig(p, "params", "progressToken") != "tok" {
		t.Fatalf("progress: %v", p)
	}
	if got := text(t, legacy.call("web_slow", nil)); got != "done now" {
		t.Fatalf("older session: %s", got)
	}

	// A modern session that declared the tasks extension gets the task.
	withTasks := func(p map[string]any) map[string]any {
		m := modernMeta(p)
		m["_meta"].(map[string]any)["io.modelcontextprotocol/clientCapabilities"] = map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}}
		return m
	}
	d := modern.request("server/discover", withTasks(nil))
	if dig(d, "result", "capabilities", "extensions", "io.modelcontextprotocol/tasks") == nil {
		t.Fatalf("hub doesn't offer the tasks extension: %v", d)
	}
	r := modern.request("tools/call", withTasks(map[string]any{"name": "web_slow", "arguments": map[string]any{}}))
	if dig(r, "result", "resultType") != "task" || dig(r, "result", "taskId") != "task-a" {
		t.Fatalf("task: %v", r)
	}
	if r := legacy.request("tasks/get", map[string]any{"taskId": "task-a"}); r["error"] == nil {
		t.Fatalf("another session read the task: %v", r)
	}
	g := modern.request("tasks/get", withTasks(map[string]any{"taskId": "task-a"}))
	if dig(g, "result", "status") != "completed" || dig(g, "result", "result", "content", 0, "text") != "done later" {
		t.Fatalf("tasks/get: %v", g)
	}

	// List changes come over the server's listen stream.
	waitFor(t, "the hub to listen", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.listeners) > 0 })
	legacy.clearSeen()
	f.changed()
	if legacy.take(isMethod("notifications/tools/list_changed"), 3*time.Second) == nil {
		t.Fatal("no list_changed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.problems) > 0 {
		t.Fatalf("protocol problems: %s", strings.Join(f.problems, "; "))
	}
}
