package daemon

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/adrum/mcp-hub/protocol"
)

// Resources, prompts and completions pass through the hub. Prompts are
// renamed like tools (server_prompt). Resource URIs keep their own names,
// because servers hand them out in tool results too; the hub routes a URI
// to the server that listed it, or whose template or scheme matches it.
// Skill files (skill://) stay with the skills extension.

// resourceRoute is how a URI finds its server.
type resourceRoutes struct {
	exact     map[string]string
	templates []templateRoute
	schemes   map[string]string
}

type templateRoute struct {
	re     *regexp.Regexp
	server string
	// template is the URI template as the server listed it.
	template string
}

// isSkillURI: skill files belong to the skills extension, not here.
func isSkillURI(uri string) bool { return strings.HasPrefix(uri, "skill://") }

func scheme(uri string) string {
	if i := strings.Index(uri, ":"); i > 0 {
		return uri[:i]
	}
	return ""
}

// templateRegexp turns an RFC 6570 URI template into a pattern that
// matches the URIs it expands to: {var} is one path segment, and the
// operators ({+var}, {#var}, {/var}, {?q}, ...) match the rest.
func templateRegexp(t string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for t != "" {
		i := strings.Index(t, "{")
		if i < 0 {
			b.WriteString(regexp.QuoteMeta(t))
			break
		}
		b.WriteString(regexp.QuoteMeta(t[:i]))
		j := strings.Index(t[i:], "}")
		if j < 0 {
			b.WriteString(regexp.QuoteMeta(t[i:]))
			break
		}
		expr := t[i+1 : i+j]
		switch {
		case expr == "":
		case strings.ContainsAny(expr[:1], "+#/;?&."):
			b.WriteString(".*")
		default:
			b.WriteString("[^/?#]*")
		}
		t = t[i+j+1:]
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil
	}
	return re
}

func buildResourceRoutes(sources []catalogSource) (resourceRoutes, []any, []any) {
	r := resourceRoutes{exact: map[string]string{}, schemes: map[string]string{}}
	resources, templates := []any{}, []any{}
	schemeOwners := map[string]map[string]bool{}
	own := func(uri, server string) {
		sc := scheme(uri)
		if sc == "" {
			return
		}
		if schemeOwners[sc] == nil {
			schemeOwners[sc] = map[string]bool{}
		}
		schemeOwners[sc][server] = true
	}
	for _, s := range sources {
		for _, raw := range s.entry.Resources {
			m, ok := raw.(map[string]any)
			uri, _ := m["uri"].(string)
			if !ok || uri == "" || isSkillURI(uri) {
				continue
			}
			if owner, taken := r.exact[uri]; taken {
				logf("mcp-hub: %s and %s both list %s; it goes to %s", owner, s.name, uri, owner)
				continue
			}
			r.exact[uri] = s.name
			own(uri, s.name)
			resources = append(resources, m)
		}
		for _, raw := range s.entry.ResourceTemplates {
			m, ok := raw.(map[string]any)
			t, _ := m["uriTemplate"].(string)
			if !ok || t == "" || isSkillURI(t) {
				continue
			}
			if re := templateRegexp(t); re != nil {
				r.templates = append(r.templates, templateRoute{re, s.name, t})
			}
			own(t, s.name)
			templates = append(templates, m)
		}
	}
	for sc, owners := range schemeOwners {
		if len(owners) == 1 {
			for name := range owners {
				r.schemes[sc] = name
			}
		}
	}
	// Longer templates are more specific.
	sort.SliceStable(r.templates, func(a, b int) bool { return len(r.templates[a].template) > len(r.templates[b].template) })
	return r, resources, templates
}

// serverFor is the server behind a resource URI, or "".
func (r resourceRoutes) serverFor(uri string) string {
	if s, ok := r.exact[uri]; ok {
		return s
	}
	for _, t := range r.templates {
		if t.re.MatchString(uri) {
			return t.server
		}
	}
	return r.schemes[scheme(uri)]
}

// serverForTemplate is the server that listed a URI template, or "".
func (r resourceRoutes) serverForTemplate(t string) string {
	for _, tr := range r.templates {
		if tr.template == t {
			return tr.server
		}
	}
	return ""
}

// buildPrompts renames prompts the way tools are named.
func buildPrompts(sources []catalogSource) ([]any, map[string]toolPair) {
	var pairs []toolPair
	var defs []map[string]any
	for _, s := range sources {
		for _, raw := range s.entry.Prompts {
			m, ok := raw.(map[string]any)
			name, _ := m["name"].(string)
			if !ok || name == "" {
				continue
			}
			pairs = append(pairs, toolPair{s.name, name, s.bare})
			defs = append(defs, m)
		}
	}
	exposed := assignNames(pairs)
	out := make([]any, 0, len(defs))
	routes := map[string]toolPair{}
	for i, def := range defs {
		cp := make(map[string]any, len(def))
		for k, v := range def {
			cp[k] = v
		}
		cp["name"] = exposed[i]
		out = append(out, cp)
		routes[exposed[i]] = pairs[i]
	}
	return out, routes
}

// MARK: session methods

type resourceKey struct{ server, uri string }

// broadcast sends a list change to every session: an initialized one
// directly, a modern one on the listen streams that asked for it.
func (h *Hub) broadcast(method string) {
	msg := protocol.Notification(method, map[string]any{})
	for _, s := range h.sessions() {
		switch {
		case s.modern.Load():
			s.notifyListeners(method)
		case s.initialized.Load():
			s.send(msg)
		}
	}
}

// relay sends one request to a server for a session and answers it with
// the server's reply, errors and all.
func (h *Hub) relay(s *Session, id any, server, method string, params map[string]any) {
	srv := h.server(server)
	if srv == nil || !srv.Enabled() {
		s.send(protocol.Error(id, protocol.InvalidParams, server+" isn't in "+h.opts.appName()+" any more"))
		return
	}
	r, err := srv.forSession(s).requestFor(s.ID, method, params)
	if err != nil {
		s.send(protocol.Error(id, err.Code, err.Message))
		return
	}
	s.send(protocol.Result(id, r))
}

func copyParams(params map[string]any) map[string]any {
	p := make(map[string]any, len(params))
	for k, v := range params {
		p[k] = v
	}
	return p
}

// resourceNotFound is -32002 before 2026-07-28, -32602 from it.
func resourceNotFound(s *Session, uri string) *protocol.RPCError {
	code := -32002
	if s.modern.Load() {
		code = protocol.InvalidParams
	}
	return &protocol.RPCError{Code: code, Message: "Resource not found: " + uri}
}

// readResource: a URI no skill owns goes to the server that lists it.
func (h *Hub) readResource(s *Session, id any, params map[string]any) {
	uri := uriParam(params)
	server := h.catalog().resources.serverFor(uri)
	if server == "" {
		e := resourceNotFound(s, uri)
		s.send(protocol.Error(id, e.Code, e.Message))
		return
	}
	h.forwardTo(s, id, server, "resources/read", copyParams(params))
}

// forwardTo sends a session's request to a server the way tool calls go,
// so the server can ask the session things meanwhile (or answer
// input_required).
func (h *Hub) forwardTo(s *Session, id any, server, method string, params map[string]any) {
	srv := h.server(server)
	if srv == nil || !srv.Enabled() {
		s.send(protocol.Error(id, protocol.InvalidParams, server+" isn't in "+h.opts.appName()+" any more"))
		return
	}
	if err := srv.forSession(s).forward(s, id, method, params); err != nil {
		s.send(protocol.Error(id, protocol.InternalError, err.Error()))
	}
}

func (h *Hub) getPrompt(s *Session, id any, params map[string]any) {
	name, _ := params["name"].(string)
	route, ok := h.catalog().PromptRoutes[name]
	if !ok {
		s.send(protocol.Error(id, protocol.InvalidParams, fmt.Sprintf("unknown prompt %q; list the prompts again", name)))
		return
	}
	p := copyParams(params)
	p["name"] = route.tool
	h.forwardTo(s, id, route.server, "prompts/get", p)
}

// complete routes completion/complete by its ref: a prompt by its hub
// name, a resource template by the server that listed it.
func (h *Hub) complete(s *Session, id any, params map[string]any) {
	ref, _ := params["ref"].(map[string]any)
	kind, _ := ref["type"].(string)
	c := h.catalog()
	none := map[string]any{"completion": map[string]any{"values": []any{}, "hasMore": false}}
	server := ""
	p := copyParams(params)
	switch kind {
	case "ref/prompt":
		name, _ := ref["name"].(string)
		if route, ok := c.PromptRoutes[name]; ok {
			server = route.server
			r := copyParams(ref)
			r["name"] = route.tool
			p["ref"] = r
		}
	case "ref/resource":
		uri, _ := ref["uri"].(string)
		if server = c.resources.serverForTemplate(uri); server == "" {
			server = c.resources.serverFor(uri)
		}
	}
	srv := h.server(server)
	if srv == nil {
		s.send(protocol.Result(id, none))
		return
	}
	if info := srv.Info(); info == nil || info.capability("completions") == nil {
		s.send(protocol.Result(id, none))
		return
	}
	h.relay(s, id, server, "completion/complete", p)
}

func (h *Hub) subscribe(s *Session, id any, params map[string]any, on bool) {
	var err *protocol.RPCError
	if on {
		err = h.addSub(s, uriParam(params))
	} else {
		err = h.removeSub(s, uriParam(params))
	}
	if err != nil {
		s.send(protocol.Error(id, err.Code, err.Message))
		return
	}
	s.send(protocol.Result(id, map[string]any{}))
}

func (h *Hub) addSub(s *Session, uri string) *protocol.RPCError    { return h.setSub(s, uri, true) }
func (h *Hub) removeSub(s *Session, uri string) *protocol.RPCError { return h.setSub(s, uri, false) }

// setSub adds or removes a session's subscription to uri. The server
// hears about the first subscriber and the last to leave: an older server
// by resources/subscribe, a modern one by its listen stream reopening.
func (h *Hub) setSub(s *Session, uri string, on bool) *protocol.RPCError {
	server := h.catalog().resources.serverFor(uri)
	if server == "" {
		return resourceNotFound(s, uri)
	}
	key := resourceKey{server, uri}
	h.resMu.Lock()
	subs := h.resSubs[key]
	before := len(subs)
	if on {
		if subs == nil {
			subs = map[int64]bool{}
			h.resSubs[key] = subs
		}
		subs[s.ID] = true
	} else {
		delete(subs, s.ID)
		if len(subs) == 0 {
			delete(h.resSubs, key)
		}
	}
	after := len(h.resSubs[key])
	h.resMu.Unlock()
	if (on && before == 0 && after > 0) || (!on && before > 0 && after == 0) {
		srv := h.server(server)
		switch {
		case srv == nil:
		case srv.modern.Load():
			srv.relisten()
		case supportsSubscribe(srv):
			method := "resources/unsubscribe"
			if on {
				method = "resources/subscribe"
			}
			if _, err := srv.requestFor(s.ID, method, map[string]any{"uri": uri}); err != nil {
				return err
			}
		}
	}
	return nil
}

func supportsSubscribe(srv *Server) bool {
	info := srv.Info()
	if info == nil {
		return false
	}
	sub, _ := info.capability("resources")["subscribe"].(bool)
	return sub
}

// dropSubscriptions: a session left; unsubscribe what only it wanted.
func (h *Hub) dropSubscriptions(session int64) {
	var gone []resourceKey
	h.resMu.Lock()
	for key, subs := range h.resSubs {
		if subs[session] {
			delete(subs, session)
			if len(subs) == 0 {
				delete(h.resSubs, key)
				gone = append(gone, key)
			}
		}
	}
	h.resMu.Unlock()
	for _, key := range gone {
		go func() {
			srv := h.server(key.server)
			if srv != nil && srv.modern.Load() {
				srv.relisten()
				return
			}
			if srv == nil || !supportsSubscribe(srv) {
				return
			}
			srv.mu.Lock()
			gen, running := srv.live, srv.phase == phaseRunning
			srv.mu.Unlock()
			if running && gen != 0 {
				srv.request(gen, "resources/unsubscribe", map[string]any{"uri": key.uri}, readTimeout)
			}
		}()
	}
}

// resubscribe: a server (re)started; subscribe it again to what sessions
// still want.
func (h *Hub) resubscribe(srv *Server, gen uint64) {
	if !supportsSubscribe(srv) {
		return
	}
	var uris []string
	h.resMu.Lock()
	for key, subs := range h.resSubs {
		if key.server == srv.Name && len(subs) > 0 {
			uris = append(uris, key.uri)
		}
	}
	h.resMu.Unlock()
	if len(uris) == 0 {
		return
	}
	go func() {
		for _, uri := range uris {
			if _, err := srv.request(gen, "resources/subscribe", map[string]any{"uri": uri}, readTimeout); err != nil {
				logf("[%s] couldn't subscribe again to %s: %s", srv.Name, uri, err.Message)
			}
		}
	}()
}

// resourceUpdated passes a server's update to the sessions subscribed.
func (h *Hub) resourceUpdated(server, uri string, msg map[string]any) {
	h.resMu.Lock()
	var ids []int64
	for id := range h.resSubs[resourceKey{server, uri}] {
		ids = append(ids, id)
	}
	h.resMu.Unlock()
	params := protocol.Params(msg)
	for _, id := range ids {
		s := h.session(id)
		switch {
		case s == nil:
		case s.modern.Load():
			s.resourceUpdated(uri, params)
		default:
			s.send(msg)
		}
	}
}
