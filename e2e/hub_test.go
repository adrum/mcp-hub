//go:build !windows

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Two sessions call one shared server at once with the same JSON-RPC ids;
// each gets its own answer, and the server runs once.
func TestConcurrentSessionsWithTheSameIDsGetTheirOwnAnswers(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"sleep", "echo", "progress"}))
	e.startDaemon()
	s1, s2 := e.shim(), e.shim()
	s1.initialize()
	s2.initialize()
	for _, p := range []struct {
		s   *shim
		tag string
	}{{s1, "one"}, {s2, "two"}} {
		for n := range 3 {
			p.s.send(map[string]any{"jsonrpc": "2.0", "id": n, "method": "tools/call",
				"params": map[string]any{"name": "alpha_sleep", "arguments": map[string]any{"ms": 300 - n*100, "tag": fmt.Sprintf("%s-%d", p.tag, n)}}})
		}
	}
	for _, p := range []struct {
		s   *shim
		tag string
	}{{s1, "one"}, {s2, "two"}} {
		for n := range 3 {
			if got, want := text(t, p.s.response(n)), fmt.Sprintf("slept %d %s-%d", 300-n*100, p.tag, n); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
	}
	if n := len(e.spawns("alpha")); n != 1 {
		t.Fatalf("alpha started %d times", n)
	}

	// Progress goes back to the session that asked, under its own token.
	for _, s := range []*shim{s1, s2} {
		s.send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call",
			"params": map[string]any{"name": "alpha_progress", "arguments": map[string]any{}, "_meta": map[string]any{"progressToken": "tok"}}})
	}
	for _, s := range []*shim{s1, s2} {
		if got := text(t, s.response(7)); got != "done" {
			t.Fatal(got)
		}
		var progress []map[string]any
		for {
			m := s.take(isMethod("notifications/progress"), 200*time.Millisecond)
			if m == nil {
				break
			}
			progress = append(progress, m)
		}
		if len(progress) != 3 {
			t.Fatalf("progress: %v", progress)
		}
		for _, p := range progress {
			if dig(p, "params", "progressToken") != "tok" {
				t.Fatalf("token rewritten: %v", p)
			}
		}
	}
	st := e.serverState("alpha")
	if st["state"] != "running" || num(st["sessions"]) != 2 {
		t.Fatalf("state: %v", st)
	}
}

// tools/list comes from the cache without starting the server; the first
// call starts it, once.
func TestCachedToolsListDoesNotSpawnAndFirstCallSpawnsOnce(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo", "sleep"}))
	e.startDaemon()
	{
		// No cache yet: listing primes the server once.
		s := e.shim()
		init := s.initialize()
		if !strings.Contains(dig(init, "result", "instructions").(string), "Instructions for alpha.") {
			t.Fatal(init)
		}
		if got := s.toolNames(); !slices.Equal(got, []string{"alpha_echo", "alpha_sleep"}) {
			t.Fatal(got)
		}
		s.close()
	}
	if n := len(e.spawns("alpha")); n != 1 {
		t.Fatalf("spawns %d", n)
	}
	if _, err := os.Stat(e.cacheFile("alpha")); err != nil {
		t.Fatal("no cache file")
	}
	e.stopDaemon()

	e.startDaemon()
	s := e.shim()
	init := s.initialize()
	if !strings.Contains(dig(init, "result", "instructions").(string), "Instructions for alpha.") {
		t.Fatal(init)
	}
	if got := s.toolNames(); !slices.Equal(got, []string{"alpha_echo", "alpha_sleep"}) {
		t.Fatal(got)
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(e.spawns("alpha")); n != 1 {
		t.Fatal("tools/list started the server")
	}
	if st := e.serverState("alpha"); st["state"] != "stopped" {
		t.Fatal(st)
	}

	s2 := e.shim()
	s2.initialize()
	s.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "alpha_echo", "arguments": map[string]any{"text": "hi"}}})
	s2.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "alpha_echo", "arguments": map[string]any{"text": "there"}}})
	if got := text(t, s.response(1)); got != "hi" {
		t.Fatal(got)
	}
	if got := text(t, s2.response(1)); got != "there" {
		t.Fatal(got)
	}
	if got := text(t, s.call("alpha_echo", map[string]any{"text": "again"})); got != "again" {
		t.Fatal(got)
	}
	if n := len(e.spawns("alpha")); n != 2 {
		t.Fatalf("the first calls should start it exactly once; spawns %d", n)
	}
}

// A crash fails the call in flight; the server restarts after a backoff and
// the next call works.
func TestCrashFailsInFlightCallsAndRestartsWithBackoff(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo", "sleep", "crash"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := text(t, s.call("alpha_echo", map[string]any{"text": "before"})); got != "before" {
		t.Fatal(got)
	}
	first := e.spawns("alpha")
	if len(first) != 1 {
		t.Fatal(first)
	}
	// A slow call in flight when another call crashes the server.
	s.send(map[string]any{"jsonrpc": "2.0", "id": "slow", "method": "tools/call", "params": map[string]any{"name": "alpha_sleep", "arguments": map[string]any{"ms": 5000}}})
	time.Sleep(200 * time.Millisecond)
	if r := s.call("alpha_crash", map[string]any{}); !isError(r) {
		t.Fatal(r)
	}
	slow := s.response("slow")
	if !isError(slow) || !strings.Contains(text(t, slow), "crashed") {
		t.Fatal(slow)
	}
	st := e.serverState("alpha")
	if !slices.Contains([]string{"backoff", "starting", "running"}, fmt.Sprint(st["state"])) {
		t.Fatal(st)
	}
	started := time.Now()
	if got := text(t, s.call("alpha_echo", map[string]any{"text": "after"})); got != "after" {
		t.Fatal(got)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatal("too slow to come back")
	}
	spawns := e.spawns("alpha")
	if len(spawns) != 2 || pidAlive(first[0]) {
		t.Fatal(spawns)
	}
	st = e.serverState("alpha")
	if num(st["restarts"]) != 1 || num(st["pid"]) != spawns[1] {
		t.Fatal(st)
	}
}

// A server stops after its idle timeout.
func TestIdleTimeoutStopsTheServer(t *testing.T) {
	e := newEnv(t)
	entry := e.fake("alpha", []string{"echo", "sleep", "whoami"})
	entry["idleTimeoutSecs"] = 1
	e.writeConfig(entry)
	e.startDaemon()
	s := e.shim()
	s.initialize()
	// A call longer than the timeout isn't cut off.
	if got := text(t, s.call("alpha_sleep", map[string]any{"ms": 1500, "tag": "x"})); got != "slept 1500 x" {
		t.Fatal(got)
	}
	pid, _ := strconv.Atoi(text(t, s.call("alpha_whoami", map[string]any{})))
	if !pidAlive(pid) {
		t.Fatal("not alive")
	}
	waitFor(t, "the idle stop", func() bool { return e.serverState("alpha")["state"] == "stopped" })
	waitFor(t, "the child to exit", func() bool { return !pidAlive(pid) })
	// And it comes back for the next call.
	before := len(e.spawns("alpha"))
	again, _ := strconv.Atoi(text(t, s.call("alpha_whoami", map[string]any{})))
	if again == pid || len(e.spawns("alpha")) != before+1 {
		t.Fatal("didn't restart")
	}
}

// Editing the config sends tools/list_changed and updates the list.
func TestConfigEditSendsListChanged(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := s.toolNames(); !slices.Equal(got, []string{"alpha_echo"}) {
		t.Fatal(got)
	}
	e.writeConfig(e.fake("alpha", []string{"echo"}), e.fake("beta", []string{"x", "y"}))
	if s.take(isMethod("notifications/tools/list_changed"), timeout) == nil {
		t.Fatal("no list_changed after adding a server")
	}
	waitFor(t, "beta's tools", func() bool { return e.serverState("beta")["cached"] == true })
	if got := s.toolNames(); !slices.Equal(got, []string{"alpha_echo", "beta_x", "beta_y"}) {
		t.Fatal(got)
	}

	// Disabling a server takes its tools away.
	beta := e.fake("beta", []string{"x", "y"})
	beta["enabled"] = false
	s.clearSeen()
	e.writeConfig(e.fake("alpha", []string{"echo"}), beta)
	if s.take(isMethod("notifications/tools/list_changed"), timeout) == nil {
		t.Fatal("no list_changed after disabling")
	}
	if got := s.toolNames(); !slices.Equal(got, []string{"alpha_echo"}) {
		t.Fatal(got)
	}
	if st := e.serverState("beta"); st["state"] != "disabled" {
		t.Fatal(st)
	}

	// A server announcing new tools refreshes the list too.
	s.clearSeen()
	if got := text(t, s.call("alpha_echo", map[string]any{"text": "warm"})); got != "warm" {
		t.Fatal(got)
	}
	e.writeConfig(e.fake("alpha", []string{"echo", "set_tools"}))
	waitFor(t, "alpha's new tool list", func() bool { return num(e.serverState("alpha")["tools"]) == 2 })
	s.clearSeen()
	if got := text(t, s.call("alpha_set_tools", map[string]any{"tools": []string{"echo", "set_tools", "fresh"}})); got != "ok" {
		t.Fatal(got)
	}
	if s.take(isMethod("notifications/tools/list_changed"), timeout) == nil {
		t.Fatal("no list_changed after set_tools")
	}
	waitFor(t, "the refreshed tools", func() bool { return num(e.serverState("alpha")["tools"]) == 3 })
	if !slices.Contains(s.toolNames(), "alpha_fresh") {
		t.Fatal("no alpha_fresh")
	}
	b, _ := os.ReadFile(e.cacheFile("alpha"))
	if !strings.Contains(string(b), `"fresh"`) {
		t.Fatal("cache not refreshed")
	}
}

// Prefixed names stay valid and unique, and collisions route to the right
// server.
func TestToolNamesArePrefixedAndCollisionsRouteCorrectly(t *testing.T) {
	e := newEnv(t)
	long := strings.Repeat("x", 70) + "_tool"
	e.writeConfig(e.fake("a", []string{"b_c", long}), e.fake("a_b", []string{"c"}), e.fake("my.server", []string{"do"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	names := s.toolNames()
	if len(names) != 4 {
		t.Fatal(names)
	}
	var collided, longName string
	for _, n := range names {
		if len(n) > 64 || strings.Trim(n, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			t.Fatalf("invalid name %q", n)
		}
		if strings.HasPrefix(n, "a_b_c_") {
			collided = n
		}
		if len(n) == 64 {
			longName = n
		}
	}
	if !slices.Contains(names, "a_b_c") || !slices.Contains(names, "my_server_do") || collided == "" || longName == "" {
		t.Fatal(names)
	}
	for tool, want := range map[string]string{"a_b_c": "called b_c", collided: "called c", longName: "called " + long, "my_server_do": "called do"} {
		if got := text(t, s.call(tool, map[string]any{})); got != want {
			t.Fatalf("%s: %q, want %q", tool, got, want)
		}
	}
	if r := s.call("nope_nothing", map[string]any{}); r["error"] == nil {
		t.Fatal(r)
	}
}

// Requests from a server reach the session whose call is running there.
func TestServerRequestsGoToTheCallingSession(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"ask_roots", "echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	s.send(map[string]any{"jsonrpc": "2.0", "id": "q", "method": "tools/call", "params": map[string]any{"name": "alpha_ask_roots", "arguments": map[string]any{}}})
	ask := s.take(isMethod("roots/list"), timeout)
	if ask == nil {
		t.Fatal("no roots/list from the server")
	}
	s.send(map[string]any{"jsonrpc": "2.0", "id": ask["id"], "result": map[string]any{"roots": []any{map[string]any{"uri": "file:///project"}}}})
	if r := s.response("q"); !strings.Contains(text(t, r), "file:///project") {
		t.Fatal(r)
	}
	// The shim reported where it runs.
	sessions := e.cli("sessions")
	cwd, _ := dig(sessions, "sessions", 0, "cwd").(string)
	a, _ := filepath.EvalSymlinks(cwd)
	b, _ := filepath.EvalSymlinks(e.root)
	if a != b {
		t.Fatalf("cwd %q, want %q", a, b)
	}
}

// Shutting the daemon down stops its servers.
func TestDaemonExitStopsServers(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := text(t, s.call("alpha_echo", map[string]any{"text": "x"})); got != "x" {
		t.Fatal(got)
	}
	pid := e.spawns("alpha")[0]
	// Close the session first: a connected shim would start a new hub.
	s.close()
	e.stopDaemon()
	waitFor(t, "the server to exit with the daemon", func() bool { return !pidAlive(pid) })
	if _, err := os.Stat(e.socket()); err == nil {
		t.Fatal("socket left behind")
	}
}

// import reads an agent config and writes the hub's config, never the
// agent's; a server that can't serve every session comes in per session.
func TestImportWritesTheConfigAndLeavesTheAgentAlone(t *testing.T) {
	e := newEnv(t)
	claude := filepath.Join(e.root, "claude.json")
	original, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{
		"blender":  map[string]any{"command": "uv", "args": []any{"run", "--directory", "/x", "blender-mcp"}},
		"porthole": map[string]any{"command": "/Applications/Porthole.app/Contents/MacOS/porthole-mcp"},
		"remote":   map[string]any{"type": "http", "url": "https://example.com/mcp"},
	}}, "", "  ")
	os.WriteFile(claude, original, 0o644)
	run := func(extra ...string) string {
		out, err := e.cliRaw(append([]string{"import", "--from", claude}, extra...)...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	dry := run("--dry-run")
	for _, want := range []string{"Would import", "+ blender", "+ porthole", "- remote (http)", "claude mcp remove --scope user blender"} {
		if !strings.Contains(dry, want) {
			t.Fatalf("%q not in\n%s", want, dry)
		}
	}
	if _, err := os.Stat(e.configFile()); err == nil {
		t.Fatal("dry run wrote the config")
	}
	if real := run(); !strings.Contains(real, "Imported into") {
		t.Fatal(real)
	}
	rep := e.cli("servers")
	servers := rep["servers"].([]any)
	if len(servers) != 2 || dig(servers[0], "command") != "uv run --directory /x blender-mcp" || e.serverState("porthole")["mode"] != "per-session" {
		t.Fatal(rep)
	}
	if b, _ := os.ReadFile(claude); string(b) != string(original) {
		t.Fatal("the agent's config changed")
	}
	if fi, _ := os.Stat(e.configFile()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	if again := run(); !strings.Contains(again, "= blender") || !strings.Contains(again, "= porthole") {
		t.Fatal(again)
	}
}

// A config from before the layout change moves into Config/.
func TestLegacyConfigMovesIntoPlace(t *testing.T) {
	e := newEnv(t)
	legacy := filepath.Join(e.home(), "servers.json")
	b, _ := json.Marshal(map[string]any{"servers": []any{e.fake("alpha", []string{"echo"})}})
	os.WriteFile(legacy, b, 0o600)
	rep := e.cli("servers")
	if len(rep["servers"].([]any)) != 1 {
		t.Fatal(rep)
	}
	if _, err := os.Stat(e.configFile()); err != nil {
		t.Fatal("not moved")
	}
	if _, err := os.Stat(legacy); err == nil {
		t.Fatal("legacy file left behind")
	}
}

// A hub started with --take-over (the LaunchAgent's) replaces one already
// running; that one stops, and a connected shim carries on with the new hub.
func TestTakeOverReplacesARunningHub(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := text(t, s.call("alpha_echo", map[string]any{"text": "one"})); got != "one" {
		t.Fatal(got)
	}
	plain := exec.Command(hubBin, "daemon")
	plain.Env = e.environ()
	if out, err := plain.CombinedOutput(); err == nil || !strings.Contains(string(out), "already running") {
		t.Fatalf("a second hub without --take-over: %v %s", err, out)
	}
	second := exec.Command(hubBin, "daemon", "--take-over")
	second.Env = e.environ()
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { second.Process.Signal(syscall.SIGTERM); second.Wait() }()
	select {
	case <-e.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the first hub didn't stop")
	}
	e.daemon = nil
	waitFor(t, "the shim to carry on", func() bool {
		r := s.call("alpha_echo", map[string]any{"text": "two"})
		return !isError(r) && text(t, r) == "two"
	})
}

// An embedding app's built-in servers can change while the hub runs: a
// reload adds and drops them, connected sessions see the tools change, and
// each carries its bundle.
func TestDynamicBuiltinServers(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(e.root, "builtins.json")
	write := func(names ...string) {
		var list []map[string]any
		for _, n := range names {
			f := e.fake(n, []string{"echo"})
			f["enabled"], f["mode"], f["bundle"] = true, "shared", "Butler"
			list = append(list, f)
		}
		b, _ := json.Marshal(list)
		os.WriteFile(file, b, 0o644)
	}
	write("spot")
	e.bin = embedBin
	e.extra = []string{"EMBED_BUILTINS_FILE=" + file}
	e.writeConfig(e.fake("plain", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if names := s.toolNames(); !slices.Contains(names, "spot_echo") || !slices.Contains(names, "plain_echo") {
		t.Fatalf("tools: %v", names)
	}
	if st := e.serverState("spot"); st["builtin"] != true || st["bundle"] != "Butler" {
		t.Fatalf("spot: %v", st)
	}
	if st := e.serverState("plain"); st["bundle"] != nil {
		t.Fatalf("plain: %v", st)
	}

	// A component installed and another removed.
	write("rev")
	s.clearSeen()
	if r := e.cli("servers", "reload"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if s.take(isMethod("notifications/tools/list_changed"), 5*time.Second) == nil {
		t.Fatal("no list_changed")
	}
	names := s.toolNames()
	if !slices.Contains(names, "rev_echo") || slices.Contains(names, "spot_echo") {
		t.Fatalf("after reload: %v", names)
	}
	if got := text(t, s.call("rev_echo", map[string]any{"text": "hi"})); got != "hi" {
		t.Fatal(got)
	}
	// With no idle timeout of its own it gets the default, and stays up.
	if st := e.serverState("rev"); num(st["idleTimeoutSecs"]) != 600 {
		t.Fatalf("rev: %v", st)
	}
	time.Sleep(2500 * time.Millisecond)
	if st := e.serverState("rev"); st["state"] != "running" {
		t.Fatalf("rev stopped right after a call: %v\n%s", st, e.log())
	}
	if r := e.cli("servers", "remove", "rev"); r["error"] == nil {
		t.Fatalf("removed a built-in: %v", r)
	}
}

// servers tools lists a server's tools as agents see them; --refresh and
// servers refresh ask the server again; with the hub stopped the list
// comes from the cache.
func TestServerToolsAndRefresh(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo", "sleep"}), e.fake("beta", []string{"echo"}))
	e.startDaemon()
	if r := e.cli("servers", "tools", "alpha"); r["error"] == nil {
		t.Fatalf("listed tools nobody has learned: %v", r)
	}
	r := e.cli("servers", "tools", "alpha", "--refresh")
	tools, _ := r["tools"].([]any)
	if len(tools) != 2 || dig(tools, 0, "name") != "alpha_echo" || dig(tools, 0, "tool") != "echo" || dig(tools, 0, "description") != "fake tool echo" {
		t.Fatalf("tools: %v", r)
	}
	rr := e.cli("servers", "refresh", "--all")
	if res, _ := rr["results"].([]any); len(res) != 2 || dig(res, 1, "name") != "beta" || num(dig(res, 1, "tools")) != 1 || dig(res, 1, "status") != "refreshed" {
		t.Fatalf("refresh: %v", rr)
	}
	if r := e.cli("servers", "refresh", "nope"); r["error"] == nil {
		t.Fatal(r)
	}
	e.stopDaemon()
	off := e.cli("servers", "tools", "beta")
	if dig(off, "tools", 0, "name") != "beta_echo" || off["cached"] != true {
		t.Fatalf("offline: %v", off)
	}
}
