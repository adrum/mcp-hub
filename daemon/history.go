package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/history"
	"github.com/adrum/mcp-hub/protocol"
)

// historyResumeBudget is how much of a session history_resume returns.
const historyResumeBudget = 60_000

// historyEvery is how often the hub imports new sessions while history is on.
var historyEvery = 5 * time.Minute

// historyState is the session history: off unless the config enables it,
// then imported in the background and searchable through the hub's own
// history_* tools.
type historyState struct {
	mu      sync.Mutex
	cfg     config.HistoryConfig
	db      *history.DB
	running bool
	done    chan struct{} // closed when the running import ends
	nextAt  time.Time
	status  protocol.HistoryStatus
}

// applyHistory takes the config's history section.
func (h *Hub) applyHistory(cfg config.HistoryConfig) {
	hs := &h.hist
	hs.mu.Lock()
	was := hs.cfg.Enabled
	hs.cfg = cfg
	hs.status.Enabled = cfg.Enabled
	if !cfg.Enabled && hs.db != nil && !hs.running {
		hs.db.Close()
		hs.db = nil
	}
	hs.mu.Unlock()
	if was != cfg.Enabled {
		h.rebuildCatalog()
	}
	if cfg.Enabled && !was {
		h.importHistory()
	}
}

func (h *Hub) historyOn() bool {
	h.hist.mu.Lock()
	defer h.hist.mu.Unlock()
	return h.hist.cfg.Enabled
}

// historyDB opens the database (once).
func (h *Hub) historyDB() (*history.DB, error) {
	hs := &h.hist
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.db != nil {
		return hs.db, nil
	}
	d, err := history.Open(h.opts.Layout.HistoryFile())
	if err != nil {
		return nil, err
	}
	hs.db = d
	return d, nil
}

// importHistory starts an import unless one is running, and returns a
// channel closed when the import (this one or the running one) ends.
func (h *Hub) importHistory() <-chan struct{} {
	hs := &h.hist
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.running {
		return hs.done
	}
	done := make(chan struct{})
	if !hs.cfg.Enabled {
		close(done)
		return done
	}
	hs.running, hs.done, hs.status.Importing = true, done, true
	hs.nextAt = time.Now().Add(historyEvery)
	exclude := append([]string{}, hs.cfg.Exclude...)
	go func() {
		defer close(done)
		home, _ := os.UserHomeDir()
		var r history.ImportResult
		d, err := h.historyDB()
		if err == nil {
			start := time.Now()
			r, err = history.Import(d, history.ImportOptions{Home: home, Exclude: exclude})
			if r.Imported > 0 || err != nil {
				logf("mcp-hub: history: imported %d session(s) in %s", r.Imported, time.Since(start).Round(time.Millisecond))
			}
			for _, e := range r.Errors {
				logf("mcp-hub: history: %s", e)
			}
		}
		hs.mu.Lock()
		hs.running, hs.status.Importing = false, false
		hs.status.LastImport, hs.status.Imported, hs.status.Error = time.Now().Unix(), r.Imported, ""
		if err != nil {
			hs.status.Error = err.Error()
			logf("mcp-hub: history: %v", err)
		}
		if !hs.cfg.Enabled && hs.db != nil {
			hs.db.Close()
			hs.db = nil
		}
		hs.mu.Unlock()
		h.changedSoon()
	}()
	return done
}

// historyTick imports again when it's time.
func (h *Hub) historyTick() {
	h.hist.mu.Lock()
	due := h.hist.cfg.Enabled && !h.hist.running && time.Now().After(h.hist.nextAt)
	h.hist.mu.Unlock()
	if due {
		h.importHistory()
	}
}

func (h *Hub) historyStatus() *protocol.HistoryStatus {
	h.hist.mu.Lock()
	defer h.hist.mu.Unlock()
	if !h.hist.cfg.Enabled {
		return nil
	}
	st := h.hist.status
	return &st
}

// MARK: tools

const historyInstructions = "Search the person's past agent sessions (Claude Code, Codex and OpenCode), " +
	"kept by %s: history_search finds sessions by what was said in them, history_list " +
	"shows the latest (pass folder to keep to this project), history_resume loads one into this " +
	"conversation to continue it, and history_get reads one in full. Use them when the person refers to " +
	"earlier work (\"like we did last week\", \"that bug we fixed\") or to pick up a session " +
	"where it left off. Tool calls and their results are kept shortened."

var historyTools = []map[string]any{
	{
		"name":        "history_search",
		"title":       "Search past sessions",
		"description": "Full-text search across past agent sessions. Returns the best-matching sessions (newest first among equals), each with the passage that matched. Words are matched with stemming; use \"quotes\" for a phrase, OR, or word* for a prefix.",
		"inputSchema": map[string]any{"type": "object", "required": []any{"query"}, "properties": map[string]any{
			"query":   map[string]any{"type": "string", "description": "What to look for."},
			"agent":   map[string]any{"type": "string", "enum": []any{history.ClaudeCode, history.Codex, history.OpenCode}, "description": "Only this agent's sessions."},
			"project": map[string]any{"type": "string", "description": "Only sessions in a project folder whose path contains this."},
			"folder":  map[string]any{"type": "string", "description": "Only sessions in this folder or below it (pass your working directory for this project's sessions)."},
			"limit":   map[string]any{"type": "integer", "description": "Most sessions to return (default 20)."},
		}},
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":        "history_list",
		"title":       "List recent sessions",
		"description": "The most recent past agent sessions, newest first.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"agent":   map[string]any{"type": "string", "enum": []any{history.ClaudeCode, history.Codex, history.OpenCode}},
			"project": map[string]any{"type": "string", "description": "Only sessions in a project folder whose path contains this."},
			"folder":  map[string]any{"type": "string", "description": "Only sessions in this folder or below it (pass your working directory for this project's sessions)."},
			"limit":   map[string]any{"type": "integer", "description": "Most sessions to return (default 50)."},
		}},
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":        "history_resume",
		"title":       "Load a past session",
		"description": "Load a past session (from any agent) into this conversation to continue it: returns the conversation so far, condensed to fit (the first request or latest summary, then as much of the end as fits; tool calls shortened, their output left out). Pass the id from history_list or history_search.",
		"inputSchema": map[string]any{"type": "object", "required": []any{"id"}, "properties": map[string]any{
			"id": map[string]any{"type": "string", "description": "The session's id (agent:session) or the agent's own session id."},
		}},
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":        "history_get",
		"title":       "Read a past session",
		"description": "Read a past session's messages in order, a page at a time. Pass the id from history_search or history_list; to go on, pass the next value it returned as from.",
		"inputSchema": map[string]any{"type": "object", "required": []any{"id"}, "properties": map[string]any{
			"id":    map[string]any{"type": "string", "description": "The session's id (agent:session) or the agent's own session id."},
			"from":  map[string]any{"type": "integer", "description": "The message number to start at (default the first)."},
			"limit": map[string]any{"type": "integer", "description": "Most messages to return (default 100)."},
		}},
		"annotations": map[string]any{"readOnlyHint": true},
	},
}

// addHistoryTools puts the history tools in a catalog, unless a server's
// tool already has the name.
func (h *Hub) addHistoryTools(c *Catalog) {
	if !h.historyOn() {
		return
	}
	c.Internal = map[string]bool{}
	for _, t := range historyTools {
		name := t["name"].(string)
		if _, taken := c.Routes[name]; taken {
			continue
		}
		c.Tools = append(c.Tools, t)
		c.ModelTools = append(c.ModelTools, t)
		c.Internal[name] = true
	}
	if len(c.Internal) > 0 {
		c.Instructions += "\n\n## history (tools named history_*)\n\n" + fmt.Sprintf(historyInstructions, h.opts.appName())
	}
}

// callHistory answers a history tool.
func (h *Hub) callHistory(s *Session, id any, name string, args map[string]any) {
	text, data, err := h.historyTool(name, args)
	if err != nil {
		s.send(protocol.ToolError(id, err.Error()))
		return
	}
	s.send(protocol.Result(id, map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": text}},
		"structuredContent": data,
	}))
}

func (h *Hub) historyTool(name string, args map[string]any) (string, map[string]any, error) {
	d, err := h.historyDB()
	if err != nil {
		return "", nil, err
	}
	str := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	num := func(k string) int { v, _ := args[k].(float64); return int(v) }
	f := history.Filter{Agent: str("agent"), Project: str("project"), Under: str("folder"), Limit: num("limit")}
	switch name {
	case "history_search":
		hits, err := d.Search(str("query"), f)
		if err != nil {
			return "", nil, err
		}
		var b strings.Builder
		if len(hits) == 0 {
			b.WriteString("No sessions match.")
		}
		for _, x := range hits {
			writeSessionLine(&b, x.Session)
			fmt.Fprintf(&b, "  message %d (%s): %s\n", x.Seq, x.Role, oneLine(x.Snippet))
		}
		return b.String(), map[string]any{"results": hits}, nil
	case "history_list":
		list, err := d.List(f)
		if err != nil {
			return "", nil, err
		}
		var b strings.Builder
		if len(list) == 0 {
			b.WriteString("No sessions yet.")
		}
		for _, x := range list {
			writeSessionLine(&b, x)
		}
		return b.String(), map[string]any{"sessions": list}, nil
	case "history_resume":
		t, err := d.Get(str("id"), 0, 1<<30)
		if err != nil {
			return "", nil, err
		}
		text := history.Handoff(t, historyResumeBudget, true)
		return text, map[string]any{"id": t.ID, "agent": t.Agent, "project": t.Project, "title": t.Title}, nil
	case "history_get":
		limit := num("limit")
		if limit <= 0 {
			limit = 100
		}
		t, err := d.Get(str("id"), num("from"), min(limit, 500))
		if err != nil {
			return "", nil, err
		}
		var b strings.Builder
		writeSessionLine(&b, t.Session)
		for _, m := range t.Messages {
			who := m.Role
			if m.Name != "" {
				who += " " + m.Name
			}
			if m.Kind != "text" {
				who += " (" + strings.ReplaceAll(m.Kind, "_", " ") + ")"
			}
			fmt.Fprintf(&b, "\n#%d %s:\n%s\n", m.Seq, who, m.Text)
		}
		if t.Next > 0 {
			fmt.Fprintf(&b, "\nMore follows: call history_get with from %d.\n", t.Next)
		}
		raw, _ := json.Marshal(t)
		var data map[string]any
		json.Unmarshal(raw, &data)
		return b.String(), data, nil
	}
	return "", nil, fmt.Errorf("unknown tool %q", name)
}

func writeSessionLine(b *strings.Builder, s history.Session) {
	when := time.Unix(s.Ended, 0).Format("2006-01-02 15:04")
	fmt.Fprintf(b, "%s  %s  %s  %q  (%d messages, %s)\n", s.ID, when, s.Project, s.Title, s.Count, s.Agent)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
