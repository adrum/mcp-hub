package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const claudeFixture = `{"type":"custom-title","customTitle":"Fix the parser"}
{"type":"user","cwd":"/work/app","gitBranch":"main","sessionId":"s1","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"<command-name>/model</command-name><command-args>opus</command-args>"}}
{"type":"user","cwd":"/work/app","timestamp":"2026-12-01T10:00:01Z","isMeta":true,"message":{"role":"user","content":"meta text that is skipped"}}
{"type":"user","cwd":"/work/app","timestamp":"2026-12-01T10:00:02Z","message":{"role":"user","content":"Why does the tokenizer drop unicode quotes?<system-reminder>hidden</system-reminder>"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:03Z","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"secret"},{"type":"text","text":"Let me look at lexer.go."},{"type":"tool_use","name":"Read","input":{"file_path":"/work/app/lexer.go"}}]}}
{"type":"user","timestamp":"2026-12-01T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"func lex() { /* ascii only */ }"}]}]}}
{"type":"user","timestamp":"2026-12-01T10:00:05Z","message":{"role":"user","content":"<task-notification>agent done</task-notification>"}}
{"type":"assistant","timestamp":"2026-12-01T10:05:00Z","message":{"role":"assistant","content":[{"type":"text","text":"The lexer only accepts ASCII; I changed it to read runes."}]}}
`

const codexFixture = `{"timestamp":"2026-12-02T09:00:00Z","type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000001","cwd":"/work/site"}}
{"timestamp":"2026-12-02T09:00:00Z","type":"turn_context","payload":{"model":"gpt-6","cwd":"/work/site"}}
{"timestamp":"2026-12-02T09:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd</environment_context>"}]}}
{"timestamp":"2026-12-02T09:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Add a sitemap to the marketing site"}]}}
{"timestamp":"2026-12-02T09:00:03Z","type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c1","arguments":"{\"cmd\":\"ls\"}"}}
{"timestamp":"2026-12-02T09:00:04Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"routes.ts"}}
{"timestamp":"2026-12-02T09:00:09Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Added sitemap.xml generation."}]}}
`

func writeFixtures(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-work-app")
	os.MkdirAll(dir, 0o700)
	if err := os.WriteFile(filepath.Join(dir, "11111111-2222-3333-4444-555555555555.jsonl"), []byte(claudeFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "empty.jsonl"), []byte(`{"type":"summary"}`+"\n"), 0o600)
	cdir := filepath.Join(home, ".codex", "sessions", "2026", "12", "02")
	os.MkdirAll(cdir, 0o700)
	f, err := os.Create(filepath.Join(cdir, "rollout-2026-12-02T09-00-00-019a0000-0000-7000-8000-000000000001.jsonl.zst"))
	if err != nil {
		t.Fatal(err)
	}
	z, _ := zstd.NewWriter(f)
	z.Write([]byte(codexFixture))
	z.Close()
	f.Close()
	return home
}

func TestImportSearchGet(t *testing.T) {
	home := writeFixtures(t)
	path := filepath.Join(t.TempDir(), "history.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := Import(d, ImportOptions{Home: home})
	if err != nil || r.Imported != 2 || r.Skipped != 1 || len(r.Errors) != 0 {
		t.Fatalf("import = %+v, %v", r, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("database mode %v", fi.Mode().Perm())
	}

	list, err := d.List(Filter{})
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if list[0].Agent != Codex || list[0].Title != "Add a sitemap to the marketing site" || list[0].Model != "gpt-6" || list[0].Project != "/work/site" {
		t.Errorf("codex session = %+v", list[0])
	}
	c := list[1]
	if c.ID != "claude-code:11111111-2222-3333-4444-555555555555" || c.Title != "Fix the parser" || c.Branch != "main" || c.Model != "claude-opus-5-5" {
		t.Errorf("claude session = %+v", c)
	}
	if c.Ended-c.Started != 300 {
		t.Errorf("times %d..%d", c.Started, c.Ended)
	}

	hits, err := d.Search("unicode quotes", Filter{})
	if err != nil || len(hits) != 1 || hits[0].Session.ID != c.ID || !strings.Contains(hits[0].Snippet, "[unicode]") {
		t.Fatalf("search = %+v, %v", hits, err)
	}
	if hits, _ := d.Search("sitemap", Filter{Agent: ClaudeCode}); len(hits) != 0 {
		t.Errorf("agent filter let through %+v", hits)
	}
	if hits, _ := d.Search("sitemap", Filter{Project: "site"}); len(hits) != 1 {
		t.Errorf("project filter: %+v", hits)
	}
	for _, q := range []string{"hidden", "secret", "skipped", "agent done"} {
		if hits, _ := d.Search(q, Filter{}); len(hits) != 0 {
			t.Errorf("%q should not be indexed: %+v", q, hits)
		}
	}

	tr, err := d.Get("11111111-2222-3333-4444-555555555555", 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, m := range tr.Messages {
		kinds = append(kinds, m.Role+"/"+m.Kind+":"+m.Text)
	}
	want := []string{"user/text:/model opus", "user/text:Why does the tokenizer drop unicode quotes?", "assistant/text:Let me look at lexer.go."}
	if strings.Join(kinds, "|") != strings.Join(want, "|") || tr.Next != 4 {
		t.Fatalf("get = %q next %d", kinds, tr.Next)
	}
	rest, _ := d.Get(c.ID, tr.Next, 0)
	if len(rest.Messages) != 3 || rest.Messages[0].Kind != "tool_call" || rest.Messages[0].Name != "Read" || rest.Messages[1].Kind != "tool_result" || rest.Next != 0 {
		t.Fatalf("rest = %+v", rest.Messages)
	}
	cx, _ := d.Get(list[0].ID, 0, 0)
	if len(cx.Messages) != 4 || cx.Messages[2].Name != "shell" || cx.Messages[2].Text != "routes.ts" {
		t.Errorf("codex messages = %+v", cx.Messages)
	}

	// Unchanged files aren't read again; a changed one is.
	r, _ = Import(d, ImportOptions{Home: home})
	if r.Imported != 0 || r.Unchanged != 3 {
		t.Errorf("second import = %+v", r)
	}
	file := c.File
	os.WriteFile(file, []byte(claudeFixture+`{"type":"user","timestamp":"2026-12-01T11:00:00Z","message":{"role":"user","content":"also handle emoji"}}`+"\n"), 0o600)
	r, _ = Import(d, ImportOptions{Home: home})
	if r.Imported != 1 {
		t.Errorf("after a change = %+v", r)
	}
	if hits, _ := d.Search("emoji", Filter{}); len(hits) != 1 {
		t.Errorf("new message not found")
	}
	if hits, _ := d.Search("unicode", Filter{}); len(hits) != 1 {
		t.Errorf("re-import duplicated or lost messages: %+v", hits)
	}

	// A folder under ~ is under the home folder.
	r, _ = Import(d, ImportOptions{Home: "/work", Exclude: []string{"~/elsewhere"}})
	if hits, _ := d.Search("unicode", Filter{}); len(hits) != 1 {
		t.Errorf("~/elsewhere excluded /work/app")
	}
	if !excluded("/work/app/sub", []string{"/work/app"}) || excluded("/work/apple", []string{"/work/app"}) || !excluded("/x/app", []string{"/x/*"}) {
		t.Errorf("excluded() matching is wrong")
	}

	// Excluding a project drops what was kept of it.
	r, _ = Import(d, ImportOptions{Home: home, Exclude: []string{"/work/app"}})
	if hits, _ := d.Search("unicode", Filter{}); len(hits) != 0 {
		t.Errorf("excluded project still searchable: %+v", hits)
	}
	if _, err := d.Get(c.ID, 0, 0); err == nil {
		t.Errorf("excluded session still readable")
	}
	st, _ := d.Stats(path)
	if st.Sessions != 1 || st.ByAgent[Codex] != 1 {
		t.Errorf("stats = %+v", st)
	}
	r, _ = Import(d, ImportOptions{Home: home, Exclude: []string{"/work/app"}})
	if r.Imported != 0 || r.Skipped != 0 {
		t.Errorf("excluded file read again: %+v", r)
	}
}

func TestMatchQuery(t *testing.T) {
	for in, want := range map[string]string{
		"unicode quotes": `"unicode" "quotes"`,
		`say "hi"`:       `say "hi"`,
		"a* OR b":        "a* OR b",
	} {
		if got := matchQuery(in); got != want {
			t.Errorf("matchQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHandoff(t *testing.T) {
	tr := &Transcript{Session: Session{ID: "claude-code:x", Agent: ClaudeCode, Project: "/work/app", Title: "parser", Ended: 1}}
	add := func(role, kind, name, text string) {
		tr.Messages = append(tr.Messages, Message{Seq: len(tr.Messages) + 1, Role: role, Kind: kind, Name: name, Text: text})
	}
	add("user", "text", "", "Fix the parser & lexer")
	add("assistant", "tool_call", "Bash", `{"command":"go test ./... && echo ok","description":"Run the tests"}`)
	add("tool", "tool_result", "", "FAIL lexer")
	for i := 0; i < 5; i++ {
		add("assistant", "tool_call", "Edit", `{"file_path":"/work/app/lexer.go"}`)
	}
	add("assistant", "text", "", "Fixed; next is the RSS feed.")
	p := Handoff(tr, 10_000, true)
	for _, want := range []string{"history_get with id claude-code:x", "Me: Fix the parser & lexer", "(3 earlier steps; Edit: /work/app/lexer.go;", "Claude Code: Fixed; next is the RSS feed."} {
		if !strings.Contains(p, want) {
			t.Errorf("handoff lacks %q:\n%s", want, p)
		}
	}
	if g := toolGist(`{"command":"go test","description":"Run the tests"}`); g != "Run the tests" {
		t.Errorf("toolGist = %q", g)
	}
	if strings.Contains(p, "FAIL lexer") {
		t.Errorf("tool output in the handoff")
	}
	// Over budget: the first request and the end stay.
	add("user", "text", "", strings.Repeat("middle ", 3000))
	add("user", "text", "", "the last thing")
	p = Handoff(tr, 2_000, false)
	if !strings.Contains(p, "Fix the parser") || !strings.Contains(p, "the last thing") || !strings.Contains(p, "left out") || len(p) > 2_500 {
		t.Errorf("trimmed handoff (%d):\n%s", len(p), p)
	}
	// A summary of an earlier part replaces what came before it.
	add("user", "summary", "", "Earlier we fixed the lexer.")
	add("user", "text", "", "now the feed")
	p = Handoff(tr, 10_000, false)
	if strings.Contains(p, "Fix the parser") || !strings.Contains(p, "[Summary of the earlier conversation]\nEarlier we fixed the lexer.") {
		t.Errorf("summary anchor:\n%s", p)
	}
}

func TestToolGistShortened(t *testing.T) {
	if g := toolGist(`{"command":"cd ~/x && go test ./... > out","timeout":12`); g != "cd ~/x && go test ./... > out" {
		t.Errorf("toolGist = %q", g)
	}
	if g := toolGist(`{"command":"echo \"hi\" and more tex`); g != `echo \"hi\" and more tex` && g != `echo "hi" and more tex` {
		t.Errorf("cut-off toolGist = %q", g)
	}
}
