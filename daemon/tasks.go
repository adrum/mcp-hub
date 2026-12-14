package daemon

import (
	"github.com/adrum/mcp-hub/protocol"
)

// Tasks (MCP 2025-11-25): a tools/call with a task answers at once with a
// task the session polls (tasks/get), waits on (tasks/result) or cancels.
// The hub remembers which server and session each task belongs to, routes
// the task requests there, and keeps sessions out of each other's tasks,
// as the spec asks of a receiver that knows who's asking.

type taskOwner struct {
	server  string
	session int64
}

// tasksCapability is what the hub declares when a server runs tool calls
// as tasks.
func tasksCapability() map[string]any {
	return map[string]any{"list": map[string]any{}, "cancel": map[string]any{},
		"requests": map[string]any{"tools": map[string]any{"call": map[string]any{}}}}
}

// runsToolTasks: the server declared tasks.requests.tools.call.
func runsToolTasks(caps map[string]any) bool {
	t, _ := caps["tasks"].(map[string]any)
	r, _ := t["requests"].(map[string]any)
	tools, _ := r["tools"].(map[string]any)
	_, ok := tools["call"]
	return ok
}

func (h *Hub) recordTask(id, server string, session int64) {
	h.taskMu.Lock()
	h.tasks[id] = taskOwner{server, session}
	h.taskMu.Unlock()
}

func (h *Hub) taskOwner(id string) (taskOwner, bool) {
	h.taskMu.Lock()
	defer h.taskMu.Unlock()
	o, ok := h.tasks[id]
	return o, ok
}

func (h *Hub) forgetTask(id string) {
	h.taskMu.Lock()
	delete(h.tasks, id)
	h.taskMu.Unlock()
}

// dropTasks: a session left; nobody can ask after its tasks now.
func (h *Hub) dropTasks(session int64) {
	h.taskMu.Lock()
	for id, o := range h.tasks {
		if o.session == session {
			delete(h.tasks, id)
		}
	}
	h.taskMu.Unlock()
}

// taskStatus passes a server's status notification to the task's session.
func (h *Hub) taskStatus(server, id string, msg map[string]any) {
	o, ok := h.taskOwner(id)
	if !ok || o.server != server {
		return
	}
	// A modern session polls (tasks/get): its notifications come only on a
	// listen stream, and the hub doesn't subscribe to task ids.
	if s := h.session(o.session); s != nil && !s.modern.Load() {
		s.send(msg)
	}
}

func unknownTask() *protocol.RPCError {
	return &protocol.RPCError{Code: protocol.InvalidParams, Message: "no such task"}
}

// taskRequest routes tasks/get, tasks/result and tasks/cancel to the
// task's server, for the session that created it.
func (h *Hub) taskRequest(s *Session, id any, method string, params map[string]any) {
	taskID, _ := params["taskId"].(string)
	o, ok := h.taskOwner(taskID)
	if !ok || o.session != s.ID {
		e := unknownTask()
		s.send(protocol.Error(id, e.Code, e.Message))
		return
	}
	srv := h.server(o.server)
	if srv == nil {
		h.forgetTask(taskID)
		s.send(protocol.Error(id, protocol.InvalidParams, o.server+" isn't in "+h.opts.appName()+" any more"))
		return
	}
	if err := srv.forSession(s).forward(s, id, method, copyParams(params)); err != nil {
		s.send(protocol.Error(id, protocol.InternalError, err.Error()))
	}
}

// listTasks is the session's own tasks, each as its server reports it now;
// tasks the server no longer knows are forgotten.
func (h *Hub) listTasks(s *Session, id any) {
	h.taskMu.Lock()
	var mine []string
	owners := map[string]taskOwner{}
	for tid, o := range h.tasks {
		if o.session == s.ID {
			mine = append(mine, tid)
			owners[tid] = o
		}
	}
	h.taskMu.Unlock()
	out := []any{}
	for _, tid := range mine {
		srv := h.server(owners[tid].server)
		if srv == nil {
			h.forgetTask(tid)
			continue
		}
		r, err := srv.forSession(s).requestFor(s.ID, "tasks/get", map[string]any{"taskId": tid})
		if err != nil {
			if err.Code == protocol.InvalidParams {
				h.forgetTask(tid)
			}
			continue
		}
		out = append(out, r)
	}
	s.send(protocol.Result(id, map[string]any{"tasks": out}))
}
