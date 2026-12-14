//go:build !windows

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// httpMCP is a Streamable HTTP client of the hub.
type httpMCP struct {
	t       *testing.T
	c       *http.Client
	url     string
	token   string
	session string
	dir     string
}

// post sends one message and returns the JSON-RPC messages that came back
// (SSE or JSON) and the response.
func (h *httpMCP) post(msg map[string]any) ([]map[string]any, *http.Response) {
	h.t.Helper()
	b, _ := json.Marshal(msg)
	req, _ := http.NewRequest(http.MethodPost, h.url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	if h.session != "" {
		req.Header.Set("Mcp-Session-Id", h.session)
	}
	if h.dir != "" {
		req.Header.Set("Mcp-Project-Dir", h.dir)
	}
	res, err := h.c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	var out []map[string]any
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string]any
				json.Unmarshal([]byte(d), &m)
				out = append(out, m)
			}
		}
	} else {
		var m map[string]any
		if json.NewDecoder(res.Body).Decode(&m) == nil {
			out = append(out, m)
		}
	}
	return out, res
}

func (h *httpMCP) call(id int, method string, params map[string]any) map[string]any {
	h.t.Helper()
	msgs, res := h.post(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	for _, m := range msgs {
		if fmt.Sprint(m["id"]) == fmt.Sprint(id) {
			return m
		}
	}
	h.t.Fatalf("%s: no reply (HTTP %d) in %v", method, res.StatusCode, msgs)
	return nil
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// The hub over Streamable HTTP: off by default, loopback unless public,
// bearer tokens (named, rotated, removed), sessions with their folder, a
// GET stream for list changes, DELETE, the unix socket, and stateless
// 2026-07-28 clients.
func TestHTTPServing(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo", "meta", "set_tools"}))
	e.startDaemon()
	if r := e.cli("http"); r["enabled"] != false || r["serving"] != false {
		t.Fatalf("on by default: %v", r)
	}
	if r := e.cli("http", "enable", "--addr", "0.0.0.0:7777"); r["error"] == nil {
		t.Fatalf("listened publicly without --public: %v", r)
	}
	addr := freePort(t)
	r := e.cli("http", "enable", "--addr", addr)
	token, _ := r["token"].(string)
	if r["exitError"] != nil || !strings.HasPrefix(token, "mcph_") {
		t.Fatal(r)
	}
	waitFor(t, "HTTP to be served", func() bool { return e.cli("http")["serving"] == true })

	h := &httpMCP{t: t, c: &http.Client{Timeout: 10 * time.Second}, url: "http://" + addr + "/mcp"}
	if _, res := h.post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: HTTP %d", res.StatusCode)
	}
	h.token = token
	h.dir = filepath.Join(e.root, "proj")
	os.MkdirAll(h.dir, 0o755)
	msgs, res := h.post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "http-test", "version": "1"}}})
	h.session = res.Header.Get("Mcp-Session-Id")
	if h.session == "" || len(msgs) == 0 || dig(msgs[0], "result", "serverInfo", "name") != "mcp-hub" {
		t.Fatalf("initialize: %v %v", res.Header, msgs)
	}
	h.post(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	// A folder that isn't absolute is refused.
	rel := &httpMCP{t: t, c: h.c, url: h.url, token: token, dir: "relative/path"}
	if msgs, res := rel.post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}); res.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(msgs), "absolute") {
		t.Fatalf("relative folder: HTTP %d %v", res.StatusCode, msgs)
	}
	if got := dig(h.call(2, "tools/call", map[string]any{"name": "alpha_echo", "arguments": map[string]any{"text": "over http"}}), "result", "content", 0, "text"); got != "over http" {
		t.Fatal(got)
	}
	var meta map[string]any
	json.Unmarshal([]byte(fmt.Sprint(dig(h.call(3, "tools/call", map[string]any{"name": "alpha_meta", "arguments": map[string]any{}}), "result", "content", 0, "text"))), &meta)
	if dig(meta, "io.mcp-hub/session", "cwd") != h.dir {
		t.Fatalf("the session's folder: %v", meta)
	}

	// A GET stream gets the hub's list changes.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	greq, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.url, nil)
	greq.Header.Set("Authorization", "Bearer "+token)
	greq.Header.Set("Mcp-Session-Id", h.session)
	gres, err := (&http.Client{}).Do(greq)
	if err != nil || gres.StatusCode != http.StatusOK {
		t.Fatalf("GET: %v %v", err, gres)
	}
	got := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(gres.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") {
				got <- sc.Text()
			}
		}
	}()
	h.call(4, "tools/call", map[string]any{"name": "alpha_set_tools", "arguments": map[string]any{"tools": []any{"echo", "meta", "set_tools", "more"}}})
	select {
	case line := <-got:
		if !strings.Contains(line, "notifications/tools/list_changed") {
			t.Fatalf("GET stream: %s", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no list_changed on the GET stream")
	}
	cancel()

	// The unix socket, with a named token; the log says which token.
	vm := e.cli("http", "token", "add", "vm")["token"].(string)
	sock := filepath.Join(e.socketDir(), "http.sock")
	u := &httpMCP{t: t, token: vm, url: "http://hub/mcp", c: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}}
	_, ures := u.post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "vm", "version": "1"}}})
	if ures.Header.Get("Mcp-Session-Id") == "" || !strings.Contains(e.log(), `with token "vm"`) {
		t.Fatalf("unix socket: %v\n%s", ures.Header, e.log())
	}
	e.cli("http", "token", "remove", "vm")
	if _, res := u.post(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a removed token still works: HTTP %d", res.StatusCode)
	}

	// A stateless 2026-07-28 client needs no initialize.
	s := &httpMCP{t: t, c: h.c, url: h.url, token: token}
	if m := s.call(1, "tools/list", modernMeta(nil)); dig(m, "result", "resultType") != "complete" {
		t.Fatalf("stateless: %v", m)
	}

	// DELETE ends the session; rotating shuts the old token out.
	dreq, _ := http.NewRequest(http.MethodDelete, h.url, nil)
	dreq.Header.Set("Authorization", "Bearer "+token)
	dreq.Header.Set("Mcp-Session-Id", h.session)
	if dres, err := h.c.Do(dreq); err != nil || dres.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE: %v %v", err, dres)
	}
	if _, res := h.post(map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/list"}); res.StatusCode != http.StatusNotFound {
		t.Fatalf("after DELETE: HTTP %d", res.StatusCode)
	}
	e.cli("http", "token", "--rotate")
	h.session = ""
	if _, res := h.post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the rotated token still works: HTTP %d", res.StatusCode)
	}

	// TCP only: a port, and the socket turned off.
	if r := e.cli("http", "enable", "--port", "0", "--socket=false"); r["error"] == nil {
		t.Fatalf("enabled with nothing to listen on: %v", r)
	}
	port := addr[strings.LastIndex(addr, ":")+1:]
	r = e.cli("http", "enable", "--port", port, "--socket=false")
	if r["exitError"] != nil || r["socket"] != nil || r["addr"] != "127.0.0.1:"+port {
		t.Fatal(r)
	}
	waitFor(t, "the socket to go", func() bool { _, err := os.Stat(sock); return err != nil })
	tcp := &httpMCP{t: t, c: h.c, url: h.url, token: e.cli("http", "token")["token"].(string)}
	waitFor(t, "TCP to answer", func() bool {
		_, res := tcp.post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": modernMeta(nil)})
		return res.StatusCode == http.StatusOK
	})

	if r := e.cli("http", "disable"); r["exitError"] != nil {
		t.Fatal(r)
	}
	waitFor(t, "HTTP to stop", func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}
