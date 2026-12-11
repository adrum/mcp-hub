//go:build !windows

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func listed(r map[string]any, key, field string) []string {
	var out []string
	l, _ := dig(r, "result", key).([]any)
	for _, x := range l {
		if m, ok := x.(map[string]any); ok {
			s, _ := m[field].(string)
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// Resources, resource templates, prompts and completions pass through the
// hub: prompts renamed like tools, resource URIs as the servers gave them.
func TestResourcesAndPromptsPassThrough(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"add_resource", "touch"}, "--resources"), e.fake("beta", []string{"echo"}, "--resources"))
	e.startDaemon()
	s1, s2 := e.shim(), e.shim()
	init := s1.initialize()
	s2.initialize()
	for _, c := range []string{"resources", "prompts", "completions"} {
		if dig(init, "result", "capabilities", c) == nil {
			t.Fatalf("hub doesn't declare %s: %v", c, init)
		}
	}

	if got := listed(s1.request("resources/list", map[string]any{}), "resources", "uri"); !slices.Equal(got, []string{"fake://alpha/readme", "fake://beta/readme"}) {
		t.Fatalf("resources: %v", got)
	}
	if got := listed(s1.request("resources/templates/list", map[string]any{}), "resourceTemplates", "uriTemplate"); !slices.Equal(got, []string{"fake://alpha/items/{id}", "fake://beta/items/{id}"}) {
		t.Fatalf("templates: %v", got)
	}
	read := func(uri string) map[string]any { return s1.request("resources/read", map[string]any{"uri": uri}) }
	if got := dig(read("fake://beta/readme"), "result", "contents", 0, "text"); got != "contents of fake://beta/readme from beta" {
		t.Fatalf("read listed: %v", got)
	}
	if got := dig(read("fake://alpha/items/42"), "result", "contents", 0, "text"); got != "contents of fake://alpha/items/42 from alpha" {
		t.Fatalf("read through a template: %v", got)
	}
	if r := read("nowhere://x"); num(dig(r, "error", "code")) != -32002 {
		t.Fatalf("unknown resource: %v", r)
	}

	if got := listed(s1.request("prompts/list", map[string]any{}), "prompts", "name"); !slices.Equal(got, []string{"alpha_greet", "beta_greet"}) {
		t.Fatalf("prompts: %v", got)
	}
	p := s1.request("prompts/get", map[string]any{"name": "beta_greet", "arguments": map[string]any{"who": "Ann"}})
	if got := dig(p, "result", "messages", 0, "content", "text"); got != "Hello Ann from beta" {
		t.Fatalf("prompts/get: %v", p)
	}
	if r := s1.request("prompts/get", map[string]any{"name": "greet"}); r["error"] == nil {
		t.Fatalf("unprefixed prompt: %v", r)
	}
	c := s1.request("completion/complete", map[string]any{"ref": map[string]any{"type": "ref/prompt", "name": "alpha_greet"}, "argument": map[string]any{"name": "who", "value": "b"}})
	if got := dig(c, "result", "completion", "values"); len(got.([]any)) != 2 || got.([]any)[0] != "greet:beta" {
		t.Fatalf("completion for a prompt: %v", c)
	}
	c = s1.request("completion/complete", map[string]any{"ref": map[string]any{"type": "ref/resource", "uri": "fake://beta/items/{id}"}, "argument": map[string]any{"name": "id", "value": "zz"}})
	if got := dig(c, "result", "completion", "values", 0); got != "fake://beta/items/{id}" {
		t.Fatalf("completion for a template: %v", c)
	}

	// Both sessions subscribe; the server hears it once, and updates reach
	// whoever is still subscribed.
	const readme = "fake://alpha/readme"
	for _, s := range []*shim{s1, s2} {
		if r := s.request("resources/subscribe", map[string]any{"uri": readme}); r["error"] != nil {
			t.Fatal(r)
		}
	}
	if n := strings.Count(e.log(), "resources/subscribe "+readme); n != 1 {
		t.Fatalf("server subscribed %d times:\n%s", n, e.log())
	}
	updated := func(s *shim) map[string]any {
		return s.take(func(m map[string]any) bool { return m["method"] == "notifications/resources/updated" }, 2*time.Second)
	}
	s1.call("alpha_touch", map[string]any{"uri": readme})
	if updated(s1) == nil || updated(s2) == nil {
		t.Fatal("an update didn't reach a subscriber")
	}
	s1.request("resources/unsubscribe", map[string]any{"uri": readme})
	s1.clearSeen()
	s2.clearSeen()
	s2.call("alpha_touch", map[string]any{"uri": readme})
	if updated(s2) == nil {
		t.Fatal("the remaining subscriber missed an update")
	}
	if m := s1.take(isMethod("notifications/resources/updated"), 300*time.Millisecond); m != nil {
		t.Fatalf("an unsubscribed session got %v", m)
	}
	s2.close()
	waitFor(t, "the server to be unsubscribed", func() bool { return strings.Contains(e.log(), "resources/unsubscribe "+readme) })

	// A server's list_changed reaches sessions, and the list is fresh.
	s1.call("alpha_add_resource", map[string]any{"uri": "fake://alpha/new"})
	if s1.take(isMethod("notifications/resources/list_changed"), 3*time.Second) == nil {
		t.Fatal("no resources/list_changed")
	}
	if got := listed(s1.request("resources/list", map[string]any{}), "resources", "uri"); !slices.Contains(got, "fake://alpha/new") {
		t.Fatalf("after list_changed: %v", got)
	}

	// The lists come from the cache after a restart, without starting the
	// servers.
	s1.close()
	before := len(e.spawns("beta"))
	e.stopDaemon()
	e.startDaemon()
	s3 := e.shim()
	s3.initialize()
	if got := listed(s3.request("prompts/list", map[string]any{}), "prompts", "name"); len(got) != 2 {
		t.Fatalf("prompts from the cache: %v", got)
	}
	if got := listed(s3.request("resources/list", map[string]any{}), "resources", "uri"); len(got) != 3 {
		t.Fatalf("resources from the cache: %v", got)
	}
	if n := len(e.spawns("beta")); n != before {
		t.Fatalf("beta started to list: %d -> %d", before, n)
	}
}
