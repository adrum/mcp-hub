// Package history keeps a searchable copy of agents' sessions: it imports
// the transcripts Claude Code, Codex and OpenCode write (which they delete after a
// while) into a private SQLite database with a full-text index, so any
// agent can find what was worked out in another, through the hub, long
// after. It's opt-in (the config's history section).
//
// It indexes the conversation (what was asked and answered, and tool calls
// and results, trimmed), not the transcripts' internal records; each
// session remembers the file it came from.
package history

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Message is one turn of a session.
type Message struct {
	Seq  int    `json:"seq"`
	Role string `json:"role"` // user, assistant or tool
	// Kind is text, tool_call or tool_result.
	Kind string `json:"kind"`
	// Name is the tool's, for a tool call or result.
	Name string `json:"name,omitempty"`
	Text string `json:"text"`
	Time int64  `json:"time,omitempty"`
}

// Session is one agent session.
type Session struct {
	// ID is agent:session-id.
	ID       string    `json:"id"`
	Agent    string    `json:"agent"`
	Session  string    `json:"session"`
	Project  string    `json:"project,omitempty"`
	Title    string    `json:"title,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Model    string    `json:"model,omitempty"`
	Started  int64     `json:"started,omitempty"`
	Ended    int64     `json:"ended,omitempty"`
	Count    int       `json:"messages"`
	File     string    `json:"file,omitempty"`
	Messages []Message `json:"-"`
}

// DB is the history database.
type DB struct{ db *sql.DB }

// The messages' text is stored once: the search index reads it from the
// messages table (external content), keyed by id.
const schema = `
PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY, agent TEXT, session TEXT, project TEXT, title TEXT,
	branch TEXT, model TEXT, started INTEGER, ended INTEGER, messages INTEGER,
	file TEXT, file_size INTEGER, file_mtime INTEGER, imported INTEGER);
CREATE INDEX IF NOT EXISTS sessions_ended ON sessions(ended);
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY, session TEXT, seq INTEGER, role TEXT, kind TEXT, name TEXT, text TEXT, time INTEGER);
CREATE INDEX IF NOT EXISTS messages_session ON messages(session, seq);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	text, content='messages', content_rowid='id', tokenize='porter unicode61');
`

// Open opens (creating) the database at path, private to the user.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("can't set up %s: %w", path, err)
	}
	if err := reparse(db); err != nil {
		db.Close()
		return nil, err
	}
	return &DB{db: db}, nil
}

// parserVersion changes when imports keep something new or differently;
// sessions imported by an older parser are read again at the next import.
const parserVersion = 2

func reparse(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v >= parserVersion {
		return err
	}
	if _, err := db.Exec(`UPDATE sessions SET file_size = -2, file_mtime = -2`); err != nil {
		return err
	}
	_, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, parserVersion))
	return err
}

func (d *DB) Close() error { return d.db.Close() }

// known is a session's source file as last imported.
func (d *DB) known(id string) (size, mtime int64, ok bool) {
	err := d.db.QueryRow(`SELECT file_size, file_mtime FROM sessions WHERE id = ?`, id).Scan(&size, &mtime)
	return size, mtime, err == nil
}

// save replaces a session and its messages.
func (d *DB) save(s *Session, size, mtime int64) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`INSERT INTO messages_fts (messages_fts, rowid, text) SELECT 'delete', id, text FROM messages WHERE session = ?`,
		`DELETE FROM messages WHERE session = ?`,
	} {
		if _, err := tx.Exec(q, s.ID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO sessions VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.ID, s.Agent, s.Session, s.Project, s.Title, s.Branch, s.Model, s.Started, s.Ended, len(s.Messages),
		s.File, size, mtime, time.Now().Unix()); err != nil {
		return err
	}
	ins, err := tx.Prepare(`INSERT INTO messages (session, seq, role, kind, name, text, time) VALUES (?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	fts, err := tx.Prepare(`INSERT INTO messages_fts (rowid, text) VALUES (?,?)`)
	if err != nil {
		return err
	}
	defer fts.Close()
	for _, m := range s.Messages {
		res, err := ins.Exec(s.ID, m.Seq, m.Role, m.Kind, m.Name, m.Text, m.Time)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := fts.Exec(id, m.Text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// excludedSessions are kept sessions whose project is now left out.
func (d *DB) excludedSessions(patterns []string) (ids []string, err error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	rows, err := d.db.Query(`SELECT id, project FROM sessions WHERE messages > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return nil, err
		}
		if excluded(project, patterns) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// forget drops a session's messages (the next import notes its file).
func (d *DB) forget(id string) error { return d.save(&Session{ID: id}, -1, -1) }

// Stats is the database at a glance.
type Stats struct {
	Sessions int            `json:"sessions"`
	Messages int            `json:"messages"`
	ByAgent  map[string]int `json:"byAgent"`
	Bytes    int64          `json:"bytes"`
	Path     string         `json:"path"`
}

// Stats counts what's kept.
func (d *DB) Stats(path string) (Stats, error) {
	st := Stats{ByAgent: map[string]int{}, Path: path}
	if err := d.db.QueryRow(`SELECT count(*), coalesce(sum(messages),0) FROM sessions WHERE messages > 0`).Scan(&st.Sessions, &st.Messages); err != nil {
		return st, err
	}
	rows, err := d.db.Query(`SELECT agent, count(*) FROM sessions WHERE messages > 0 GROUP BY agent`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		var n int
		rows.Scan(&a, &n)
		st.ByAgent[a] = n
	}
	for _, p := range []string{path, path + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			st.Bytes += fi.Size()
		}
	}
	return st, nil
}

// Filter narrows a search or list.
type Filter struct {
	Agent   string `json:"agent,omitempty"`
	Project string `json:"project,omitempty"` // a path, or part of one
	// Under is a folder: only sessions in it or below it.
	Under string `json:"under,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// where narrows to sessions with messages (the rest are files that were
// read and had none, or are left out) and to the filter.
func (f Filter) where(args *[]any) string {
	w := []string{"s.messages > 0"}
	if f.Agent != "" {
		w = append(w, "s.agent = ?")
		*args = append(*args, f.Agent)
	}
	if f.Project != "" {
		w = append(w, "s.project LIKE ?")
		*args = append(*args, "%"+f.Project+"%")
	}
	if f.Under != "" {
		under := strings.TrimRight(f.Under, "/")
		w = append(w, "(s.project = ? OR substr(s.project, 1, ?) = ?)")
		*args = append(*args, under, len(under)+1, under+"/")
	}
	return " AND " + strings.Join(w, " AND ")
}

func (f Filter) limit(def int) int {
	if f.Limit <= 0 {
		return def
	}
	return min(f.Limit, 500)
}

// Hit is a search result: a session and the best matching passage.
type Hit struct {
	Session
	Seq     int    `json:"seq"`
	Role    string `json:"role"`
	Snippet string `json:"snippet"`
}

// matchQuery makes plain words a safe FTS5 query (every word, any order);
// a query with FTS5 syntax ("quotes", OR, NEAR, *) passes through.
func matchQuery(q string) string {
	if strings.ContainsAny(q, `"*`) || strings.Contains(q, " OR ") || strings.Contains(q, "NEAR(") {
		return q
	}
	var words []string
	for _, w := range strings.Fields(q) {
		words = append(words, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
	}
	return strings.Join(words, " ")
}

const sessionCols = `s.id, s.agent, s.session, s.project, s.title, s.branch, s.model, s.started, s.ended, s.messages, s.file`

func scanSession(sc interface{ Scan(...any) error }, s *Session, extra ...any) error {
	return sc.Scan(append([]any{&s.ID, &s.Agent, &s.Session, &s.Project, &s.Title, &s.Branch, &s.Model, &s.Started, &s.Ended, &s.Count, &s.File}, extra...)...)
}

// Search finds sessions whose messages match query, best first, one hit
// per session.
func (d *DB) Search(query string, f Filter) ([]Hit, error) {
	q := matchQuery(query)
	if strings.TrimSpace(q) == "" {
		return nil, errors.New("say what to search for")
	}
	return d.search(q, f)
}

// search is Search's query: the best message per session, with a snippet.
func (d *DB) search(q string, f Filter) ([]Hit, error) {
	args := []any{q}
	where := f.where(&args)
	args = append(args, f.limit(20))
	rows, err := d.db.Query(`
		WITH hits AS (
			SELECT m.session, m.seq, messages_fts.rank AS rank, snippet(messages_fts, 0, '[', ']', '…', 24) AS snip
			FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid WHERE messages_fts MATCH ?
		), best AS (
			SELECT session, seq, rank, snip, row_number() OVER (PARTITION BY session ORDER BY rank) AS n FROM hits
		)
		SELECT `+sessionCols+`, m.seq, m.role, b.snip
		FROM best b JOIN sessions s ON s.id = b.session JOIN messages m ON m.session = b.session AND m.seq = b.seq
		WHERE b.n = 1`+where+` ORDER BY b.rank LIMIT ?`, args...)
	if err != nil {
		if strings.Contains(err.Error(), "fts5") {
			return nil, fmt.Errorf("can't search for %q: %v", q, err)
		}
		return nil, err
	}
	defer rows.Close()
	out := []Hit{}
	for rows.Next() {
		var h Hit
		if err := scanSession(rows, &h.Session, &h.Seq, &h.Role, &h.Snippet); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// List is the most recent sessions.
func (d *DB) List(f Filter) ([]Session, error) {
	args := []any{}
	where := f.where(&args)
	args = append(args, f.limit(50))
	rows, err := d.db.Query(`SELECT `+sessionCols+` FROM sessions s WHERE 1=1`+where+` ORDER BY s.ended DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		var s Session
		if err := scanSession(rows, &s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Transcript is a session with some of its messages.
type Transcript struct {
	Session
	Messages []Message `json:"messages"`
	// Next is the seq to ask for after these, 0 when there's no more.
	Next int `json:"next,omitempty"`
}

// Get is a session and up to limit messages from seq on.
func (d *DB) Get(id string, from, limit int) (*Transcript, error) {
	var t Transcript
	err := scanSession(d.db.QueryRow(`SELECT `+sessionCols+` FROM sessions s WHERE (s.id = ? OR s.session = ?) AND s.messages > 0`, id, id), &t.Session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("no session %s in the history", id)
	}
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	rows, err := d.db.Query(`SELECT seq, role, kind, name, text, time FROM messages WHERE session = ? AND seq >= ? ORDER BY seq LIMIT ?`, t.ID, from, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	t.Messages = []Message{}
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.Seq, &m.Role, &m.Kind, &m.Name, &m.Text, &m.Time); err != nil {
			return nil, err
		}
		t.Messages = append(t.Messages, m)
	}
	if len(t.Messages) > limit {
		t.Next = t.Messages[limit].Seq
		t.Messages = t.Messages[:limit]
	}
	return &t, rows.Err()
}
