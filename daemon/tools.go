package daemon

import (
	"fmt"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// A server's tools as agents see them, and refreshing them: for a UI's
// tool list and its Refresh Tools button.

// toolsOf picks one server's tools out of a catalog.
func toolsOf(c *Catalog, name string) []protocol.ToolInfo {
	out := []protocol.ToolInfo{}
	for _, raw := range c.Tools {
		def, _ := raw.(map[string]any)
		exposed, _ := def["name"].(string)
		route, ok := c.Routes[exposed]
		if !ok || route.server != name {
			continue
		}
		t := protocol.ToolInfo{Name: exposed, Tool: route.tool}
		t.Title, _ = def["title"].(string)
		t.Description, _ = def["description"].(string)
		out = append(out, t)
	}
	return out
}

// refresh asks the server for its lists again: a running one is
// re-listed, a stopped one is started (or connected), which lists them
// afresh and updates the cache.
func (s *Server) refresh() error {
	s.mu.Lock()
	gen, running := s.live, s.phase == phaseRunning
	s.mu.Unlock()
	if running && gen != 0 {
		s.refreshTools(gen)
		s.refreshExtras(gen, "resources")
		s.refreshExtras(gen, "prompts")
		return nil
	}
	s.mu.Lock()
	s.crashes, s.primeFailed = 0, false
	s.mu.Unlock()
	return s.ensureRunning()
}

func (h *Hub) serverTools(name string, refresh bool) (any, error) {
	srv := h.server(name)
	if srv == nil {
		return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: fmt.Sprintf("there's no server named %s", name)}
	}
	if refresh {
		if err := srv.refresh(); err != nil {
			return nil, err
		}
		h.rebuildCatalog()
	} else if srv.Info() == nil {
		return nil, fmt.Errorf("%s's tools aren't known yet; refresh it to start it and list them", name)
	}
	return protocol.ServerTools{Server: name, Tools: toolsOf(h.catalog(), name), Cached: !refresh}, nil
}

func (h *Hub) refreshServers(names []string, all bool) (any, error) {
	if all {
		names = nil
		for _, s := range h.serverList() {
			if s.Enabled() {
				names = append(names, s.Name)
			}
		}
	}
	if len(names) == 0 {
		return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "name servers to refresh, or say all"}
	}
	out := protocol.ServersRefreshed{Results: []protocol.ServerRefreshed{}}
	for _, n := range names {
		r := protocol.ServerRefreshed{Name: n, Status: "refreshed"}
		srv := h.server(n)
		switch {
		case srv == nil:
			r.Status, r.Error = "failed", "there's no server named "+n
		default:
			if err := srv.refresh(); err != nil {
				r.Status, r.Error = "failed", err.Error()
			}
		}
		out.Results = append(out.Results, r)
	}
	h.rebuildCatalog()
	c := h.catalog()
	for i := range out.Results {
		out.Results[i].Tools = len(toolsOf(c, out.Results[i].Name))
	}
	return out, nil
}

// OfflineTools is a server's tools from the cache, named as agents would
// see them, for when the hub isn't running.
func OfflineTools(cfg *config.Config, l config.Layout, name string) (protocol.ServerTools, error) {
	var sources []catalogSource
	found := false
	for _, s := range cfg.Servers {
		ls := launchOf(s)
		e := loadValidCache(l.CacheDir, s.Name, fingerprint(s, ls.cwd, ls.pathEnv))
		if s.Name == name {
			found = true
			if e == nil {
				return protocol.ServerTools{}, fmt.Errorf("%s's tools aren't known yet; start the hub and refresh it", name)
			}
		}
		if e != nil && s.Enabled {
			sources = append(sources, catalogSource{name: s.Name, entry: e, bare: s.Unprefixed})
		}
	}
	if !found {
		return protocol.ServerTools{}, fmt.Errorf("there's no server named %s", name)
	}
	c := buildCatalog(sources, nil, func(string) bool { return false }, "")
	return protocol.ServerTools{Server: name, Tools: toolsOf(c, name), Cached: true}, nil
}
