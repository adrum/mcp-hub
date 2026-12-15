package daemon

import (
	"encoding/json"
	"fmt"
	"github.com/adrum/mcp-hub/protocol"
	"sort"
	"strings"
)

// Catalog is the aggregated view the hub presents to every session: all
// enabled servers' tools under prefixed names, a route from each exposed
// name back to (server, tool), the servers' instructions merged into one
// text, and the skills: the hub's own, then each server's under its own URI
// prefix. Disabled skills are left out.
type Catalog struct {
	// Tools as sessions see them (renamed). ModelTools leaves out app-only
	// tools, for clients that don't render MCP Apps.
	Tools      []any
	ModelTools []any
	// AppOnly holds the exposed names of tools only an app may call.
	AppOnly map[string]bool
	// Originals maps a tool's own name to where it is, for an MCP App
	// calling it by that name.
	Originals map[string][]toolPair
	// built are the servers' entries the catalog was made from, so a
	// server that has learned its tools since shows as missing.
	built map[string]*Entry
	// Apps is true when a server offers MCP Apps.
	Apps bool
	// Tasks is true when a server runs tool calls as tasks (2025-11-25);
	// TasksExt when a modern server offers the 2026 tasks extension.
	Tasks    bool
	TasksExt bool
	// Routes maps an exposed name to (server, original tool name).
	Routes map[string]toolPair
	// Internal are the hub's own tools (the history_* tools).
	Internal map[string]bool
	// Instructions for initialize.
	Instructions string
	// Skills is skills/list as sessions see it: local skills, then servers'.
	Skills []any
	// Slugs maps a URI slug to its server's name.
	Slugs map[string]string
	// SkillsEnabled is true when there's a skill source: a local skill, or
	// a server that declares the skills extension. Only then does the hub
	// declare the extension.
	SkillsEnabled bool
	// Prompts as sessions see them (renamed), and the way back.
	Prompts      []any
	PromptRoutes map[string]toolPair
	// Resources and ResourceTemplates as the servers listed them, and the
	// routes from a URI to its server.
	Resources         []any
	ResourceTemplates []any
	resources         resourceRoutes
	// ServerSkillsOff holds server/name ids that are turned off.
	disabled func(id string) bool
}

type catalogSource struct {
	name  string
	entry *Entry
	// bare: the server is Unprefixed, so its names aren't prefixed.
	bare bool
}

// ServerSkillID is how config names a server's skill: server/name.
func ServerSkillID(server, skill string) string { return server + "/" + skill }

// app names the hub in the instructions.
func buildCatalog(sources []catalogSource, local []map[string]any, disabled func(string) bool, app string) *Catalog {
	sort.Slice(sources, func(a, b int) bool { return sources[a].name < sources[b].name })
	var pairs []toolPair
	var defs []map[string]any
	tasks := false
	for _, s := range sources {
		runsTasks := runsToolTasks(s.entry.Capabilities)
		tasks = tasks || runsTasks
		for _, t := range s.entry.Tools {
			m, ok := t.(map[string]any)
			if !ok {
				continue
			}
			name, ok := m["name"].(string)
			if !ok {
				continue
			}
			if !runsTasks {
				m = withoutTaskSupport(m)
			}
			pairs = append(pairs, toolPair{s.name, name, s.bare})
			defs = append(defs, m)
		}
	}
	exposed := assignNames(pairs)
	c := &Catalog{Tools: make([]any, 0, len(defs)), ModelTools: make([]any, 0, len(defs)), Routes: map[string]toolPair{},
		AppOnly: map[string]bool{}, Originals: map[string][]toolPair{}, Slugs: map[string]string{}, disabled: disabled}
	uiURIs := map[string]string{}
	for i, def := range defs {
		renamed := make(map[string]any, len(def))
		for k, v := range def {
			renamed[k] = v
		}
		renamed["name"] = exposed[i]
		c.Tools = append(c.Tools, renamed)
		if visibleTo(def, "model") {
			c.ModelTools = append(c.ModelTools, renamed)
		} else {
			c.AppOnly[exposed[i]] = true
		}
		c.Routes[exposed[i]] = pairs[i]
		c.Originals[pairs[i].tool] = append(c.Originals[pairs[i].tool], pairs[i])
		if u := toolUI(def); u != "" {
			c.Apps = true
			if _, taken := uiURIs[u]; !taken {
				uiURIs[u] = pairs[i].server
			}
		}
	}
	for _, s := range sources {
		if declaresApps(s.entry.Capabilities) {
			c.Apps = true
		}
	}
	c.Tasks = tasks
	for _, s := range sources {
		if ext, ok := s.entry.Capabilities["extensions"].(map[string]any); ok && ext[TasksExtension] != nil {
			c.TasksExt = true
		}
	}
	names := make([]string, len(sources))
	for i, s := range sources {
		names[i] = s.name
	}
	slugs := assignSlugs(names)
	c.Skills = []any{}
	for _, e := range local {
		c.Skills = append(c.Skills, e)
	}
	for i, s := range sources {
		c.Slugs[slugs[i]] = s.name
		for _, raw := range s.entry.Skills {
			e, ok := raw.(map[string]any)
			if !ok || disabled(ServerSkillID(s.name, skillName(e))) {
				continue
			}
			c.Skills = append(c.Skills, servedSkill(slugs[i], s.name, e))
		}
	}
	c.SkillsEnabled = len(local) > 0
	for _, s := range sources {
		if s.entry.OffersSkills() {
			c.SkillsEnabled = true
		}
	}
	c.built = map[string]*Entry{}
	for _, s := range sources {
		c.built[s.name] = s.entry
	}
	c.Prompts, c.PromptRoutes = buildPrompts(sources)
	c.resources, c.Resources, c.ResourceTemplates = buildResourceRoutes(sources)
	// A tool's UI resource belongs to its server even when it isn't listed.
	for u, server := range uiURIs {
		if _, ok := c.resources.exact[u]; !ok {
			c.resources.exact[u] = server
		}
	}
	c.Instructions = instructions(sources, app)
	return c
}

// withoutTaskSupport drops execution.taskSupport from a tool whose server
// doesn't run tasks: the hub declares tasks for every server it serves, so
// a client would otherwise ask that server for one.
func withoutTaskSupport(def map[string]any) map[string]any {
	ex, ok := def["execution"].(map[string]any)
	if !ok {
		return def
	}
	if _, ok := ex["taskSupport"]; !ok {
		return def
	}
	cp := make(map[string]any, len(def))
	for k, v := range def {
		cp[k] = v
	}
	e := make(map[string]any, len(ex))
	for k, v := range ex {
		if k != "taskSupport" {
			e[k] = v
		}
	}
	cp["execution"] = e
	return cp
}

func instructions(sources []catalogSource, app string) string {
	if app == "" {
		app = protocol.DefaultAppName
	}
	var b strings.Builder
	b.WriteString(app + " serves the tools of several MCP servers through one connection. " +
		"Each tool's name starts with its server's name and an underscore " +
		"(for example, a server named blender with a tool get_scene is blender_get_scene). " +
		"Prompts are named the same way; resources keep their servers' URIs.")
	if len(sources) > 0 {
		names := make([]string, len(sources))
		for i, s := range sources {
			names[i] = s.name
		}
		fmt.Fprintf(&b, " Servers: %s.", strings.Join(names, ", "))
	}
	for _, s := range sources {
		if s.entry.Instructions != "" {
			fmt.Fprintf(&b, "\n\n## %s (tools named %s_*)\n\n%s", s.name, Sanitize(s.name), s.entry.Instructions)
		}
	}
	return b.String()
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// sameJSON compares two values by their JSON.
func sameJSON(a, b any) bool { return string(mustJSON(a)) == string(mustJSON(b)) }
