package daemon

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// Reading any skill the hub serves, by its URI as skills --json lists it
// (or a server's skill by server and name): a server's SKILL.md comes from
// that server, through the hub, and the files beside it from its listing.

// hubRequest is a request the hub makes for itself (not for a session),
// starting the server if needed.
func (s *Server) hubRequest(method string, params map[string]any) (map[string]any, *protocol.RPCError) {
	if err := s.ensureRunning(); err != nil {
		return nil, internalErr(err.Error())
	}
	s.mu.Lock()
	gen := s.live
	s.mu.Unlock()
	r, err := s.request(gen, method, params, readTimeout)
	s.touch()
	return r, err
}

func textOf(r map[string]any) (string, bool) {
	contents, _ := r["contents"].([]any)
	for _, c := range contents {
		m, _ := c.(map[string]any)
		if t, ok := m["text"].(string); ok {
			return t, true
		}
	}
	return "", false
}

// readSkill reads a served skill's SKILL.md and lists its other files.
func (h *Hub) readSkill(uri, server, name string) (any, error) {
	if uri == "" {
		if server == "" || name == "" {
			return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "give a skill's URI, or its server and name"}
		}
		for _, sk := range h.skillsReport().Skills {
			if sk.Source == "server" && sk.Server == server && sk.Name == name {
				uri = sk.URI
			}
		}
		if uri == "" {
			return nil, fmt.Errorf("%s serves no skill named %s", server, name)
		}
	}
	const limit = 1 << 20
	out := protocol.SkillFile{URI: uri, Files: []string{}}
	if _, _, ok := parseServerURI(uri); ok {
		l := h.locate(uri, skillCovers)
		if l == nil {
			return nil, fmt.Errorf("no skill the hub serves at %s", uri)
		}
		entryURI, _ := l.entry["uri"].(string)
		r, err := l.server.hubRequest("resources/read", map[string]any{"uri": entryURI})
		if err != nil {
			return nil, fmt.Errorf("%s couldn't send the skill: %s", l.server.Name, err.Message)
		}
		text, ok := textOf(r)
		if !ok {
			return nil, fmt.Errorf("%s sent no text for %s", l.server.Name, entryURI)
		}
		out.Name, out.Server, out.Content = skillName(l.entry), l.server.Name, text
		dir := directoryOf(entryURI) + "/"
		if list, ok := l.entry["resources"].([]any); ok {
			for _, x := range list {
				m, _ := x.(map[string]any)
				u, _ := m["uri"].(string)
				if rel, ok := strings.CutPrefix(u, dir); ok && rel != "SKILL.md" {
					out.Files = append(out.Files, rel)
				}
			}
		}
	} else if skillName, _, ok := parseHubURI(uri); ok {
		s := h.localSkill(skillName)
		if s == nil {
			return nil, fmt.Errorf("no skill the hub serves at %s", uri)
		}
		_, _, b, ok := s.read("SKILL.md")
		if !ok {
			return nil, fmt.Errorf("can't read %s's SKILL.md", s.Name)
		}
		out.Name, out.Path, out.Content = s.Name, config.Tilde(s.Dir), string(b)
		for _, f := range s.Files {
			if f.Path != "SKILL.md" {
				out.Files = append(out.Files, filepath.ToSlash(f.Path))
			}
		}
	} else {
		return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: fmt.Sprintf("%q isn't a skill URI", uri)}
	}
	if len(out.Content) > limit {
		out.Content, out.Truncated = out.Content[:limit], true
	}
	return out, nil
}
