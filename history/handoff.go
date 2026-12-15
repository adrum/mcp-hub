package history

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// AgentTitles are the agents' names as people know them.
var AgentTitles = map[string]string{ClaudeCode: "Claude Code", Codex: "Codex", OpenCode: "OpenCode"}

// Handoff is a first prompt that lets another agent pick up a session: who
// it was, then the conversation, newest kept when it doesn't all fit in
// budget characters. withTools says the agent has the history_get tool.
func Handoff(t *Transcript, budget int, withTools bool) string {
	var head strings.Builder
	agent := AgentTitles[t.Agent]
	if agent == "" {
		agent = t.Agent
	}
	fmt.Fprintf(&head, "I'm continuing a session I had with %s in %s, last active %s", agent, t.Project, time.Unix(t.Ended, 0).Format("Jan 2, 2006 at 15:04"))
	if t.Title != "" {
		fmt.Fprintf(&head, " (%q)", t.Title)
	}
	head.WriteString(". Here is that conversation; tool calls are shortened and their output left out")
	if withTools {
		fmt.Fprintf(&head, ", and history_get with id %s reads all of it", t.ID)
	}
	head.WriteString(".\n\nRead it, check the project's current state where it matters, then tell me in a few lines where things stand and what was about to happen next. Don't change anything until I say so.\n\n<previous-session>\n")

	// The anchor is the latest summary of an earlier part, or else the
	// first request; tool calls in a row share a line.
	anchor := -1
	for i, m := range t.Messages {
		if m.Kind == "summary" || anchor < 0 && m.Role == "user" && m.Kind == "text" {
			anchor = i
		}
	}
	var lines []string
	var calls []string
	flush := func() {
		if len(calls) == 0 {
			return
		}
		shown := calls
		more := ""
		if len(shown) > 3 {
			shown, more = shown[len(shown)-3:], fmt.Sprintf("%d earlier steps; ", len(calls)-3)
		}
		lines = append(lines, "  ("+more+strings.Join(shown, "; ")+")")
		calls = nil
	}
	firstLine := ""
	for i, m := range t.Messages {
		if i < anchor {
			continue
		}
		if m.Kind == "tool_call" {
			calls = append(calls, m.Name+": "+clip(strings.Join(strings.Fields(toolGist(m.Text)), " "), 120))
			continue
		}
		if m.Kind == "tool_result" {
			continue
		}
		flush()
		var line string
		switch {
		case m.Kind == "summary":
			line = "[Summary of the earlier conversation]\n" + m.Text
		case m.Role == "user":
			line = "Me: " + m.Text
		default:
			line = agent + ": " + m.Text
		}
		if i == anchor {
			firstLine = line
			continue
		}
		lines = append(lines, line)
	}
	flush()
	lines = append([]string{firstLine}, lines...)
	// Keep the first request and as much of the end as fits.
	used := head.Len()
	var tail []string
	first := ""
	if len(lines) > 0 {
		first = clip(lines[0], budget/4)
		used += len(first)
	}
	cut := false
	for i := len(lines) - 1; i > 0; i-- {
		if used+len(lines[i])+1 > budget {
			cut = true
			break
		}
		used += len(lines[i]) + 1
		tail = append(tail, lines[i])
	}
	var b strings.Builder
	b.WriteString(head.String())
	b.WriteString(first)
	b.WriteString("\n")
	if cut {
		b.WriteString("\n[… earlier messages left out …]\n\n")
	}
	for i := len(tail) - 1; i >= 0; i-- {
		b.WriteString(tail[i])
		b.WriteString("\n")
	}
	b.WriteString("</previous-session>\n")
	return b.String()
}

// toolGist is the telling part of a tool call's input: its description,
// command, path or query when it has one.
func toolGist(input string) string {
	var m map[string]any
	if json.Unmarshal([]byte(input), &m) == nil {
		for _, k := range gistKeys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return input
	}
	// Shortened input isn't JSON any more: find the key in the text.
	for _, k := range gistKeys {
		re := regexp.MustCompile(`"` + k + `"\s*:\s*"((?:[^"\\]|\\.)*)`)
		if sub := re.FindStringSubmatch(input); sub != nil {
			var v string
			if json.Unmarshal([]byte(`"`+sub[1]+`"`), &v) == nil {
				return v
			}
			return sub[1]
		}
	}
	return input
}

var gistKeys = []string{"description", "command", "cmd", "file_path", "path", "pattern", "query", "url", "prompt"}
