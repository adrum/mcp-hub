package history

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestImportOpenCode(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	os.MkdirAll(dir, 0o700)
	src, err := sql.Open("sqlite", filepath.Join(dir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, model TEXT, time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, data TEXT)`,
		`CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, data TEXT)`,
		`INSERT INTO session_v2 VALUES ('ses_1', NULL, '/work/dock', 'Checking the hook', '{"id":"deepseek-v4","providerID":"opencode"}', 1797227493000, 1797227642000)`,
		`INSERT INTO session_v2 VALUES ('ses_child', 'ses_1', '/work/dock', 'subagent', '', 1797227493000, 1797227642000)`,
		`INSERT INTO session_message VALUES ('m1', 'ses_1', 'user', 1, 1797227493000, '{"text":"does the dock hook build?"}')`,
		`INSERT INTO session_message VALUES ('m2', 'ses_1', 'assistant', 2, 1797227500000, '{}')`,
		`INSERT INTO session_message VALUES ('m3', 'ses_1', 'idle', 3, 1797227600000, '{}')`,
		`INSERT INTO session_part VALUES ('m2', 'ses_1', 0, 'reasoning', '{"type":"reasoning","text":"private thoughts"}')`,
		`INSERT INTO session_part VALUES ('m2', 'ses_1', 1, 'tool', '{"type":"tool","name":"shell","state":{"input":{"command":"xcodebuild"},"content":[{"type":"text","text":"BUILD SUCCEEDED"}]}}')`,
		`INSERT INTO session_part VALUES ('m2', 'ses_1', 2, 'text', '{"type":"text","text":"Yes, the hook target builds."}')`,
	} {
		if _, err := src.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := Import(d, ImportOptions{Home: home})
	if err != nil || r.Imported != 1 {
		t.Fatalf("import = %+v, %v", r, err)
	}
	list, _ := d.List(Filter{Agent: OpenCode})
	if len(list) != 1 || list[0].ID != "opencode:ses_1" || list[0].Title != "Checking the hook" || list[0].Model != "deepseek-v4" || list[0].Project != "/work/dock" {
		t.Fatalf("list = %+v", list)
	}
	tr, _ := d.Get("ses_1", 0, 0)
	if len(tr.Messages) != 4 || tr.Messages[1].Name != "shell" || tr.Messages[2].Text != "BUILD SUCCEEDED" || tr.Messages[3].Text != "Yes, the hook target builds." {
		t.Fatalf("messages = %+v", tr.Messages)
	}
	if hits, _ := d.Search("private thoughts", Filter{}); len(hits) != 0 {
		t.Errorf("reasoning was indexed")
	}
	if r, _ := Import(d, ImportOptions{Home: home}); r.Imported != 0 || r.Unchanged != 1 {
		t.Errorf("second import = %+v", r)
	}
	src.Exec(`UPDATE session_v2 SET time_updated = time_updated + 1 WHERE id = 'ses_1'`)
	if r, _ := Import(d, ImportOptions{Home: home}); r.Imported != 1 {
		t.Errorf("after an update = %+v", r)
	}
	src.Close()
}
