package daemon

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/adrum/mcp-hub/protocol"
)

// One agent session on the hub (one mcp connection from a shim). The hub
// presents itself as a single MCP server with every server's tools;
// tools/call is routed to the server that owns the tool.
//
// initialize, ping and tools/list are answered on the session's reader;
// each tools/call runs on its own goroutine, so one slow call (or a server
// that's starting) doesn't hold up the others.

// SupportedVersions are the MCP versions the hub speaks to agents, newest
// first.
var SupportedVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// ContextMethod is the notification a shim sends: where its agent runs.
const ContextMethod = "mcp-hub/context"

type upstream struct {
	server  *Server
	gen     uint64
	childID any
	// reply, when set, takes the session's answer instead (the hub asked).
	reply chan map[string]any
}

// sessionOut is where a session's messages go: a shim's socket, or an
// HTTP session's streams.
type sessionOut interface{ Write(m any) error }

// Session is one connected agent.
type Session struct {
	ID int64
	// Token identifies the session to servers (io.mcp-hub/session).
	Token       string
	ConnectedAt int64
	out         sessionOut

	mu          sync.Mutex
	context     map[string]any
	client      map[string]any
	initialized atomic.Bool
	skills      atomic.Bool
	// apps: the client renders MCP Apps.
	apps     atomic.Bool
	upstream map[string]upstream
	nextUp   atomic.Int64
	// modern: it speaks 2026-07-28 (see sessions2026.go); listens are its
	// subscriptions/listen streams.
	modern  atomic.Bool
	listens map[string]listenFilter
	// tasksExt: it declared the 2026 tasks extension.
	tasksExt atomic.Bool
}

func (s *Session) send(m any) {
	if s.modern.Load() {
		m = withResultType(m)
	}
	s.out.Write(m)
}

// listResult adds what a 2026-07-28 list result carries: how long it may
// be cached (not at all: the hub's lists change as servers come and go)
// and for whom.
func (s *Session) listResult(r map[string]any) map[string]any {
	if s.modern.Load() {
		r["ttlMs"] = 0
		r["cacheScope"] = "private"
	}
	return r
}

func (s *Session) setContext(ctx map[string]any) {
	s.mu.Lock()
	s.context = ctx
	s.mu.Unlock()
}

func (s *Session) info() protocol.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := protocol.SessionInfo{ID: s.ID, ConnectedAt: s.ConnectedAt}
	i.Cwd, _ = s.context["cwd"].(string)
	if n, ok := asInt64(s.context["pid"]); ok {
		i.PID = int(n)
	}
	if n, ok := asInt64(s.context["ppid"]); ok {
		i.PPID = int(n)
	}
	i.Client, _ = s.client["name"].(string)
	return i
}

// forwardRequest passes a request from a child (sampling, elicitation,
// roots) to this session under an id of the hub's.
func (s *Session) forwardRequest(server *Server, gen uint64, childID any, msg map[string]any) {
	key := fmt.Sprintf("mcp-hub-%s-%d", server.Name, s.nextUp.Add(1))
	s.mu.Lock()
	s.upstream[key] = upstream{server: server, gen: gen, childID: childID}
	s.mu.Unlock()
	out := map[string]any{}
	for k, v := range msg {
		out[k] = v
	}
	out["id"] = key
	s.send(out)
}

// cancelUpstream: the child cancelled a request it sent here.
func (s *Session) cancelUpstream(server string, gen uint64, childID any) {
	want := protocol.IDKey(childID)
	s.mu.Lock()
	found := ""
	for k, u := range s.upstream {
		if u.server.Name == server && u.gen == gen && protocol.IDKey(u.childID) == want {
			found = k
			break
		}
	}
	if found != "" {
		delete(s.upstream, found)
	}
	s.mu.Unlock()
	if found != "" {
		s.send(protocol.Notification("notifications/cancelled", map[string]any{"requestId": found}))
	}
}

// close answers the children's requests the session held.
func (s *Session) close() {
	s.mu.Lock()
	ups := s.upstream
	s.upstream = map[string]upstream{}
	s.mu.Unlock()
	for _, u := range ups {
		if u.reply != nil {
			u.reply <- protocol.Error(nil, protocol.InternalError, "the session disconnected")
			continue
		}
		u.server.answer(u.gen, protocol.Error(u.childID, protocol.InternalError, "the session that was asked disconnected"))
	}
}

// initializeResult is the hub's initialize result. The skills extension is
// declared (with directory reads) only when there's a skill source.
func initializeResult(params map[string]any, instructions, name, version string, c *Catalog) map[string]any {
	offerSkills, offerApps := c.SkillsEnabled, c.Apps
	requested, _ := params["protocolVersion"].(string)
	v := SupportedVersions[0]
	if slices.Contains(SupportedVersions, requested) {
		v = requested
	}
	caps := map[string]any{
		"tools":       map[string]any{"listChanged": true},
		"resources":   map[string]any{"listChanged": true, "subscribe": true},
		"prompts":     map[string]any{"listChanged": true},
		"completions": map[string]any{},
	}
	ext := map[string]any{}
	if offerSkills {
		ext[SkillsExtension] = map[string]any{"directoryRead": true}
	}
	if offerApps {
		ext[AppsExtension] = map[string]any{}
	}
	if len(ext) > 0 {
		caps["extensions"] = ext
	}
	if c.Tasks {
		caps["tasks"] = tasksCapability()
	}
	return map[string]any{
		"protocolVersion": v,
		"capabilities":    caps,
		"serverInfo":      map[string]any{"name": name, "version": version},
		"instructions":    instructions,
	}
}

// handle serves one message from a session.
func (h *Hub) handle(s *Session, msg map[string]any) {
	params := protocol.Params(msg)
	if params == nil {
		params = map[string]any{}
	}
	kind, method, id := protocol.Classify(msg)
	switch kind {
	case protocol.KindRequest:
		s.noteMeta(params)
		if rs, ok := params["requestState"].(string); ok && strings.HasPrefix(rs, parkPrefix) && slices.Contains(mrtrMethods, method) {
			go h.resume(s, id, params)
			return
		}
		switch method {
		case "server/discover":
			s.modern.Store(true)
			s.send(protocol.Result(id, h.discoverResult()))
		case "subscriptions/listen":
			h.listen(s, id, params)
		case "initialize":
			s.mu.Lock()
			s.client, _ = params["clientInfo"].(map[string]any)
			clientCaps, _ := params["capabilities"].(map[string]any)
			s.apps.Store(clientRendersApps(clientCaps))
			s.mu.Unlock()
			h.waitCatalog(h.opts.PrimeWait)
			c := h.catalog()
			s.skills.Store(c.SkillsEnabled)
			s.send(protocol.Result(id, initializeResult(params, c.Instructions, h.opts.ServerName, h.opts.Version, c)))
			s.initialized.Store(true)
			h.changedSoon()
		case "ping", "logging/setLevel":
			s.send(protocol.Result(id, map[string]any{}))
		case "tools/list":
			h.waitCatalog(h.opts.PrimeWait)
			c := h.catalog()
			if s.apps.Load() {
				s.send(protocol.Result(id, s.listResult(map[string]any{"tools": c.Tools})))
			} else {
				s.send(protocol.Result(id, s.listResult(map[string]any{"tools": c.ModelTools})))
			}
		case "tools/call":
			go h.callTool(s, id, params)
		case "resources/read":
			if !isSkillURI(uriParam(params)) {
				go h.readResource(s, id, params)
				return
			}
			go func() {
				if r, err := h.resourcesRead(s, params); err != nil {
					s.send(protocol.Error(id, err.Code, err.Message))
				} else {
					s.send(protocol.Result(id, r))
				}
			}()
		case "skills/list", "skills/get", "resources/directory/read":
			go func() {
				var r map[string]any
				var err *protocol.RPCError
				switch method {
				case "skills/list":
					r, err = h.skillsList(params)
				case "skills/get":
					r, err = h.skillsGet(params)
				default:
					r, err = h.directoryRead(s, params)
				}
				if err != nil {
					s.send(protocol.Error(id, err.Code, err.Message))
				} else {
					s.send(protocol.Result(id, r))
				}
			}()
		case "resources/list":
			h.waitCatalog(h.opts.PrimeWait)
			s.send(protocol.Result(id, s.listResult(map[string]any{"resources": h.catalog().Resources})))
		case "resources/templates/list":
			h.waitCatalog(h.opts.PrimeWait)
			s.send(protocol.Result(id, s.listResult(map[string]any{"resourceTemplates": h.catalog().ResourceTemplates})))
		case "resources/subscribe", "resources/unsubscribe":
			go h.subscribe(s, id, params, method == "resources/subscribe")
		case "prompts/list":
			h.waitCatalog(h.opts.PrimeWait)
			s.send(protocol.Result(id, s.listResult(map[string]any{"prompts": h.catalog().Prompts})))
		case "prompts/get":
			go h.getPrompt(s, id, params)
		case "completion/complete":
			go h.complete(s, id, params)
		case "tasks/get", "tasks/result", "tasks/cancel", "tasks/update":
			go h.taskRequest(s, id, method, params)
		case "tasks/list":
			go h.listTasks(s, id)
		default:
			s.send(protocol.Error(id, protocol.MethodNotFound, "method not found: "+method))
		}
	case protocol.KindNotification:
		switch method {
		case ContextMethod:
			s.setContext(params)
			h.changedSoon()
		case "notifications/cancelled":
			if rid, ok := params["requestId"]; ok && !h.unlisten(s, rid) {
				h.cancel(s.ID, rid, params["reason"])
			}
		case "notifications/initialized":
			s.initialized.Store(true)
		}
	case protocol.KindResponse:
		key, _ := id.(string)
		s.mu.Lock()
		u, ok := s.upstream[key]
		delete(s.upstream, key)
		s.mu.Unlock()
		if ok && u.reply != nil {
			u.reply <- msg
		} else if ok {
			reply := map[string]any{}
			for k, v := range msg {
				reply[k] = v
			}
			reply["id"] = u.childID
			u.server.answer(u.gen, reply)
		}
	default:
		if id, ok := msg["id"]; ok {
			s.send(protocol.Error(id, protocol.InvalidRequest, "invalid request"))
		}
	}
}

func (h *Hub) callTool(s *Session, id any, params map[string]any) {
	name, _ := params["name"].(string)
	if name == "" {
		s.send(protocol.Error(id, protocol.InvalidParams, "tools/call needs a tool name"))
		return
	}
	if h.catalog().Internal[name] {
		args, _ := params["arguments"].(map[string]any)
		h.callHistory(s, id, name, args)
		return
	}
	route, ok := h.catalog().Routes[name]
	if !ok {
		// A server may still be reporting its tools.
		h.waitCatalog(h.opts.PrimeWait)
		route, ok = h.catalog().Routes[name]
	}
	c := h.catalog()
	if ok && c.AppOnly[name] && !s.apps.Load() {
		s.send(protocol.Error(id, protocol.InvalidParams, fmt.Sprintf("%s can only be called by its MCP App", name)))
		return
	}
	if !ok && s.apps.Load() {
		// An MCP App calls tools by its server's own names.
		switch found := c.Originals[name]; len(found) {
		case 0:
		case 1:
			route, ok = found[0], true
		default:
			servers := make([]string, len(found))
			for i, f := range found {
				servers[i] = f.server
			}
			s.send(protocol.Error(id, protocol.InvalidParams,
				fmt.Sprintf("several servers have a tool named %q (%s); call it by its name in %s", name, strings.Join(servers, ", "), h.opts.appName())))
			return
		}
	}
	if !ok {
		// A server that couldn't start can't list its tools: try it now,
		// and say why if it still can't.
		for _, srv := range h.serverList() {
			if srv.Info() != nil || !srv.Enabled() || !strings.HasPrefix(name, Sanitize(srv.Name)+"_") {
				continue
			}
			if why := srv.snapshot().LastError; why != "" && !srv.worthRetrying() {
				s.send(protocol.ToolError(id, fmt.Sprintf("%s isn't available: %s", srv.Name, why)))
				return
			}
			if err := srv.ensureRunning(); err != nil {
				s.send(protocol.ToolError(id, fmt.Sprintf("%s isn't available: %v", srv.Name, err)))
				return
			}
			h.rebuildCatalog()
			if route, ok = h.catalog().Routes[name]; ok {
				break
			}
		}
	}
	if !ok {
		s.send(protocol.Error(id, protocol.InvalidParams, fmt.Sprintf("unknown tool %q; list the tools again", name)))
		return
	}
	server := h.server(route.server)
	if server == nil {
		s.send(protocol.ToolError(id, route.server+" was removed from "+h.opts.appName()))
		return
	}
	if err := server.forSession(s).call(s, id, route.tool, params); err != nil {
		s.send(protocol.ToolError(id, err.Error()))
	}
}
