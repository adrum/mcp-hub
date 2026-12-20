//go:build !windows

// End-to-end tests: a real `mcp-hub daemon` on a private socket and home,
// real shims (`mcp-hub` over stdio) as sessions, the fake MCP server as the
// configured servers, and the CLI as UIs run it. Nothing here touches the
// user's config, cache or hub.
package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	hubBin   string
	embedBin string
	fakeBin  string
	agentBin string
)

const timeout = 20 * time.Second

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mcphub-bin")
	if err != nil {
		panic(err)
	}
	hubBin = filepath.Join(dir, "mcp-hub")
	fakeBin = filepath.Join(dir, "mcp-hub-fake-server")
	agentBin = filepath.Join(dir, "fake-agent")
	embedBin = filepath.Join(dir, "embedded-hub")
	for _, b := range [][2]string{{hubBin, "../cmd/mcp-hub"}, {fakeBin, "./fakeserver"}, {agentBin, "./fakeagent"}, {embedBin, "./embedded"}} {
		args := []string{"build", "-o", b[0]}
		if os.Getenv("MCP_HUB_TEST_RACE") != "" {
			args = append(args, "-race")
		}
		out, err := exec.Command("go", append(args, b[1])...).CombinedOutput()
		if err != nil {
			panic(fmt.Sprintf("build %s: %v\n%s", b[1], err, out))
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t      *testing.T
	root   string
	daemon *exec.Cmd
	done   chan struct{}
	// extra environment for the CLI and daemon.
	extra []string
	// bin runs instead of mcp-hub (an embedding app's build).
	bin string
}

func (e *env) hub() string {
	if e.bin != "" {
		return e.bin
	}
	return hubBin
}

func newEnv(t *testing.T) *env {
	t.Helper()
	// Short and under /tmp: socket paths are limited to 103 bytes.
	root, err := os.MkdirTemp("/tmp", "mcphub-t")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: root}
	os.MkdirAll(e.home(), 0o700)
	os.MkdirAll(e.userHome(), 0o700)
	t.Cleanup(func() {
		e.stopDaemon()
		if t.Failed() {
			t.Logf("--- daemon log (%s) ---\n%s", root, e.log())
		} else {
			os.RemoveAll(root)
		}
	})
	return e
}

func (e *env) home() string { return filepath.Join(e.root, "home") }

// fakeAgents puts stand-in claude and codex CLIs where the hub looks.
func (e *env) fakeAgents() {
	bin := filepath.Join(e.userHome(), ".local", "bin")
	os.MkdirAll(bin, 0o755)
	for _, n := range []string{"claude", "codex", "grok"} {
		b, _ := os.ReadFile(agentBin)
		os.WriteFile(filepath.Join(bin, n), b, 0o755)
	}
}
func (e *env) userHome() string  { return filepath.Join(e.root, "user") }
func (e *env) socketDir() string { return filepath.Join(e.root, "sock") }
func (e *env) socket() string    { return filepath.Join(e.socketDir(), "hub.sock") }
func (e *env) configFile() string {
	return filepath.Join(e.home(), "Config", "servers.json")
}
func (e *env) cacheFile(name string) string {
	return filepath.Join(e.home(), "Data", "cache", name+".json")
}

func (e *env) environ() []string {
	var out []string
	for _, kv := range os.Environ() {
		if (!strings.HasPrefix(kv, "MCP_HUB_") || strings.HasPrefix(kv, "MCP_HUB_SKILLS_API=")) && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "PATH=") {
			out = append(out, kv)
		}
	}
	return append(append(out,
		// A private home: skills commands write to ~/.agents and ~/.claude;
		// agent commands find the fake claude and codex in ~/.local/bin.
		"HOME="+e.userHome(),
		"PATH="+filepath.Join(e.userHome(), ".local", "bin")+":/usr/bin:/bin:/usr/sbin:/sbin",
		"MCP_HUB_HOME="+e.home(),
		"MCP_HUB_SOCKET_DIR="+e.socketDir(),
		"MCP_HUB_LOG_DIR="+filepath.Join(e.root, "logs"),
		"MCP_HUB_PRIME_WAIT_SECS=15",
		// Not this Mac's Xcode skills.
		"MCP_HUB_XCODE_SKILLS=off",
		// Sign-ins go to files, never the Keychain; the sign-in page is
		// "opened" by following its redirects.
		"MCP_HUB_TOKEN_STORE=file",
		"MCP_HUB_OPEN=/usr/bin/curl -s -L -o /dev/null",
	), e.extra...)
}

// fake is a config entry running the fake server.
func (e *env) fake(name string, tools []string, extra ...string) map[string]any {
	args := []any{"--name", name, "--tools", strings.Join(tools, ","),
		"--instructions", "Instructions for " + name + ".",
		"--spawn-log", e.spawnLog(name)}
	for _, x := range extra {
		args = append(args, x)
	}
	return map[string]any{"name": name, "command": fakeBin, "args": args}
}

func (e *env) spawnLog(name string) string { return filepath.Join(e.root, "spawns-"+name+".log") }

// spawns are the pids the fake server name started as.
func (e *env) spawns(name string) []int {
	b, _ := os.ReadFile(e.spawnLog(name))
	var out []int
	for _, l := range strings.Split(string(b), "\n") {
		if n, err := strconv.Atoi(strings.TrimSpace(l)); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func (e *env) writeConfig(servers ...map[string]any) {
	list := make([]any, len(servers))
	for i, s := range servers {
		list[i] = s
	}
	e.writeConfigDoc(map[string]any{"servers": list})
}

func (e *env) writeConfigDoc(doc map[string]any) {
	os.MkdirAll(filepath.Dir(e.configFile()), 0o700)
	b, _ := json.MarshalIndent(doc, "", "  ")
	tmp := e.configFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		e.t.Fatal(err)
	}
	os.Rename(tmp, e.configFile())
}

func (e *env) startDaemon() {
	e.t.Helper()
	log, _ := os.OpenFile(filepath.Join(e.root, "daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	cmd := exec.Command(e.hub(), "daemon")
	cmd.Env = e.environ()
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.daemon = cmd
	e.done = make(chan struct{})
	go func() { cmd.Wait(); log.Close(); close(e.done) }()
	waitFor(e.t, "the daemon's socket", func() bool {
		c, err := net.Dial("unix", e.socket())
		if err == nil {
			c.Close()
		}
		return err == nil
	})
}

// stopDaemon SIGTERMs the daemon and waits (it stops its servers first).
func (e *env) stopDaemon() {
	if e.daemon == nil {
		return
	}
	e.daemon.Process.Signal(syscall.SIGTERM)
	select {
	case <-e.done:
	case <-time.After(timeout):
		e.daemon.Process.Kill()
		<-e.done
		e.t.Errorf("the daemon didn't exit on SIGTERM")
	}
	e.daemon = nil
}

func (e *env) log() string {
	b, _ := os.ReadFile(filepath.Join(e.root, "daemon.log"))
	return string(b)
}

// cli runs the CLI with --json and decodes what it prints.
func (e *env) cli(args ...string) map[string]any {
	e.t.Helper()
	out, err := e.cliRaw(append([]string{"--json"}, args...)...)
	var v map[string]any
	if jerr := json.Unmarshal(out, &v); jerr != nil {
		e.t.Fatalf("mcp-hub %v: %v\n%s", args, err, out)
	}
	if err != nil {
		v["exitError"] = err.Error()
	}
	return v
}

func (e *env) cliRaw(args ...string) ([]byte, error) {
	cmd := exec.Command(e.hub(), args...)
	cmd.Env = e.environ()
	cmd.Dir = e.root
	return cmd.Output()
}

// serverState is one server's entry in the servers report.
func (e *env) serverState(name string) map[string]any {
	rep := e.cli("servers")
	for _, s := range rep["servers"].([]any) {
		if m := s.(map[string]any); m["name"] == name {
			return m
		}
	}
	return map[string]any{}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// MARK: shim

type shim struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	msgs   chan map[string]any
	seen   []map[string]any
	nextID int
	mu     sync.Mutex
}

func (e *env) shim() *shim {
	e.t.Helper()
	return e.shimIn(e.root)
}

// shimIn is a session whose agent runs in dir.
func (e *env) shimIn(dir string) *shim {
	e.t.Helper()
	cmd := exec.Command(e.hub())
	cmd.Dir = dir
	// If a shim ever has to start a hub of its own (it shouldn't here), that
	// hub leaves soon instead of lingering.
	cmd.Env = append(e.environ(), "MCP_HUB_IDLE_EXIT=5")
	cmd.Stderr = os.Stderr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	s := &shim{t: e.t, cmd: cmd, stdin: stdin, msgs: make(chan map[string]any, 1024), nextID: 100}
	go func() {
		r := bufio.NewReaderSize(stdout, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				var m map[string]any
				dec := json.NewDecoder(strings.NewReader(string(line)))
				dec.UseNumber()
				if dec.Decode(&m) == nil {
					s.msgs <- m
				}
			}
			if err != nil {
				close(s.msgs)
				return
			}
		}
	}()
	e.t.Cleanup(s.close)
	return s
}

func (s *shim) close() {
	if s.cmd.Process != nil {
		s.cmd.Process.Kill()
		s.cmd.Wait()
	}
}

func (s *shim) send(m map[string]any) {
	b, _ := json.Marshal(m)
	s.stdin.Write(append(b, '\n'))
}

// take is the first message matching pred (received earlier or within d);
// it's consumed.
func (s *shim) take(pred func(map[string]any) bool, d time.Duration) map[string]any {
	for i, m := range s.seen {
		if pred(m) {
			s.seen = append(s.seen[:i], s.seen[i+1:]...)
			return m
		}
	}
	deadline := time.After(d)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				return nil
			}
			if pred(m) {
				return m
			}
			s.seen = append(s.seen, m)
		case <-deadline:
			return nil
		}
	}
}

func idEq(a, b any) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func (s *shim) response(id any) map[string]any {
	s.t.Helper()
	m := s.take(func(m map[string]any) bool { _, isReq := m["method"]; return !isReq && idEq(m["id"], id) }, timeout)
	if m == nil {
		s.t.Fatalf("no response to id %v", id)
	}
	return m
}

func (s *shim) request(method string, params map[string]any) map[string]any {
	s.t.Helper()
	s.nextID++
	id := s.nextID
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return s.response(id)
}

func (s *shim) initialize() map[string]any {
	r := s.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"roots": map[string]any{}}, "clientInfo": map[string]any{"name": "test", "version": "0"}})
	s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return r
}

func (s *shim) toolNames() []string {
	r := s.request("tools/list", map[string]any{})
	var out []string
	for _, t := range dig(r, "result", "tools").([]any) {
		out = append(out, t.(map[string]any)["name"].(string))
	}
	return out
}

func (s *shim) call(tool string, args map[string]any) map[string]any {
	return s.request("tools/call", map[string]any{"name": tool, "arguments": args})
}

func (s *shim) clearSeen() { s.seen = nil }

func isMethod(name string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["method"] == name }
}

// dig walks maps and lists by key or index.
func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func text(t *testing.T, resp map[string]any) string {
	t.Helper()
	s, ok := dig(resp, "result", "content", 0, "text").(string)
	if !ok {
		t.Fatalf("no text in %v", resp)
	}
	return s
}

func isError(resp map[string]any) bool {
	_, e := resp["error"]
	return e || dig(resp, "result", "isError") == true
}

func num(v any) int {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case float64:
		return int(n)
	}
	return -1
}
