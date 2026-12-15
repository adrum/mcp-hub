//go:build !windows

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchResumesAcrossAgents(t *testing.T) {
	e := newEnv(t)
	proj := filepath.Join(e.root, "proj")
	os.MkdirAll(proj, 0o755)
	proj, _ = filepath.EvalSymlinks(proj)
	bin := filepath.Join(e.userHome(), ".local", "bin")
	os.MkdirAll(bin, 0o755)
	record := filepath.Join(e.root, "launched")
	for _, name := range []string{"claude", "codex", "opencode"} {
		script := "#!/bin/sh\n{ echo \"$(basename \"$0\") in $(pwd)\"; for a in \"$@\"; do echo \"arg: $a\"; done; } > " + record + "\n"
		os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755)
	}
	dir := filepath.Join(e.userHome(), ".claude", "projects", "-proj")
	os.MkdirAll(dir, 0o700)
	transcript := `{"type":"user","cwd":"` + proj + `","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"Make the sitemap include blog posts"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Blog posts are in the sitemap now; next is the RSS feed."}]}}
`
	os.WriteFile(filepath.Join(dir, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl"), []byte(transcript), 0o600)

	run := func(args ...string) (string, string, error) {
		os.Remove(record)
		cmd := exec.Command(e.hub(), args...)
		cmd.Env, cmd.Dir = e.environ(), proj
		out, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(record)
		return string(got), string(out), err
	}

	// Without history, plain starts still work; resuming says what to do.
	if got, _, err := run("codex", "--model", "gpt-6"); err != nil || got != "codex in "+proj+"\narg: --model\narg: gpt-6\n" {
		t.Fatalf("plain start: %q %v", got, err)
	}
	if _, out, err := run("claude", "-c"); err == nil || !strings.Contains(out, "history enable") {
		t.Fatalf("resume with history off: %s %v", out, err)
	}
	e.cli("history", "enable")

	// The same agent resumes natively.
	got, out, err := run("claude", "-c")
	if err != nil || got != "claude in "+proj+"\narg: --resume\narg: aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee\n" {
		t.Fatalf("claude -c: %q %s %v", got, out, err)
	}
	// Another agent gets the conversation as its first prompt.
	got, out, err = run("codex", "-c")
	if err != nil || !strings.HasPrefix(got, "codex in "+proj+"\narg: I'm continuing a session I had with Claude Code") ||
		!strings.Contains(got, "Me: Make the sitemap include blog posts") || !strings.Contains(got, "Claude Code: Blog posts are in the sitemap now") {
		t.Fatalf("codex -c: %q %s %v", got, out, err)
	}
	got, _, err = run("opencode", "-r", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "--auto")
	if err != nil || !strings.HasPrefix(got, "opencode in "+proj+"\narg: --auto\narg: --prompt\narg: I'm continuing") {
		t.Fatalf("opencode -r ID: %q %v", got, err)
	}
	// Words search; one match resumes it.
	got, _, err = run("claude", "-r", "sitemap")
	if err != nil || !strings.Contains(got, "arg: --resume") {
		t.Fatalf("claude -r words: %q %v", got, err)
	}
	if _, out, err := run("claude", "-r", "kubernetes"); err == nil || !strings.Contains(out, "no session") {
		t.Fatalf("no match: %s %v", out, err)
	}
	if out, _, err := run("codex", "-c", "--print-prompt"); err != nil || out != "" {
		t.Fatalf("--print-prompt started the agent: %q %v", out, err)
	}
}
