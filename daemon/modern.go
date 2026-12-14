package daemon

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adrum/mcp-hub/protocol"
)

// MCP 2026-07-28 is stateless: no initialize handshake, every request
// carries its protocol version, client capabilities and client info in
// _meta, server/discover says what a server supports, change
// notifications flow on a subscriptions/listen stream, and a server that
// needs input answers with an input_required result the client retries
// (multi round-trip requests) instead of sending requests of its own.
//
// The hub bridges the eras both ways. To servers (this file): it probes
// with server/discover and falls back to initialize, stamps _meta on what
// it sends a modern server, listens for its notifications, and answers a
// modern server's input_required for a session on an older version by
// asking the session and retrying. To sessions: see sessions2026.go.

const (
	ModernVersion   = "2026-07-28"
	metaVersion     = "io.modelcontextprotocol/protocolVersion"
	metaClientCaps  = "io.modelcontextprotocol/clientCapabilities"
	metaClientInfo  = "io.modelcontextprotocol/clientInfo"
	metaServerInfo  = "io.modelcontextprotocol/serverInfo"
	metaSubID       = "io.modelcontextprotocol/subscriptionId"
	errUnsupportedV = -32022
	// probeTimeout: a server that relays to a remote service can take a
	// while to answer the first request; a legacy one usually refuses
	// server/discover at once.
	defaultProbeTimeout = 15 * time.Second
)

// clientCapabilities is what the hub declares to this server: an instance
// also has roots (its folder).
func (s *Server) clientCapabilities() map[string]any {
	c := hubClientCapabilities()
	if s.root != "" {
		c["roots"] = map[string]any{}
	}
	return c
}

// probeTimeout is how long server/discover may take
// (MCP_HUB_PROBE_TIMEOUT_MS overrides it, for tests).
var probeTimeout = func() time.Duration {
	if ms, err := strconv.Atoi(os.Getenv("MCP_HUB_PROBE_TIMEOUT_MS")); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return defaultProbeTimeout
}()

// hubClientCapabilities is what the hub declares to servers, either era.
func hubClientCapabilities() map[string]any {
	return map[string]any{
		"sampling": map[string]any{}, "elicitation": map[string]any{},
		"extensions": map[string]any{AppsExtension: appsCapability()},
	}
}

func (s *Server) clientInfo() map[string]any {
	return map[string]any{"name": s.hub.opts.ServerName, "version": s.hub.opts.Version}
}

// TasksExtension is the 2026-07-28 form of Tasks.
const TasksExtension = "io.modelcontextprotocol/tasks"

// stampFor is stamp for a session's request: the tasks extension is
// declared only for a session that declared it, since a server answers
// with a task only when asked that way.
func (s *Server) stampFor(params map[string]any, tasks bool) map[string]any {
	p := s.stamp(params)
	if tasks {
		meta := p["_meta"].(map[string]any)
		caps := hubClientCapabilities()
		caps["extensions"].(map[string]any)[TasksExtension] = map[string]any{}
		meta[metaClientCaps] = caps
	}
	return p
}

// stamp adds the per-request _meta a modern server needs.
func (s *Server) stamp(params map[string]any) map[string]any {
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
	meta[metaVersion] = ModernVersion
	meta[metaClientCaps] = hubClientCapabilities()
	meta[metaClientInfo] = s.clientInfo()
	p["_meta"] = meta
	return p
}

// knownLegacy: the last time it ran (cached) it spoke an older version, or
// it died when probed; such servers start with initialize straight away.
func (s *Server) knownLegacy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probeKilled {
		return true
	}
	return s.info != nil && s.info.ProtocolVersion != "" && s.info.ProtocolVersion != ModernVersion
}

var errProbeExit = errors.New("it exited when asked server/discover; it starts with initialize from now on")

// worthRetrying: starting the server again could help, because it never
// started or it only died when probed (it starts with initialize now).
func (s *Server) worthRetrying() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastError == "" || (s.probeKilled && s.crashes <= 2)
}

// probe asks server/discover. It returns the result when the server is
// modern, nil when it's legacy (any other error, or no answer), and an
// error when it can't be used (it exited, or speaks only versions the hub
// doesn't).
//
// When the server doesn't answer in time, late gives its answer if one
// has come since (nil otherwise): a modern server that was only slow has
// then taken server/discover as its start, and refuses the initialize the
// hub falls back to.
func (s *Server) probe(gen uint64) (d map[string]any, late func() map[string]any, err error) {
	ch := make(chan rpcResult, 1)
	s.mu.Lock()
	if s.live != gen {
		s.mu.Unlock()
		return nil, nil, errors.New(s.Name + " isn't running")
	}
	id := s.nextID
	s.nextID++
	s.pending[id] = &pending{internal: ch}
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}
	if err := s.send(gen, protocol.Request(id, "server/discover", s.stamp(map[string]any{}))); err != nil {
		forget()
		return nil, nil, err
	}
	modern := func(r rpcResult) (map[string]any, error) {
		if r.err != nil {
			if r.err.Code == errUnsupportedV {
				return nil, fmt.Errorf("it speaks only MCP versions %s doesn't (%s)", s.hub.opts.appName(), r.err.Message)
			}
			return nil, nil
		}
		versions, _ := r.result["supportedVersions"].([]any)
		if !slices.Contains(versions, any(ModernVersion)) {
			return nil, nil
		}
		return r.result, nil
	}
	t := time.NewTimer(probeTimeout)
	defer t.Stop()
	select {
	case r := <-ch:
		s.mu.Lock()
		died := s.live != gen
		if died {
			s.probeKilled = true
		}
		s.mu.Unlock()
		if died {
			return nil, nil, errProbeExit
		}
		d, err := modern(r)
		return d, nil, err
	case <-t.C:
	}
	s.mu.Lock()
	died := s.live != gen
	if died {
		s.probeKilled = true
	}
	s.mu.Unlock()
	if died {
		forget()
		return nil, nil, errProbeExit
	}
	logf("[%s] didn't answer server/discover within %d s; trying initialize", s.Name, int(probeTimeout.Seconds()))
	late = func() map[string]any {
		defer forget()
		select {
		case r := <-ch:
			d, _ := modern(r)
			return d
		default:
			return nil
		}
	}
	return nil, late, nil
}

// initFromDiscover shapes a DiscoverResult like an initialize result, so
// the rest of the hub treats both eras alike.
func initFromDiscover(d map[string]any) map[string]any {
	init := map[string]any{"protocolVersion": ModernVersion, "capabilities": d["capabilities"]}
	if meta, ok := d["_meta"].(map[string]any); ok && meta[metaServerInfo] != nil {
		init["serverInfo"] = meta[metaServerInfo]
	}
	if ins, ok := d["instructions"].(string); ok {
		init["instructions"] = ins
	}
	return init
}

// MARK: subscriptions/listen

// listen opens (or reopens) the server's notification stream with what
// the hub wants: list changes it declared, and the resources sessions are
// subscribed to.
func (s *Server) listen(gen uint64) {
	info := s.Info()
	if info == nil || !s.modern.Load() {
		return
	}
	filter := map[string]any{}
	listChanged := func(cap string) bool {
		c := info.capability(cap)
		lc, _ := c["listChanged"].(bool)
		return lc
	}
	if listChanged("tools") {
		filter["toolsListChanged"] = true
	}
	if listChanged("prompts") {
		filter["promptsListChanged"] = true
	}
	if listChanged("resources") {
		filter["resourcesListChanged"] = true
	}
	if info.capability("resources") != nil {
		if uris := s.hub.subscribedURIs(s.Name); len(uris) > 0 {
			filter["resourceSubscriptions"] = uris
		}
	}
	s.mu.Lock()
	if s.live != gen {
		s.mu.Unlock()
		return
	}
	old := s.listenID
	s.listenID = 0
	if len(filter) > 0 {
		s.listenID = s.nextID
		s.nextID++
		s.pending[s.listenID] = &pending{listen: true}
	}
	id := s.listenID
	s.mu.Unlock()
	if old != 0 {
		s.mu.Lock()
		delete(s.pending, old)
		s.mu.Unlock()
		s.send(gen, protocol.Notification("notifications/cancelled", map[string]any{"requestId": old, "reason": "subscriptions changed"}))
	}
	if id != 0 {
		s.send(gen, protocol.Request(id, "subscriptions/listen", s.stamp(map[string]any{"notifications": filter})))
	}
}

// relisten: the resources sessions want changed.
func (s *Server) relisten() {
	s.mu.Lock()
	gen, running := s.live, s.phase == phaseRunning
	s.mu.Unlock()
	if running && gen != 0 {
		s.listen(gen)
	}
}

// MARK: input_required for older sessions

// mrtrMethods are the requests a server may answer with input_required.
var mrtrMethods = []string{"tools/call", "prompts/get", "resources/read"}

func inputRequired(msg map[string]any) (map[string]any, bool) {
	r, ok := msg["result"].(map[string]any)
	if !ok || r["resultType"] != "input_required" {
		return nil, false
	}
	return r, true
}

// fulfill answers a modern server's input_required for a session that
// can't: the hub puts each input request to the session as an ordinary
// request, then retries the original request with the answers.
func (s *Server) fulfill(sess *Session, p *pending, r map[string]any) {
	asks, _ := r["inputRequests"].(map[string]any)
	answers := map[string]any{}
	for key, raw := range asks {
		req, _ := raw.(map[string]any)
		method, _ := req["method"].(string)
		params, _ := req["params"].(map[string]any)
		if method == "roots/list" && s.root != "" {
			answers[key] = s.rootsResult()
			continue
		}
		res, err := sess.ask(method, params)
		if err != nil {
			sess.send(protocol.Error(p.origID, protocol.InternalError,
				fmt.Sprintf("%s needed input this client didn't give (%s): %s", s.Name, method, err.Message)))
			return
		}
		answers[key] = res
	}
	retry := map[string]any{}
	for k, v := range p.params {
		if k != "inputResponses" && k != "requestState" {
			retry[k] = v
		}
	}
	if len(answers) > 0 {
		retry["inputResponses"] = answers
	}
	if st, ok := r["requestState"]; ok {
		retry["requestState"] = st
	}
	if err := s.forward(sess, p.origID, p.method, retry); err != nil {
		sess.send(protocol.Error(p.origID, protocol.InternalError, err.Error()))
	}
}

// isModernMethod: methods a session on 2026-07-28 may send with no
// initialize first.
func isModernMethod(method string) bool {
	return strings.HasPrefix(method, "subscriptions/") || method == "server/discover"
}
