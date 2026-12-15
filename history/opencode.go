package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenCode is opencode's agent name.
const OpenCode = "opencode"

// openCodeDB is where opencode keeps its sessions.
func openCodeDB(home string) string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" && home == userHome() {
		return filepath.Join(d, "opencode", "opencode.db")
	}
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

func userHome() string { h, _ := os.UserHomeDir(); return h }

// importOpenCode brings in opencode's top-level sessions that changed
// since the last import. opencode keeps every session in one database, so
// a session's own update time stands in for a file's.
func importOpenCode(d *DB, o ImportOptions, r *ImportResult) error {
	path := openCodeDB(o.Home)
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	src, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer src.Close()
	rows, err := src.Query(`SELECT id, directory, coalesce(title,''), coalesce(model,''), time_created, time_updated
		FROM session_v2 WHERE parent_id IS NULL`)
	if err != nil {
		// Another opencode version: nothing we know how to read.
		r.Errors = append(r.Errors, fmt.Sprintf("%s: %v", path, err))
		return nil
	}
	type meta struct {
		id, dir, title, model string
		created, updated      int64
	}
	var all []meta
	for rows.Next() {
		var m meta
		if err := rows.Scan(&m.id, &m.dir, &m.title, &m.model, &m.created, &m.updated); err != nil {
			rows.Close()
			return err
		}
		all = append(all, m)
	}
	rows.Close()
	for _, m := range all {
		r.Scanned++
		id := OpenCode + ":" + m.id
		if _, mtime, ok := d.known(id); ok && mtime == m.updated {
			r.Unchanged++
			continue
		}
		s, err := parseOpenCode(src, m.id)
		if err != nil {
			r.Errors = append(r.Errors, fmt.Sprintf("opencode %s: %v", m.id, err))
			continue
		}
		s.Project, s.Title = m.dir, m.title
		var model struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(m.model), &model) == nil {
			s.Model = model.ID
		}
		if len(s.Messages) == 0 || excluded(s.Project, o.Exclude) {
			s = &Session{}
			r.Skipped++
		} else {
			r.Imported++
		}
		s.ID, s.Agent, s.Session, s.File = id, OpenCode, m.id, path
		finish(s)
		if s.Started == 0 && len(s.Messages) > 0 {
			s.Started, s.Ended = m.created/1000, m.updated/1000
		}
		if err := d.save(s, 0, m.updated); err != nil {
			return err
		}
	}
	return nil
}

func parseOpenCode(src *sql.DB, session string) (*Session, error) {
	parts := map[string][]map[string]any{}
	prows, err := src.Query(`SELECT message_id, data FROM session_part WHERE session_id = ? ORDER BY message_id, ordinal`, session)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var mid, data string
		if err := prows.Scan(&mid, &data); err != nil {
			prows.Close()
			return nil, err
		}
		var p map[string]any
		if json.Unmarshal([]byte(data), &p) == nil {
			parts[mid] = append(parts[mid], p)
		}
	}
	prows.Close()
	mrows, err := src.Query(`SELECT id, type, time_created, data FROM session_message WHERE session_id = ? ORDER BY seq`, session)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	s := &Session{}
	seq := 0
	add := func(m Message) {
		if strings.TrimSpace(m.Text) == "" {
			return
		}
		seq++
		m.Seq = seq
		s.Messages = append(s.Messages, m)
	}
	for mrows.Next() {
		var id, kind, data string
		var created int64
		if err := mrows.Scan(&id, &kind, &created, &data); err != nil {
			return nil, err
		}
		t := created / 1000
		var msg map[string]any
		json.Unmarshal([]byte(data), &msg)
		switch kind {
		case "user":
			add(Message{Role: "user", Kind: "text", Text: str(msg, "text"), Time: t})
		case "assistant":
			for _, p := range parts[id] {
				switch str(p, "type") {
				case "text":
					add(Message{Role: "assistant", Kind: "text", Text: str(p, "text"), Time: t})
				case "tool":
					st, _ := p["state"].(map[string]any)
					name := str(p, "name")
					add(Message{Role: "assistant", Kind: "tool_call", Name: name, Text: clip(compact(st["input"]), maxCall), Time: t})
					add(Message{Role: "tool", Kind: "tool_result", Name: name, Text: clip(resultText(st["content"]), maxResult), Time: t})
				}
			}
		}
	}
	return s, mrows.Err()
}
