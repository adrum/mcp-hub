package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitRepo makes a git repository holding skills, as a source to install
// from by URL.
func gitRepo(t *testing.T, dir string, skills ...string) {
	t.Helper()
	for _, s := range skills {
		writeSkill(t, filepath.Join(dir, "skills", s), s, "Skill "+s+".", "# "+s+"\n")
	}
	git(t, dir, "init", "-q")
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "skills")
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func installed(e *env) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, s := range dig(e.cli("skills"), "installed").([]any) {
		m := s.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

func agentsOf(m map[string]any) []string {
	var out []string
	for _, a := range m["agents"].([]any) {
		out = append(out, a.(string))
	}
	return out
}

// skills add/update/remove install into the npx skills layout, record the
// source, link Claude Code, and the hub serves what's installed.
func TestSkillsManagerInstallsUpdatesAndRemoves(t *testing.T) {
	e := newEnv(t)
	repo := filepath.Join(e.root, "repo")
	gitRepo(t, repo, "alpha", "beta")
	url := "file://" + repo
	e.writeConfig(e.fake("echo", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()

	// A preview lists without installing.
	preview := e.cli("skills", "add", url, "--list")
	if got := names(preview["found"]); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatal(preview)
	}
	if _, err := os.Stat(filepath.Join(e.userHome(), ".agents/skills/alpha")); err == nil {
		t.Fatal("the preview installed something")
	}
	// Several skills need --skill or --all.
	if r := e.cli("skills", "add", url); r["error"] == nil {
		t.Fatal(r)
	}
	add := e.cli("skills", "add", url, "--skill", "alpha")
	if add["exitError"] != nil || dig(add, "results", 0, "status") != "installed" {
		t.Fatal(add)
	}
	canonical := filepath.Join(e.userHome(), ".agents/skills/alpha")
	if _, err := os.Stat(filepath.Join(canonical, "SKILL.md")); err != nil {
		t.Fatal("not installed")
	}
	link, err := os.Readlink(filepath.Join(e.userHome(), ".claude/skills/alpha"))
	if err != nil || link != "../../.agents/skills/alpha" {
		t.Fatalf("claude link %q %v", link, err)
	}
	var lock map[string]any
	b, _ := os.ReadFile(filepath.Join(e.userHome(), ".agents/.skill-lock.json"))
	json.Unmarshal(b, &lock)
	if dig(lock, "skills", "alpha", "sourceUrl") != url || dig(lock, "skills", "alpha", "commit") == nil {
		t.Fatal(lock)
	}
	got := installed(e)
	if a := agentsOf(got["alpha"]); !slices.Equal(a, []string{"claude-code", "codex", "hub"}) || got["alpha"]["kind"] != "source" {
		t.Fatal(got["alpha"])
	}
	// The hub serves it over MCP.
	waitFor(t, "the hub to serve alpha", func() bool { return slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })

	// Per agent: off for Claude Code and the hub, on again.
	if r := e.cli("skills", "set", "alpha", "--claude-code", "off", "--hub", "off"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if _, err := os.Lstat(filepath.Join(e.userHome(), ".claude/skills/alpha")); err == nil {
		t.Fatal("still linked")
	}
	waitFor(t, "the hub to stop serving alpha", func() bool { return !slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
	if a := agentsOf(installed(e)["alpha"]); !slices.Equal(a, []string{"codex"}) {
		t.Fatal(a)
	}
	e.cli("skills", "set", "alpha", "--claude-code", "on", "--hub", "on")
	if a := agentsOf(installed(e)["alpha"]); !slices.Equal(a, []string{"claude-code", "codex", "hub"}) {
		t.Fatal(a)
	}

	// Update picks up a new commit.
	if r := e.cli("skills", "update"); dig(r, "results", 0, "status") != "unchanged" {
		t.Fatal(r)
	}
	os.WriteFile(filepath.Join(repo, "skills/alpha/extra.md"), []byte("more\n"), 0o644)
	git(t, repo, "add", ".")
	git(t, repo, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "more")
	if r := e.cli("skills", "update", "alpha"); dig(r, "results", 0, "status") != "updated" {
		t.Fatal(r)
	}
	if _, err := os.Stat(filepath.Join(canonical, "extra.md")); err != nil {
		t.Fatal("update didn't copy the new file")
	}

	// A skill put there by hand isn't overwritten or removed.
	writeSkill(t, filepath.Join(e.userHome(), ".agents/skills/beta"), "beta", "Mine.", "")
	if r := e.cli("skills", "add", url, "--skill", "beta"); r["error"] == nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "remove", "beta"); r["error"] == nil {
		t.Fatal(r)
	}
	if installed(e)["beta"]["kind"] != "local" {
		t.Fatal(installed(e)["beta"])
	}

	// Remove takes the folder, the link and the lock entry.
	if r := e.cli("skills", "remove", "alpha"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if _, err := os.Stat(canonical); err == nil {
		t.Fatal("folder left")
	}
	if _, err := os.Lstat(filepath.Join(e.userHome(), ".claude/skills/alpha")); err == nil {
		t.Fatal("link left")
	}
	b, _ = os.ReadFile(filepath.Join(e.userHome(), ".agents/.skill-lock.json"))
	if strings.Contains(string(b), `"alpha"`) {
		t.Fatal("lock entry left")
	}
	waitFor(t, "the hub to drop alpha", func() bool { return !slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
}

// A folder source installs without a hub, and only for the agents asked.
func TestSkillsManagerFolderSourceWithoutAHub(t *testing.T) {
	e := newEnv(t)
	src := filepath.Join(e.root, "my-skill")
	writeSkill(t, src, "my-skill", "Mine.", "# Mine\n")
	r := e.cli("skills", "add", src, "--agent", "codex")
	if r["exitError"] != nil {
		t.Fatal(r)
	}
	got := installed(e)["my-skill"]
	if a := agentsOf(got); !slices.Equal(a, []string{"codex"}) || got["source"] != src {
		t.Fatal(got)
	}
	if _, err := os.Lstat(filepath.Join(e.userHome(), ".claude/skills/my-skill")); err == nil {
		t.Fatal("linked for Claude Code without asking")
	}
	if r := e.cli("skills", "add", src, "--agent", "cursor"); r["error"] == nil {
		t.Fatal(r)
	}
}

// check finds updates without applying them; --enabled turns a skill off
// everywhere; share stops and starts the hub serving installed skills.
func TestSkillsCheckEnableAndShare(t *testing.T) {
	e := newEnv(t)
	os.MkdirAll(filepath.Join(e.userHome(), ".claude"), 0o755)
	repo := filepath.Join(e.root, "repo")
	gitRepo(t, repo, "alpha")
	url := "file://" + repo
	e.writeConfig(e.fake("echo", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	e.cli("skills", "add", url)
	waitFor(t, "alpha served", func() bool { return slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
	rep := e.cli("skills")
	if rep["shared"] != true || installed(e)["alpha"]["enabled"] != true || installed(e)["alpha"]["toggleable"] != true {
		t.Fatal(rep)
	}

	if r := e.cli("skills", "check"); dig(r, "results", 0, "status") != "unchanged" {
		t.Fatal(r)
	}
	os.WriteFile(filepath.Join(repo, "skills/alpha/more.md"), []byte("more\n"), 0o644)
	git(t, repo, "add", ".")
	git(t, repo, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "more")
	if r := e.cli("skills", "check"); dig(r, "results", 0, "status") != "available" {
		t.Fatal(r)
	}
	if _, err := os.Stat(filepath.Join(e.userHome(), ".agents/skills/alpha/more.md")); err == nil {
		t.Fatal("check installed the update")
	}

	e.cli("skills", "set", "alpha", "--enabled", "off")
	if got := installed(e)["alpha"]; got["enabled"] != false || slices.Contains(agentsOf(got), "claude-code") {
		t.Fatal(got)
	}
	waitFor(t, "alpha off", func() bool { return !slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
	e.cli("skills", "set", "alpha", "--enabled", "on")
	if got := installed(e)["alpha"]; got["enabled"] != true || !slices.Contains(agentsOf(got), "claude-code") {
		t.Fatal(got)
	}

	e.cli("skills", "share", "off")
	waitFor(t, "sharing off", func() bool { return len(allSkills(t, s)) == 0 })
	if e.cli("skills")["shared"] != false {
		t.Fatal("still shared")
	}
	e.cli("skills", "share", "on")
	waitFor(t, "sharing on", func() bool { return slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
}
