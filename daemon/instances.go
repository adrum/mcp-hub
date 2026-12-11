package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// Servers that keep state for whoever uses them can't be shared: in
// per-session mode each agent session gets its own process, and in
// per-project mode each working folder gets one, shared by the sessions in
// it. The configured Server still learns the tools (once, then stops),
// so the catalog and tools/list work as for any server; calls go to the
// session's instance, which is started on demand, answers roots/list with
// its folder, stops when idle, and (per session) when its session ends.
//
// Shared servers get the session instead: every request carries
// _meta["io.mcp-hub/session"] = {id, cwd}, so a server that knows it can
// keep per-session state and still run once.

const metaSession = "io.mcp-hub/session"

func (s *Server) mode() string {
	if m := s.Spec().Mode; m != "" {
		return m
	}
	return config.ModeShared
}

// forSession is the process a session's requests go to.
func (s *Server) forSession(sess *Session) *Server {
	info := sess.info()
	return s.instanceFor(sess.ID, info.Cwd)
}

func (s *Server) instanceFor(session int64, cwd string) *Server {
	if s.parent != nil {
		return s
	}
	key := ""
	switch s.mode() {
	case config.ModePerSession:
		key = fmt.Sprintf("session %d", session)
	case config.ModePerProject:
		if cwd == "" {
			cwd = config.Home()
		}
		key = cwd
	default:
		return s
	}
	s.instMu.Lock()
	defer s.instMu.Unlock()
	if inst := s.instances[key]; inst != nil {
		return inst
	}
	spec := s.Spec()
	root := cwd
	if root == "" {
		root = config.Home()
	}
	if spec.URL == "" && (spec.Cwd == "" || !filepath.IsAbs(config.Expand(spec.Cwd, config.Home()))) {
		// Relative to the project (or the session's folder).
		spec.Cwd = filepath.Join(root, spec.Cwd)
	}
	inst := newServer(spec, s.hub, "")
	inst.parent, inst.key, inst.root, inst.session = s, key, root, session
	inst.info = s.Info()
	if s.instances == nil {
		s.instances = map[string]*Server{}
	}
	s.instances[key] = inst
	logf("[%s] new instance for %s", s.Name, key)
	return inst
}

func (s *Server) instanceList() []*Server {
	s.instMu.Lock()
	defer s.instMu.Unlock()
	out := make([]*Server, 0, len(s.instances))
	for _, i := range s.instances {
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].key < out[b].key })
	return out
}

// stopInstances stops and forgets every instance (the entry changed or
// went away).
func (s *Server) stopInstances(why string) {
	s.instMu.Lock()
	list := s.instances
	s.instances = nil
	s.instMu.Unlock()
	for _, i := range list {
		i.stop(why, false)
	}
}

// dropSessionInstance: a session ended; its per-session instance goes.
func (s *Server) dropSessionInstance(session int64) {
	key := fmt.Sprintf("session %d", session)
	s.instMu.Lock()
	inst := s.instances[key]
	delete(s.instances, key)
	s.instMu.Unlock()
	if inst != nil {
		inst.stop("its session ended", false)
	}
}

// adoptTools: an instance learned the tools; the configured server keeps
// them for the catalog (and its cache), if it didn't know them.
func (s *Server) adoptTools(e *Entry) {
	if s.Info() != nil {
		return
	}
	spec := s.Spec()
	l := launchOf(spec)
	c := e.clone()
	c.Fingerprint = fingerprint(spec, l.cwd, l.pathEnv)
	s.mu.Lock()
	s.info = c
	s.notify()
	s.mu.Unlock()
	if err := saveCache(s.cacheDir, s.Name, c); err != nil {
		logf("[%s] %v", s.Name, err)
	}
	s.hub.rebuildCatalog()
}

// rootsResult answers roots/list for an instance: its folder.
func (s *Server) rootsResult() map[string]any {
	return map[string]any{"roots": []any{map[string]any{"uri": "file://" + s.root, "name": filepath.Base(s.root)}}}
}

// allServers are the configured servers and their instances.
func (h *Hub) allServers() []*Server {
	var out []*Server
	for _, s := range h.serverList() {
		out = append(out, s)
		out = append(out, s.instanceList()...)
	}
	return out
}

func newSessionToken() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// withSessionMeta adds the session's id and folder to a request's _meta.
func withSessionMeta(params map[string]any, sess *Session) map[string]any {
	meta := map[string]any{}
	if m, ok := params["_meta"].(map[string]any); ok {
		for k, v := range m {
			meta[k] = v
		}
	}
	meta[metaSession] = map[string]any{"id": sess.Token, "cwd": sess.info().Cwd}
	params["_meta"] = meta
	return params
}

// instanceStates are a configured server's instances for reports.
func (s *Server) instanceStates() []protocol.InstanceState {
	var out []protocol.InstanceState
	for _, i := range s.instanceList() {
		st := i.snapshot()
		out = append(out, protocol.InstanceState{Key: i.key, State: st.State, PID: st.PID, Sessions: st.Sessions, LastCall: st.LastCall, LastError: st.LastError})
	}
	return out
}
