package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/adrum/mcp-hub/protocol"
)

// Sessions on MCP 2026-07-28 (see modern.go for servers): no initialize,
// so the hub learns a session's version, capabilities and identity from
// each request's _meta; answers server/discover; adds resultType to every
// result; sends change notifications only on the session's
// subscriptions/listen streams; and, when an older server asks a session
// something mid-call, answers the call with input_required and resumes it
// when the session retries.

const askTimeout = 10 * time.Minute

// noteMeta reads a request's _meta: a 2026-07-28 version marks the session
// modern and brings its capabilities and identity.
func (s *Session) noteMeta(params map[string]any) {
	meta, _ := params["_meta"].(map[string]any)
	if v, _ := meta[metaVersion].(string); v != ModernVersion {
		return
	}
	s.modern.Store(true)
	if caps, ok := meta[metaClientCaps].(map[string]any); ok {
		s.apps.Store(clientRendersApps(caps))
		ext, _ := caps["extensions"].(map[string]any)
		_, tasks := ext[TasksExtension]
		s.tasksExt.Store(tasks)
	}
	if info, ok := meta[metaClientInfo].(map[string]any); ok {
		s.mu.Lock()
		s.client = info
		s.mu.Unlock()
	}
}

// withResultType: a result to a modern session says it's complete unless
// it says otherwise.
func withResultType(m any) any {
	msg, ok := m.(map[string]any)
	if !ok {
		return m
	}
	r, ok := msg["result"].(map[string]any)
	if !ok {
		return m
	}
	if _, has := r["resultType"]; has {
		return m
	}
	r2 := make(map[string]any, len(r)+1)
	for k, v := range r {
		r2[k] = v
	}
	r2["resultType"] = "complete"
	out := make(map[string]any, len(msg))
	for k, v := range msg {
		out[k] = v
	}
	out["result"] = r2
	return out
}

// discoverResult is server/discover's answer: every version the hub
// speaks, and its capabilities as initialize would give them.
func (h *Hub) discoverResult() map[string]any {
	h.waitCatalog(h.opts.PrimeWait)
	c := h.catalog()
	init := initializeResult(map[string]any{}, c.Instructions, h.opts.ServerName, h.opts.Version, c)
	caps, _ := init["capabilities"].(map[string]any)
	delete(caps, "tasks") // tasks moved to an extension in 2026-07-28
	if c.TasksExt {
		ext, _ := caps["extensions"].(map[string]any)
		if ext == nil {
			ext = map[string]any{}
			caps["extensions"] = ext
		}
		ext[TasksExtension] = map[string]any{}
	}
	return map[string]any{
		"supportedVersions": append([]any{ModernVersion}, toAny(SupportedVersions)...),
		"capabilities":      caps,
		"instructions":      c.Instructions,
		"_meta":             map[string]any{metaServerInfo: map[string]any{"name": h.opts.ServerName, "version": h.opts.Version}},
		"ttlMs":             0,
		"cacheScope":        "private",
	}
}

func toAny(l []string) []any {
	out := make([]any, len(l))
	for i, x := range l {
		out[i] = x
	}
	return out
}

// MARK: subscriptions/listen

type listenFilter struct {
	id                       any
	tools, prompts, resource bool
	uris                     []string
}

var listFlags = map[string]string{
	"notifications/tools/list_changed":     "toolsListChanged",
	"notifications/prompts/list_changed":   "promptsListChanged",
	"notifications/resources/list_changed": "resourcesListChanged",
}

func (f listenFilter) wants(method string) bool {
	switch listFlags[method] {
	case "toolsListChanged":
		return f.tools
	case "promptsListChanged":
		return f.prompts
	case "resourcesListChanged":
		return f.resource
	}
	return false
}

// tagged is a notification on one listen stream.
func tagged(method string, params map[string]any, sub any) map[string]any {
	p := make(map[string]any, len(params)+1)
	for k, v := range params {
		p[k] = v
	}
	meta := map[string]any{}
	if m, ok := params["_meta"].(map[string]any); ok {
		for k, v := range m {
			meta[k] = v
		}
	}
	meta[metaSubID] = sub
	p["_meta"] = meta
	return protocol.Notification(method, p)
}

// notifyListeners sends a list change to the streams that asked for it.
func (s *Session) notifyListeners(method string) {
	s.mu.Lock()
	var subs []any
	for _, f := range s.listens {
		if f.wants(method) {
			subs = append(subs, f.id)
		}
	}
	s.mu.Unlock()
	for _, id := range subs {
		s.send(tagged(method, map[string]any{}, id))
	}
}

// resourceUpdated sends an update to the streams subscribed to uri.
func (s *Session) resourceUpdated(uri string, params map[string]any) {
	s.mu.Lock()
	var subs []any
	for _, f := range s.listens {
		if slices.Contains(f.uris, uri) {
			subs = append(subs, f.id)
		}
	}
	s.mu.Unlock()
	for _, id := range subs {
		s.send(tagged("notifications/resources/updated", params, id))
	}
}

// listen opens a stream: it's acknowledged with what the hub honors, and
// stays open (no reply) until the session cancels it or leaves.
func (h *Hub) listen(s *Session, id any, params map[string]any) {
	want, _ := params["notifications"].(map[string]any)
	f := listenFilter{id: id}
	f.tools, _ = want["toolsListChanged"].(bool)
	f.prompts, _ = want["promptsListChanged"].(bool)
	f.resource, _ = want["resourcesListChanged"].(bool)
	if l, ok := want["resourceSubscriptions"].([]any); ok {
		for _, x := range l {
			uri, _ := x.(string)
			if uri == "" {
				continue
			}
			if err := h.addSub(s, uri); err == nil {
				f.uris = append(f.uris, uri)
			}
		}
	}
	s.mu.Lock()
	s.listens[protocol.IDKey(id)] = f
	s.mu.Unlock()
	ack := map[string]any{}
	if f.tools {
		ack["toolsListChanged"] = true
	}
	if f.prompts {
		ack["promptsListChanged"] = true
	}
	if f.resource {
		ack["resourcesListChanged"] = true
	}
	if len(f.uris) > 0 {
		ack["resourceSubscriptions"] = toAny(f.uris)
	}
	s.send(tagged("notifications/subscriptions/acknowledged", map[string]any{"notifications": ack}, id))
}

// unlisten ends a stream the session cancelled; true when it was one.
func (h *Hub) unlisten(s *Session, id any) bool {
	key := protocol.IDKey(id)
	s.mu.Lock()
	f, ok := s.listens[key]
	delete(s.listens, key)
	still := map[string]bool{}
	for _, o := range s.listens {
		for _, u := range o.uris {
			still[u] = true
		}
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	for _, u := range f.uris {
		if !still[u] {
			h.removeSub(s, u)
		}
	}
	return true
}

// MARK: asking a session (for a modern server's input_required)

// ask puts a request to the session and waits for its answer.
func (s *Session) ask(method string, params map[string]any) (map[string]any, *protocol.RPCError) {
	key := fmt.Sprintf("mcp-hub-ask-%d", s.nextUp.Add(1))
	ch := make(chan map[string]any, 1)
	s.mu.Lock()
	s.upstream[key] = upstream{reply: ch}
	s.mu.Unlock()
	s.send(protocol.Request(key, method, params))
	t := time.NewTimer(askTimeout)
	defer t.Stop()
	select {
	case msg := <-ch:
		if e := protocol.ErrorOf(msg); e != nil {
			return nil, e
		}
		r, _ := msg["result"].(map[string]any)
		return r, nil
	case <-t.C:
		s.mu.Lock()
		delete(s.upstream, key)
		s.mu.Unlock()
		return nil, internalErr("no answer in time")
	}
}

// MARK: an older server's request, for a modern session

type parked struct {
	server  *Server
	gen     uint64
	childID any
	pending int64
	session int64
}

const parkPrefix = "mcp-hub:"

func newToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// park: an older server asked something (elicitation, sampling, roots)
// during a modern session's call, which can't take requests. The call is
// answered with input_required; the session's retry brings the answer and
// takes the call over.
func (h *Hub) park(srv *Server, gen uint64, childID any, method string, params map[string]any, pendingID int64, sess *Session, origID any) {
	token := newToken()
	h.parkMu.Lock()
	h.parked[token] = parked{srv, gen, childID, pendingID, sess.ID}
	h.parkMu.Unlock()
	sess.send(protocol.Result(origID, map[string]any{
		"resultType":    "input_required",
		"inputRequests": map[string]any{"input": map[string]any{"method": method, "params": params}},
		"requestState":  parkPrefix + token,
	}))
}

// resume: a modern session retried a call the hub parked.
func (h *Hub) resume(s *Session, id any, params map[string]any) {
	token := strings.TrimPrefix(params["requestState"].(string), parkPrefix)
	h.parkMu.Lock()
	p, ok := h.parked[token]
	if ok && p.session == s.ID {
		delete(h.parked, token)
	}
	h.parkMu.Unlock()
	if !ok || p.session != s.ID {
		s.send(protocol.Error(id, protocol.InvalidParams, "that request can't be resumed (it ended or belongs to another session)"))
		return
	}
	if !p.server.adopt(p.gen, p.pending, s.ID, id) {
		s.send(protocol.Error(id, protocol.InternalError, p.server.Name+" stopped before the answer arrived"))
		return
	}
	answers, _ := params["inputResponses"].(map[string]any)
	if a, ok := answers["input"].(map[string]any); ok {
		p.server.answer(p.gen, protocol.Result(p.childID, a))
	} else {
		p.server.answer(p.gen, protocol.Error(p.childID, protocol.InternalError, "the client didn't answer"))
	}
}

// dropParked: a session left; answer what its calls were asked.
func (h *Hub) dropParked(session int64) {
	h.parkMu.Lock()
	var gone []parked
	for t, p := range h.parked {
		if p.session == session {
			gone = append(gone, p)
			delete(h.parked, t)
		}
	}
	h.parkMu.Unlock()
	for _, p := range gone {
		p.server.answer(p.gen, protocol.Error(p.childID, protocol.InternalError, "the session that was asked disconnected"))
	}
}

// subscribedURIs are the resources sessions want from server.
func (h *Hub) subscribedURIs(server string) []any {
	h.resMu.Lock()
	defer h.resMu.Unlock()
	var out []any
	for key, subs := range h.resSubs {
		if key.server == server && len(subs) > 0 {
			out = append(out, key.uri)
		}
	}
	return out
}
