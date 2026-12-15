//go:build !windows

package e2e

import (
	"strings"
	"testing"
	"time"
)

// modernMeta is what a 2026-07-28 client puts on every request.
func modernMeta(params map[string]any) map[string]any {
	p := map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "modern-test", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"elicitation": map[string]any{}},
	}}
	for k, v := range params {
		p[k] = v
	}
	return p
}

func (s *shim) modern(method string, params map[string]any) map[string]any {
	s.t.Helper()
	return s.request(method, modernMeta(params))
}

// The hub bridges MCP 2026-07-28 both ways: a modern server works for an
// older session (stamped requests, its input_required answered by asking
// the session), and a modern session works with both eras of server (no
// initialize, resultType, listen streams, an older server's question as
// input_required). An older server that dies when probed starts the old
// way.
func TestMCP20260728IsBridged(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(
		e.fake("neo", []string{"echo", "set_tools", "ask_mrtr", "touch"}, "--modern", "--resources"),
		e.fake("old", []string{"echo", "ask_elicit"}),
		e.fake("fragile", []string{"echo"}, "--exit-on-discover"),
	)
	e.startDaemon()
	legacy, modern := e.shim(), e.shim()
	legacy.initialize()

	// An older session uses the modern server.
	if got := text(t, legacy.call("neo_echo", map[string]any{"text": "hi"})); got != "hi" {
		t.Fatal(got)
	}
	legacy.send(map[string]any{"jsonrpc": "2.0", "id": "mrtr", "method": "tools/call", "params": map[string]any{"name": "neo_ask_mrtr", "arguments": map[string]any{}}})
	q := legacy.take(isMethod("elicitation/create"), 5*time.Second)
	if q == nil {
		t.Fatal("the older session wasn't asked")
	}
	legacy.send(map[string]any{"jsonrpc": "2.0", "id": q["id"], "result": map[string]any{"action": "accept", "content": map[string]any{"name": "Ann"}}})
	if got := text(t, legacy.response("mrtr")); got != "hello Ann" {
		t.Fatal(got)
	}

	// A modern session: discover, lists with resultType, no initialize.
	d := modern.modern("server/discover", nil)
	if !strings.Contains(strings.Join(anyStrings(dig(d, "result", "supportedVersions")), ","), "2026-07-28") || dig(d, "result", "resultType") != "complete" {
		t.Fatalf("discover: %v", d)
	}
	tl := modern.modern("tools/list", nil)
	if dig(tl, "result", "resultType") != "complete" || len(dig(tl, "result", "tools").([]any)) == 0 {
		t.Fatalf("tools/list: %v", tl)
	}
	// 2026 list results say how long they may be cached (OpenCode refuses
	// a tools/list without ttlMs).
	for _, m := range []string{"tools/list", "prompts/list", "resources/list", "resources/templates/list"} {
		r := modern.modern(m, nil)
		if ttl := dig(r, "result", "ttlMs"); ttl == nil || num(ttl) != 0 || dig(r, "result", "cacheScope") != "private" {
			t.Errorf("%s: %v", m, r)
		}
	}
	// input_required from the modern server passes through untouched.
	r := modern.modern("tools/call", map[string]any{"name": "neo_ask_mrtr", "arguments": map[string]any{}})
	if dig(r, "result", "resultType") != "input_required" || dig(r, "result", "requestState") != "st1" {
		t.Fatalf("input_required: %v", r)
	}
	r = modern.modern("tools/call", map[string]any{"name": "neo_ask_mrtr", "arguments": map[string]any{}, "requestState": "st1",
		"inputResponses": map[string]any{"q": map[string]any{"action": "accept", "content": map[string]any{"name": "Bob"}}}})
	if got := text(t, r); got != "hello Bob" {
		t.Fatal(got)
	}

	// An older server's question becomes input_required; the retry resumes
	// the call.
	r = modern.modern("tools/call", map[string]any{"name": "old_ask_elicit", "arguments": map[string]any{}})
	state, _ := dig(r, "result", "requestState").(string)
	if dig(r, "result", "resultType") != "input_required" || dig(r, "result", "inputRequests", "input", "method") != "elicitation/create" || state == "" {
		t.Fatalf("parked: %v", r)
	}
	r = modern.modern("tools/call", map[string]any{"name": "old_ask_elicit", "arguments": map[string]any{}, "requestState": state,
		"inputResponses": map[string]any{"input": map[string]any{"action": "accept", "content": map[string]any{"name": "Cy"}}}})
	if got := text(t, r); !strings.Contains(got, "Cy") {
		t.Fatalf("resumed: %v", r)
	}
	if r := modern.modern("tools/call", map[string]any{"name": "old_ask_elicit", "arguments": map[string]any{}, "requestState": state}); r["error"] == nil {
		t.Fatalf("a used requestState was accepted again: %v", r)
	}

	// Notifications reach a modern session only on its listen stream.
	modern.send(map[string]any{"jsonrpc": "2.0", "id": "sub", "method": "subscriptions/listen", "params": modernMeta(map[string]any{"notifications": map[string]any{"toolsListChanged": true}})})
	ack := modern.take(isMethod("notifications/subscriptions/acknowledged"), 3*time.Second)
	if ack == nil || dig(ack, "params", "_meta", "io.modelcontextprotocol/subscriptionId") != "sub" || dig(ack, "params", "notifications", "toolsListChanged") != true {
		t.Fatalf("ack: %v", ack)
	}
	legacy.clearSeen()
	legacy.call("neo_set_tools", map[string]any{"tools": []any{"echo", "set_tools", "ask_mrtr", "touch", "extra"}})
	n := modern.take(isMethod("notifications/tools/list_changed"), 5*time.Second)
	if n == nil || dig(n, "params", "_meta", "io.modelcontextprotocol/subscriptionId") != "sub" {
		t.Fatalf("tagged list_changed: %v", n)
	}
	if legacy.take(isMethod("notifications/tools/list_changed"), 3*time.Second) == nil {
		t.Fatal("the older session missed list_changed")
	}
	if names := legacy.toolNames(); !strings.Contains(strings.Join(names, ","), "neo_extra") {
		t.Fatalf("after the modern server's list_changed: %v", names)
	}

	// Resource subscriptions: an older session's subscribe reopens the
	// modern server's listen stream with the URI; a modern session's listen
	// stream gets the update tagged with its own id.
	const readme = "fake://neo/readme"
	if r := legacy.request("resources/subscribe", map[string]any{"uri": readme}); r["error"] != nil {
		t.Fatal(r)
	}
	waitFor(t, "neo to listen for the resource", func() bool { return strings.Contains(e.log(), "listen [fake://neo/readme]") })
	modern.send(map[string]any{"jsonrpc": "2.0", "id": "res", "method": "subscriptions/listen", "params": modernMeta(map[string]any{"notifications": map[string]any{"resourceSubscriptions": []any{readme}}})})
	if ack := modern.take(func(m map[string]any) bool {
		return m["method"] == "notifications/subscriptions/acknowledged" && dig(m, "params", "_meta", "io.modelcontextprotocol/subscriptionId") == "res"
	}, 3*time.Second); ack == nil {
		t.Fatal("no ack for the resource stream")
	}
	legacy.clearSeen()
	modern.clearSeen()
	legacy.call("neo_touch", map[string]any{"uri": readme})
	if legacy.take(isMethod("notifications/resources/updated"), 3*time.Second) == nil {
		t.Fatal("the older session missed the update")
	}
	if u := modern.take(isMethod("notifications/resources/updated"), 3*time.Second); u == nil || dig(u, "params", "_meta", "io.modelcontextprotocol/subscriptionId") != "res" {
		t.Fatalf("modern update: %v", u)
	}

	// An older server that dies when probed comes up the old way.
	if got := text(t, modern.modern("tools/call", map[string]any{"name": "fragile_echo", "arguments": map[string]any{"text": "ok"}})); got != "ok" {
		t.Fatal(got)
	}
	if !strings.Contains(e.log(), "initialize from now on") {
		t.Fatalf("log: %s", e.log())
	}
}

func anyStrings(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// A modern server slow to answer server/discover (one relaying to a
// remote service, say) answers it late and then refuses the initialize
// the hub fell back to: the hub takes the late answer and carries on.
func TestSlowDiscoverIsStillModern(t *testing.T) {
	e := newEnv(t)
	e.extra = []string{"MCP_HUB_PROBE_TIMEOUT_MS=300"}
	e.writeConfig(e.fake("slow", []string{"echo"}, "--modern", "--discover-delay", "800"))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := text(t, s.call("slow_echo", map[string]any{"text": "late"})); got != "late" {
		t.Fatal(got)
	}
	if !strings.Contains(e.log(), "answered server/discover late") {
		t.Fatalf("log: %s", e.log())
	}
}
