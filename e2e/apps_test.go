//go:build !windows

package e2e

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func (s *shim) initializeWith(caps map[string]any) map[string]any {
	r := s.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": caps, "clientInfo": map[string]any{"name": "test", "version": "0"}})
	s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return r
}

var appsClient = map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []any{"text/html;profile=mcp-app"}}}}

// MCP Apps pass through: servers see the hub render apps, tools keep their
// _meta, the UI resource reads from its server, apps call tools by their
// own names, and clients without apps never see app-only tools.
func TestMCPAppsPassThrough(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo"}, "--apps"), e.fake("beta", []string{"echo"}, "--apps"))
	e.startDaemon()
	app, plain := e.shim(), e.shim()
	init := app.initializeWith(appsClient)
	plain.initialize()
	if dig(init, "result", "capabilities", "extensions", "io.modelcontextprotocol/ui") == nil {
		t.Fatalf("hub doesn't declare MCP Apps: %v", init)
	}

	tools := func(s *shim) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, x := range dig(s.request("tools/list", map[string]any{}), "result", "tools").([]any) {
			m := x.(map[string]any)
			out[m["name"].(string)] = m
		}
		return out
	}
	withApps, without := tools(app), tools(plain)
	if withApps["alpha_show_widget"] == nil || withApps["alpha_refresh_alpha"] == nil {
		t.Fatalf("app client's tools: %v", withApps)
	}
	if dig(withApps["alpha_show_widget"], "_meta", "ui", "resourceUri") != "ui://alpha/widget" {
		t.Fatalf("_meta lost: %v", withApps["alpha_show_widget"])
	}
	if without["alpha_show_widget"] == nil || without["alpha_refresh_alpha"] != nil {
		t.Fatalf("plain client's tools: %v", slices.Sorted(maps.Keys(without)))
	}

	r := app.request("resources/read", map[string]any{"uri": "ui://beta/widget"})
	if dig(r, "result", "contents", 0, "text") != "<html>widget of beta</html>" || dig(r, "result", "contents", 0, "mimeType") != "text/html;profile=mcp-app" {
		t.Fatalf("UI resource: %v", r)
	}

	// The app calls by the server's own name; a name two servers share
	// says so; a client without apps can't call app-only tools.
	if got := text(t, app.call("refresh_alpha", map[string]any{})); got != "called refresh_alpha" {
		t.Fatal(got)
	}
	if r := app.call("show_widget", map[string]any{}); !strings.Contains(dig(r, "error", "message").(string), "alpha, beta") {
		t.Fatalf("ambiguous name: %v", r)
	}
	if r := plain.call("alpha_refresh_alpha", map[string]any{}); r["error"] == nil {
		t.Fatalf("plain client called an app-only tool: %v", r)
	}
	if r := plain.call("refresh_alpha", map[string]any{}); !isError(r) {
		t.Fatalf("plain client called by the server's name: %v", r)
	}
	if got := text(t, plain.call("alpha_show_widget", map[string]any{})); got != "called show_widget" {
		t.Fatal(got)
	}
}
