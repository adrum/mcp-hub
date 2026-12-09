package daemon

import (
	"fmt"
	"strings"

	"github.com/austindrummond/mcp-hub/protocol"
)

// The Skills over MCP (SEP-2640) methods a session can call, answered as
// Reusser's ai-hub gateway answers them: skills/list, skills/get,
// resources/read and resources/directory/read.
//
// skills/list and skills/get come from the catalog, so neither starts a
// server; reading a server's file or a dynamic folder starts it (lazily, as
// a tool call would) and asks it under the hub's own request id. Unknown
// or turned-off skills and files answer -32602; a server that can't
// answer, -32603.

func invalidParams(msg string) *protocol.RPCError {
	return &protocol.RPCError{Code: protocol.InvalidParams, Message: msg}
}

// located is a server's skill a hub URI belongs to.
type located struct {
	server   *Server
	slug     string
	entry    map[string]any // in the server's own URIs
	upstream string         // the server's URI for what was asked
	dirRead  bool
}

// locate finds the server skill behind a skill://{slug}.connector/... URI
// whose entry satisfies match.
func (h *Hub) locate(uri string, match func(map[string]any, string) bool) *located {
	slug, upstream, ok := parseServerURI(uri)
	if !ok {
		return nil
	}
	c := h.catalog()
	if _, ok := c.Slugs[slug]; !ok {
		h.waitCatalog(h.opts.PrimeWait)
		c = h.catalog()
	}
	name, ok := c.Slugs[slug]
	if !ok {
		return nil
	}
	server := h.server(name)
	if server == nil || !server.Enabled() {
		return nil
	}
	info := server.Info()
	if info == nil {
		return nil
	}
	for _, raw := range info.Skills {
		e, ok := raw.(map[string]any)
		if !ok || !match(e, upstream) {
			continue
		}
		if h.skillDisabled(ServerSkillID(name, skillName(e))) {
			return nil
		}
		return &located{server: server, slug: slug, entry: e, upstream: upstream, dirRead: info.DirectoryRead()}
	}
	return nil
}

// localSkill is a served (not turned off) local skill.
func (h *Hub) localSkill(name string) *LocalSkill {
	s := h.localSkills().Skills[name]
	if s == nil || !h.localServed(s) {
		return nil
	}
	return s
}

func complete(v map[string]any) map[string]any {
	v = withCacheHints(v)
	v["resultType"] = "complete"
	return v
}

func uriParam(params map[string]any) string {
	s, _ := params["uri"].(string)
	return s
}

func (h *Hub) skillsList(params map[string]any) (map[string]any, *protocol.RPCError) {
	h.waitCatalog(h.opts.PrimeWait)
	return complete(paginate(h.catalog().Skills, "skills", params)), nil
}

func (h *Hub) skillsGet(params map[string]any) (map[string]any, *protocol.RPCError) {
	uri := uriParam(params)
	var skill map[string]any
	if _, _, ok := parseServerURI(uri); ok {
		if l := h.locate(uri, func(e map[string]any, up string) bool { return e["uri"] == up }); l != nil {
			skill = servedSkill(l.slug, l.server.Name, l.entry)
		}
	} else if name, path, ok := parseHubURI(uri); ok && path == "SKILL.md" {
		if s := h.localSkill(name); s != nil {
			skill = s.entry()
		}
	}
	if skill == nil {
		label := uri
		if label == "" {
			label = "that URI"
		}
		return nil, invalidParams("No skill is served at " + label)
	}
	return complete(map[string]any{"skill": skill}), nil
}

func notFound(params map[string]any) *protocol.RPCError {
	return invalidParams(fmt.Sprintf("Resource [%s] not found.", uriParam(params)))
}

// unavailable: a server error that means "no such resource" reads as not
// found (nil); anything else is the server failing to answer.
func unavailable(server *Server, e *protocol.RPCError) *protocol.RPCError {
	if e.Code == protocol.InvalidParams || e.Code == -32002 {
		return nil
	}
	return internalErr(fmt.Sprintf("%s could not send this skill file: %s", server.Name, e.Message))
}

func (h *Hub) resourcesRead(s *Session, params map[string]any) (map[string]any, *protocol.RPCError) {
	uri := uriParam(params)
	if _, _, ok := parseServerURI(uri); ok {
		l := h.locate(uri, skillCovers)
		if l == nil {
			return nil, notFound(params)
		}
		r, err := l.server.requestFor(s.ID, "resources/read", map[string]any{"uri": l.upstream})
		if err != nil {
			if f := unavailable(l.server, err); f != nil {
				return nil, f
			}
			return nil, notFound(params)
		}
		contents, ok := r["contents"].([]any)
		if !ok {
			return nil, notFound(params)
		}
		// The bytes pass through untouched, so they still match the digest
		// the server listed; only their URI moves under the server's prefix.
		out := []any{}
		for _, c := range contents {
			m, ok := c.(map[string]any)
			if !ok {
				continue
			}
			cp := map[string]any{}
			for k, v := range m {
				cp[k] = v
			}
			mapped := uri
			if u, ok := m["uri"].(string); ok {
				if hu := toHub(l.slug, u); hu != "" {
					mapped = hu
				}
			}
			cp["uri"] = mapped
			out = append(out, cp)
		}
		return withCacheHints(map[string]any{"contents": out}), nil
	}
	name, path, ok := parseHubURI(uri)
	if !ok || path == "" {
		return nil, notFound(params)
	}
	skill := h.localSkill(name)
	if skill == nil {
		return nil, notFound(params)
	}
	fileURI, mime, b, ok := skill.read(path)
	if !ok {
		return nil, notFound(params)
	}
	return withCacheHints(map[string]any{"contents": []any{fileContent(fileURI, mime, b)}}), nil
}

func (h *Hub) directoryRead(s *Session, params map[string]any) (map[string]any, *protocol.RPCError) {
	uri := uriParam(params)
	var children []any
	if _, _, ok := parseServerURI(uri); ok {
		var err *protocol.RPCError
		children, err = h.serverDirectory(s, strings.TrimRight(uri, "/"))
		if err != nil {
			return nil, err
		}
	} else if name, path, ok := parseHubURI(uri); ok {
		if skill := h.localSkill(name); skill != nil {
			children = skill.children(path)
		}
	}
	if len(children) == 0 {
		label := uri
		if label == "" {
			label = "That URI"
		}
		return nil, invalidParams(label + " is not a directory resource")
	}
	return complete(paginate(children, "resources", params)), nil
}

// serverDirectory is a folder in a server's skill: from its file list, or
// for a dynamic skill asked of the server when it offers directory reads.
func (h *Hub) serverDirectory(s *Session, uri string) ([]any, *protocol.RPCError) {
	l := h.locate(uri, skillInFolder)
	if l == nil {
		return nil, nil
	}
	skillURI, _ := l.entry["uri"].(string)
	folder := directoryOf(skillURI)
	if resources, ok := l.entry["resources"].([]any); ok {
		var files []fileType
		for _, r := range resources {
			m, _ := r.(map[string]any)
			u, _ := m["uri"].(string)
			if p, ok := strings.CutPrefix(u, folder+"/"); ok {
				files = append(files, fileType{p, mimeFor(p)})
			}
		}
		root := toHub(l.slug, folder)
		if root == "" {
			return nil, nil
		}
		rel := ""
		if l.upstream != folder {
			rel = l.upstream[len(folder)+1:]
		}
		return dirChildren(files, root, rel), nil
	}
	if !l.dirRead {
		return nil, nil
	}
	listed, err := l.server.pagesFor(s.ID, "resources/directory/read", "resources", map[string]any{"uri": l.upstream})
	if err != nil {
		if f := unavailable(l.server, err); f != nil {
			return nil, f
		}
		return nil, nil
	}
	out := []any{}
	for _, c := range listed {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		u, _ := m["uri"].(string)
		hu := toHub(l.slug, u)
		if hu == "" {
			continue
		}
		cp := map[string]any{}
		for k, v := range m {
			cp[k] = v
		}
		cp["uri"] = hu
		out = append(out, cp)
	}
	return out, nil
}
