//go:build !windows

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Per-session servers run one process for each session, per-project ones
// one for each folder (answering roots/list with it), and shared ones
// see which session is asking in _meta.
func TestPerSessionAndPerProjectModes(t *testing.T) {
	e := newEnv(t)
	solo := e.fake("solo", []string{"whoami"})
	solo["mode"] = "per-session"
	proj := e.fake("proj", []string{"whoami", "ask_roots"})
	proj["mode"] = "per-project"
	e.writeConfig(solo, proj, e.fake("shared", []string{"meta"}))
	e.startDaemon()
	a, b := filepath.Join(e.root, "a"), filepath.Join(e.root, "b")
	os.MkdirAll(a, 0o755)
	os.MkdirAll(b, 0o755)
	s1, s2, s3 := e.shimIn(a), e.shimIn(b), e.shimIn(a)
	for _, s := range []*shim{s1, s2, s3} {
		s.initialize()
	}
	pid := func(s *shim, tool string) string { return text(t, s.call(tool, map[string]any{})) }

	// Per session: three sessions, three processes; the same one again for
	// the same session.
	p1, p2, p3 := pid(s1, "solo_whoami"), pid(s2, "solo_whoami"), pid(s3, "solo_whoami")
	if p1 == p2 || p1 == p3 || p2 == p3 || pid(s1, "solo_whoami") != p1 {
		t.Fatalf("per-session pids: %s %s %s", p1, p2, p3)
	}
	// Per project: a and a share, b has its own.
	q1, q2, q3 := pid(s1, "proj_whoami"), pid(s2, "proj_whoami"), pid(s3, "proj_whoami")
	if q1 != q3 || q1 == q2 {
		t.Fatalf("per-project pids: %s %s %s", q1, q2, q3)
	}
	// Its roots are the project folder.
	roots := text(t, s2.call("proj_ask_roots", map[string]any{}))
	real, _ := filepath.EvalSymlinks(b)
	if !strings.Contains(roots, "file://"+b) && !strings.Contains(roots, "file://"+real) {
		t.Fatalf("roots: %s", roots)
	}

	// The report shows the instances.
	st := e.serverState("solo")
	if st["mode"] != "per-session" || len(st["instances"].([]any)) != 3 || st["state"] != "running" {
		t.Fatalf("solo: %v", st)
	}

	// A session's instance goes when the session does.
	s2.close()
	waitFor(t, "s2's instance to go", func() bool {
		in, _ := e.serverState("solo")["instances"].([]any)
		return len(in) == 2
	})
	if pidAlive(num(json.Number(p2))) {
		waitFor(t, "s2's process to stop", func() bool { return !pidAlive(num(json.Number(p2))) })
	}

	// Shared servers see the session in _meta.
	var m map[string]any
	json.Unmarshal([]byte(text(t, s1.call("shared_meta", map[string]any{}))), &m)
	sess, _ := m["io.mcp-hub/session"].(map[string]any)
	other := map[string]any{}
	json.Unmarshal([]byte(text(t, s3.call("shared_meta", map[string]any{}))), &other)
	otherSess, _ := other["io.mcp-hub/session"].(map[string]any)
	if sess["id"] == nil || sess["id"] == otherSess["id"] || !strings.HasSuffix(sess["cwd"].(string), "/a") {
		t.Fatalf("session meta: %v / %v", sess, otherSess)
	}
}
