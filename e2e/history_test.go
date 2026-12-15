//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSessionHistory(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.userHome(), ".claude", "projects", "-work-app")
	os.MkdirAll(dir, 0o700)
	transcript := `{"type":"user","cwd":"/work/app","gitBranch":"main","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"Why does the tokenizer drop unicode quotes?"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:05Z","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"The lexer only reads ASCII; it now reads runes."}]}}
`
	os.WriteFile(filepath.Join(dir, "11111111-2222-3333-4444-555555555555.jsonl"), []byte(transcript), 0o600)
	e.writeConfig(e.fake("alpha", []string{"one"}))
	e.startDaemon()

	if rep := e.cli("history"); rep["enabled"] != false || rep["stats"] != nil {
		t.Fatalf("history starts on: %v", rep)
	}
	if rep := e.cli("history", "search", "tokenizer"); rep["exitError"] == nil {
		t.Errorf("search with no history: %v", rep)
	}
	s := e.shim()
	defer s.close()
	s.initialize()
	if slices.Contains(s.toolNames(), "history_search") {
		t.Fatal("history tools served while history is off")
	}

	rep := e.cli("history", "enable")
	if rep["enabled"] != true {
		t.Fatalf("enable: %v", rep)
	}
	waitFor(t, "the history tools", func() bool { return slices.Contains(s.toolNames(), "history_search") })
	rep = e.cli("history", "import")
	if !strings.HasPrefix(rep["message"].(string), "Imported") || num(dig(rep, "stats", "sessions")) != 1 {
		t.Fatalf("import: %v", rep)
	}
	if fi, err := os.Stat(rep["database"].(string)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("database: %v %v", fi, err)
	}

	r := s.call("history_search", map[string]any{"query": "unicode quotes"})
	if isError(r) || !strings.Contains(text(t, r), "claude-code:11111111-2222-3333-4444-555555555555") {
		t.Fatalf("history_search: %v", r)
	}
	if n := len(dig(r, "result", "structuredContent", "results").([]any)); n != 1 {
		t.Errorf("structured results: %d", n)
	}
	r = s.call("history_get", map[string]any{"id": "11111111-2222-3333-4444-555555555555"})
	if isError(r) || !strings.Contains(text(t, r), "now reads runes") {
		t.Fatalf("history_get: %v", r)
	}
	r = s.call("history_list", map[string]any{"agent": "codex"})
	if isError(r) || !strings.Contains(text(t, r), "No sessions") {
		t.Errorf("history_list for codex: %v", r)
	}
	init := s.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t"}})
	if !strings.Contains(dig(init, "result", "instructions").(string), "history_search") {
		t.Errorf("instructions don't mention history")
	}

	// The CLI reads the same database.
	if res := e.cli("history", "search", "tokenizer", "--project", "/work"); len(res["results"].([]any)) != 1 {
		t.Errorf("cli search: %v", res)
	}
	if res := e.cli("history", "show", "claude-code:11111111-2222-3333-4444-555555555555"); len(res["messages"].([]any)) != 2 {
		t.Errorf("cli show: %v", res)
	}

	// Excluding the project drops it at the next import.
	e.cli("history", "exclude", "/work/app")
	e.cli("history", "import")
	if res := e.cli("history", "search", "tokenizer"); len(res["results"].([]any)) != 0 {
		t.Errorf("excluded project still found: %v", res)
	}
	e.cli("history", "exclude", "--remove", "/work/app")

	rep = e.cli("history", "disable")
	if rep["enabled"] != false || rep["stats"] == nil {
		t.Fatalf("disable: %v", rep)
	}
	waitFor(t, "the history tools to go", func() bool { return !slices.Contains(s.toolNames(), "history_search") })
	rep = e.cli("history", "disable", "--delete")
	if _, err := os.Stat(rep["database"].(string)); !os.IsNotExist(err) || rep["stats"] != nil {
		t.Errorf("--delete left the database: %v", err)
	}
}
