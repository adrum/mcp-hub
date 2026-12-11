//go:build !windows

package e2e

import (
	"strings"
	"testing"
	"time"
)

// Tasks pass through: a task-augmented call creates a task its session can
// poll, wait on, list and cancel, and no other session can; status
// notifications and the server's questions while tasks/result waits reach
// the task's session.
func TestTasksPassThrough(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("alpha", []string{"sleep", "ask_task"}, "--tasks"), e.fake("beta", []string{"echo"}, "--claim-task-support"))
	e.startDaemon()
	s1, s2 := e.shim(), e.shim()
	init := s1.initialize()
	s2.initialize()
	if dig(init, "result", "capabilities", "tasks", "requests", "tools", "call") == nil {
		t.Fatalf("hub doesn't declare tasks: %v", init)
	}
	defs := map[string]any{}
	for _, x := range dig(s1.request("tools/list", map[string]any{}), "result", "tools").([]any) {
		defs[dig(x, "name").(string)] = x
	}
	if dig(defs["alpha_sleep"], "execution", "taskSupport") != "optional" || dig(defs["beta_echo"], "execution", "taskSupport") != nil {
		t.Fatalf("taskSupport: %v / %v", defs["alpha_sleep"], defs["beta_echo"])
	}

	asTask := func(s *shim, tool string, args map[string]any) string {
		t.Helper()
		r := s.request("tools/call", map[string]any{"name": tool, "arguments": args, "task": map[string]any{"ttl": 60000}})
		id, _ := dig(r, "result", "task", "taskId").(string)
		if id == "" || dig(r, "result", "task", "status") != "working" {
			t.Fatalf("no task: %v", r)
		}
		return id
	}
	id := asTask(s1, "alpha_sleep", map[string]any{"ms": 300})

	// Another session can't see or touch it.
	if r := s2.request("tasks/get", map[string]any{"taskId": id}); r["error"] == nil {
		t.Fatalf("another session read the task: %v", r)
	}
	if r := s2.request("tasks/list", map[string]any{}); len(dig(r, "result", "tasks").([]any)) != 0 {
		t.Fatalf("another session listed it: %v", r)
	}
	if r := s1.request("tasks/list", map[string]any{}); dig(r, "result", "tasks", 0, "taskId") != id {
		t.Fatalf("tasks/list: %v", r)
	}
	if st := s1.take(func(m map[string]any) bool {
		return m["method"] == "notifications/tasks/status" && dig(m, "params", "status") == "completed"
	}, 5*time.Second); st == nil {
		t.Fatal("no status notification")
	}
	if got := text(t, s1.request("tasks/result", map[string]any{"taskId": id})); got != "task "+id+" ran sleep" {
		t.Fatal(got)
	}

	// While tasks/result waits, the server's question goes to this session.
	ask := asTask(s1, "alpha_ask_task", map[string]any{})
	s1.send(map[string]any{"jsonrpc": "2.0", "id": "wait", "method": "tasks/result", "params": map[string]any{"taskId": ask}})
	q := s1.take(isMethod("elicitation/create"), 5*time.Second)
	if q == nil {
		t.Fatal("the question didn't reach the session")
	}
	s1.send(map[string]any{"jsonrpc": "2.0", "id": q["id"], "result": map[string]any{"action": "accept", "content": map[string]any{"name": "Ann"}}})
	if got := text(t, s1.response("wait")); !strings.Contains(got, "Ann") {
		t.Fatal(got)
	}

	// Cancel.
	long := asTask(s1, "alpha_sleep", map[string]any{"ms": 10000})
	if r := s2.request("tasks/cancel", map[string]any{"taskId": long}); r["error"] == nil {
		t.Fatalf("another session cancelled it: %v", r)
	}
	if r := s1.request("tasks/cancel", map[string]any{"taskId": long}); dig(r, "result", "status") != "cancelled" {
		t.Fatalf("cancel: %v", r)
	}
}
