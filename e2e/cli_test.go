//go:build !windows

package e2e

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// Servers added, changed and removed through the CLI apply to a running hub
// at once, and sessions hear about it.
func TestCLIServerEditsApplyToTheRunningHub(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := s.toolNames(); !slices.Equal(got, []string{"alpha_echo"}) {
		t.Fatal(got)
	}
	s.clearSeen()
	add := e.cli("servers", "add", "beta", "--env", "TOKEN=secret", "--", fakeBin, "--name", "beta", "--tools", "x")
	if add["exitError"] != nil || !strings.Contains(add["message"].(string), "Added beta") {
		t.Fatal(add)
	}
	if s.take(isMethod("notifications/tools/list_changed"), timeout) == nil {
		t.Fatal("no list_changed after servers add")
	}
	waitFor(t, "beta's tools", func() bool { return slices.Contains(s.toolNames(), "beta_x") })
	show := e.cli("servers", "show", "beta")
	if dig(show, "env", "TOKEN") != "secret" {
		t.Fatal(show)
	}
	if dup := e.cli("servers", "add", "beta", "--", "true"); dup["error"] == nil {
		t.Fatal("added a duplicate")
	}

	s.clearSeen()
	e.cli("servers", "disable", "beta")
	waitFor(t, "beta to leave", func() bool { return !slices.Contains(s.toolNames(), "beta_x") })
	if st := e.serverState("beta"); st["state"] != "disabled" {
		t.Fatal(st)
	}
	e.cli("servers", "enable", "beta")
	waitFor(t, "beta to come back", func() bool { return slices.Contains(s.toolNames(), "beta_x") })

	set := e.cli("servers", "set", "beta", "--idle-timeout", "30", "--unset-env", "TOKEN")
	if set["exitError"] != nil {
		t.Fatal(set)
	}
	show = e.cli("servers", "show", "beta")
	if num(show["idleTimeoutSecs"]) != 30 || dig(show, "env", "TOKEN") != nil {
		t.Fatal(show)
	}
	e.cli("servers", "remove", "beta")
	waitFor(t, "beta to be removed", func() bool { return len(e.cli("servers")["servers"].([]any)) == 1 })
	b, _ := os.ReadFile(e.configFile())
	if strings.Contains(string(b), "beta") {
		t.Fatal("beta still in the config")
	}
}

// Without a hub, the CLI edits the config and reports from it.
func TestCLIWorksWithoutAHub(t *testing.T) {
	e := newEnv(t)
	if r := e.cli("servers", "add", "alpha", "--command-line", fakeBin+" --name alpha --tools 'a b'"); r["exitError"] != nil {
		t.Fatal(r)
	}
	st := e.cli("status")
	if st["running"] == true || num(st["servers"]) != 1 {
		t.Fatal(st)
	}
	show := e.cli("servers", "show", "alpha")
	if !slices.Equal(toStrings(show["args"]), []string{"--name", "alpha", "--tools", "a b"}) {
		t.Fatal(show)
	}
	if r := e.cli("servers", "disable", "nope"); r["error"] == nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "folders", "add", "/no/such/folder"); r["error"] == nil {
		t.Fatal(r)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// status --watch --json prints a snapshot, then another when things change,
// and follows the hub as it comes and goes.
func TestStatusWatchStreamsSnapshots(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"echo"}))
	cmd := exec.Command(hubBin, "status", "--watch", "--json")
	cmd.Env = e.environ()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	lines := make(chan map[string]any, 64)
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				lines <- m
			}
		}
		close(lines)
	}()
	next := func(pred func(map[string]any) bool) map[string]any {
		deadline := time.After(timeout)
		for {
			select {
			case m := <-lines:
				if pred(m) {
					return m
				}
			case <-deadline:
				t.Fatal("no matching snapshot")
			}
		}
	}
	next(func(m map[string]any) bool {
		return dig(m, "status", "running") != true && len(dig(m, "servers", "servers").([]any)) == 1
	})
	e.startDaemon()
	next(func(m map[string]any) bool { return dig(m, "status", "running") == true })
	s := e.shim()
	s.initialize()
	text(t, s.call("alpha_echo", map[string]any{"text": "x"}))
	next(func(m map[string]any) bool {
		return dig(m, "servers", "servers", 0, "state") == "running" && num(dig(m, "status", "sessions")) == 1
	})
}
