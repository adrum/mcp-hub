package history

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Agents whose sessions are imported.
const (
	ClaudeCode = "claude-code"
	Codex      = "codex"
)

const (
	maxCall   = 400  // characters kept of a tool call's input
	maxResult = 1000 // and of its result
	maxTitle  = 100
)

// ImportOptions say what to import.
type ImportOptions struct {
	// Home is the user's home folder (where ~/.claude and ~/.codex are).
	Home string
	// Exclude are project folders (or globs) whose sessions aren't kept.
	Exclude []string
}

// ImportResult counts an import.
type ImportResult struct {
	Scanned   int      `json:"scanned"`
	Imported  int      `json:"imported"`
	Unchanged int      `json:"unchanged"`
	Skipped   int      `json:"skipped"`
	Errors    []string `json:"errors,omitempty"`
}

type source struct {
	agent, path, id string
	parse           func(path string) (*Session, error)
}

func sources(home string) []source {
	var out []source
	files, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", "*.jsonl"))
	for _, f := range files {
		out = append(out, source{ClaudeCode, f, strings.TrimSuffix(filepath.Base(f), ".jsonl"), parseClaude})
	}
	filepath.WalkDir(filepath.Join(home, ".codex", "sessions"), func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		name := e.Name()
		if strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst") {
			base := strings.TrimSuffix(strings.TrimSuffix(name, ".zst"), ".jsonl")
			id := base
			if len(base) >= 36 {
				id = base[len(base)-36:]
			}
			out = append(out, source{Codex, p, id, parseCodex})
		}
		return nil
	})
	return out
}

func excluded(project string, patterns []string) bool {
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if strings.ContainsAny(p, "*?[") {
			if ok, _ := filepath.Match(p, project); ok {
				return true
			}
		} else if project == p || strings.HasPrefix(project, strings.TrimRight(p, "/")+"/") {
			return true
		}
	}
	return false
}

// Import brings in every new or changed session.
func Import(d *DB, o ImportOptions) (ImportResult, error) {
	o.Exclude = append([]string{}, o.Exclude...)
	var r ImportResult
	for i, p := range o.Exclude {
		if rest, ok := strings.CutPrefix(p, "~/"); ok && o.Home != "" {
			o.Exclude[i] = filepath.Join(o.Home, rest)
		}
	}
	gone, err := d.excludedSessions(o.Exclude)
	if err != nil {
		return r, err
	}
	for _, id := range gone {
		if err := d.forget(id); err != nil {
			return r, err
		}
	}
	for _, src := range sources(o.Home) {
		r.Scanned++
		fi, err := os.Stat(src.path)
		if err != nil {
			continue
		}
		id := src.agent + ":" + src.id
		if size, mtime, ok := d.known(id); ok && size == fi.Size() && mtime == fi.ModTime().UnixNano() {
			r.Unchanged++
			continue
		}
		s, err := src.parse(src.path)
		if err != nil {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: %v", src.path, err))
			continue
		}
		if len(s.Messages) == 0 || excluded(s.Project, o.Exclude) {
			// Noted without its messages, so it's read again only when it
			// changes.
			s = &Session{}
			r.Skipped++
		} else {
			r.Imported++
		}
		s.ID, s.Agent, s.Session, s.File = id, src.agent, src.id, src.path
		if err := d.save(s, fi.Size(), fi.ModTime().UnixNano()); err != nil {
			return r, err
		}
	}
	if err := importOpenCode(d, o, &r); err != nil {
		return r, err
	}
	return r, nil
}

// MARK: reading lines

// eachLine calls f with every JSON object in a transcript (zstd or not).
func eachLine(path string, f func(m map[string]any)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	var r io.Reader = file
	if strings.HasSuffix(path, ".zst") {
		z, err := zstd.NewReader(file)
		if err != nil {
			return err
		}
		defer z.Close()
		r = z
	}
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 1 {
			var m map[string]any
			if json.Unmarshal(line, &m) == nil {
				f(m)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func when(v any) int64 {
	if s, ok := v.(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

func compact(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSpace(b.String())
}

// resultText is a tool result's text: a string, or the text blocks in it.
func resultText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if m, ok := b.(map[string]any); ok && str(m, "type") == "text" {
				parts = append(parts, str(m, "text"))
			}
		}
		return strings.Join(parts, "\n")
	}
	return compact(v)
}

// finish sets a session's times and a title from its first request.
func finish(s *Session) {
	sort.SliceStable(s.Messages, func(a, b int) bool { return s.Messages[a].Seq < s.Messages[b].Seq })
	for _, m := range s.Messages {
		if m.Time != 0 && (s.Started == 0 || m.Time < s.Started) {
			s.Started = m.Time
		}
		if m.Time > s.Ended {
			s.Ended = m.Time
		}
		if s.Title == "" && m.Role == "user" && m.Kind == "text" && !strings.HasPrefix(m.Text, "/") && !strings.HasPrefix(m.Text, "!") {
			s.Title = clip(strings.Join(strings.Fields(m.Text), " "), maxTitle)
		}
	}
}

// MARK: Claude Code

// claudeNoise are user messages Claude Code adds itself (notices, a
// command's output, an interruption).
var claudeNoise = []string{"<task-notification>", "<local-command-stdout>", "<local-command-stderr>",
	"<local-command-caveat>", "<bash-stdout>", "<bash-stderr>", "[Request interrupted", "Caveat: ",
	"<external_", "<user-prompt-submit-hook>"}

var (
	reminderRe = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	commandRe  = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>`)
	argsRe     = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
	bashRe     = regexp.MustCompile(`(?s)<bash-input>(.*?)</bash-input>`)
)

// claudeUserText is what a person typed: reminders taken out, a slash
// command as "/name args", a shell command as "! cmd"; "" for text Claude
// Code wrote itself.
func claudeUserText(t string) string {
	t = strings.TrimSpace(reminderRe.ReplaceAllString(t, ""))
	for _, n := range claudeNoise {
		if strings.HasPrefix(t, n) {
			return ""
		}
	}
	if m := commandRe.FindStringSubmatch(t); m != nil {
		cmd := strings.TrimSpace(m[1])
		if a := argsRe.FindStringSubmatch(t); a != nil && strings.TrimSpace(a[1]) != "" {
			cmd += " " + strings.TrimSpace(a[1])
		}
		return cmd
	}
	if m := bashRe.FindStringSubmatch(t); m != nil {
		return "! " + strings.TrimSpace(m[1])
	}
	return t
}

func parseClaude(path string) (*Session, error) {
	s := &Session{}
	seq := 0
	add := func(m Message) {
		if strings.TrimSpace(m.Text) == "" && (m.Kind == "text" || m.Kind == "summary") {
			return
		}
		seq++
		m.Seq = seq
		s.Messages = append(s.Messages, m)
	}
	err := eachLine(path, func(d map[string]any) {
		switch str(d, "type") {
		case "custom-title":
			if t := str(d, "customTitle"); t != "" {
				s.Title = t
			}
		case "user", "assistant":
			if s.Project == "" {
				s.Project = str(d, "cwd")
			}
			if s.Branch == "" {
				s.Branch = str(d, "gitBranch")
			}
			if meta, _ := d["isMeta"].(bool); meta {
				return
			}
			msg, _ := d["message"].(map[string]any)
			if msg == nil {
				return
			}
			if m := str(msg, "model"); m != "" && !strings.HasPrefix(m, "<") {
				s.Model = m
			}
			t := when(d["timestamp"])
			role := str(msg, "role")
			kind := "text"
			if summary, _ := d["isCompactSummary"].(bool); summary {
				kind = "summary"
			}
			text := func(x string) string {
				switch {
				case role == "user" && kind == "text":
					return claudeUserText(x)
				case kind == "summary":
					return strings.TrimSpace(reminderRe.ReplaceAllString(x, ""))
				}
				return x
			}
			switch c := msg["content"].(type) {
			case string:
				add(Message{Role: role, Kind: kind, Text: text(c), Time: t})
			case []any:
				for _, raw := range c {
					b, _ := raw.(map[string]any)
					switch str(b, "type") {
					case "text":
						add(Message{Role: role, Kind: kind, Text: text(str(b, "text")), Time: t})
					case "tool_use":
						add(Message{Role: "assistant", Kind: "tool_call", Name: str(b, "name"), Text: clip(compact(b["input"]), maxCall), Time: t})
					case "tool_result":
						add(Message{Role: "tool", Kind: "tool_result", Text: clip(resultText(b["content"]), maxResult), Time: t})
					}
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	finish(s)
	return s, nil
}

// MARK: Codex

// codexNoise are user messages Codex adds itself.
var codexNoise = []string{"<environment_context>", "<user_instructions>", "<permissions", "<turn_aborted>", "# AGENTS.md"}

func parseCodex(path string) (*Session, error) {
	s := &Session{}
	seq := 0
	names := map[string]string{} // call id → tool name
	add := func(m Message) {
		if strings.TrimSpace(m.Text) == "" && (m.Kind == "text" || m.Kind == "summary") {
			return
		}
		seq++
		m.Seq = seq
		s.Messages = append(s.Messages, m)
	}
	err := eachLine(path, func(d map[string]any) {
		p, _ := d["payload"].(map[string]any)
		t := when(d["timestamp"])
		switch str(d, "type") {
		case "session_meta":
			if s.Project == "" {
				s.Project = str(p, "cwd")
			}
		case "turn_context":
			if m := str(p, "model"); m != "" {
				s.Model = m
			}
			if s.Project == "" {
				s.Project = str(p, "cwd")
			}
		case "response_item":
			switch str(p, "type") {
			case "message":
				role := str(p, "role")
				if role != "user" && role != "assistant" {
					return
				}
				items, _ := p["content"].([]any)
				for _, raw := range items {
					c, _ := raw.(map[string]any)
					text := str(c, "text")
					if role == "user" {
						for _, n := range codexNoise {
							if strings.HasPrefix(strings.TrimSpace(text), n) {
								text = ""
							}
						}
					}
					add(Message{Role: role, Kind: "text", Text: text, Time: t})
				}
			case "function_call", "custom_tool_call":
				name := str(p, "name")
				names[str(p, "call_id")] = name
				in := p["arguments"]
				if in == nil {
					in = p["input"]
				}
				add(Message{Role: "assistant", Kind: "tool_call", Name: name, Text: clip(compact(in), maxCall), Time: t})
			case "function_call_output", "custom_tool_call_output":
				out := p["output"]
				if m, ok := out.(map[string]any); ok && m["content"] != nil {
					out = m["content"]
				}
				add(Message{Role: "tool", Kind: "tool_result", Name: names[str(p, "call_id")], Text: clip(resultText(out), maxResult), Time: t})
			}
		}
	})
	if err != nil {
		return nil, err
	}
	finish(s)
	return s, nil
}
