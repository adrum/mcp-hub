//go:build !windows

package e2e

import (
	"encoding/json"
	"fmt"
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

func (e *env) store(name string) string { return filepath.Join(e.home(), "Data", "skills", name) }

func linkTarget(t *testing.T, p string) string {
	t.Helper()
	dest, err := os.Readlink(p)
	if err != nil {
		t.Fatalf("%s isn't a link: %v", p, err)
	}
	return dest
}

// skills add/update/remove: files in MCP Hub's store, symlinks where agents
// look, the source in npx skills' lock, and the hub serving only what's
// asked.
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
	if _, err := os.Stat(e.store("alpha")); err == nil {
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
	if _, err := os.Stat(filepath.Join(e.store("alpha"), "SKILL.md")); err != nil {
		t.Fatal("not in the store")
	}
	for _, dir := range []string{".claude/skills", ".agents/skills"} {
		if got := linkTarget(t, filepath.Join(e.userHome(), dir, "alpha")); got != e.store("alpha") {
			t.Fatalf("%s links to %q", dir, got)
		}
	}
	var lock map[string]any
	b, _ := os.ReadFile(filepath.Join(e.userHome(), ".agents/.skill-lock.json"))
	json.Unmarshal(b, &lock)
	if dig(lock, "skills", "alpha", "sourceUrl") != url || dig(lock, "skills", "alpha", "commit") == nil {
		t.Fatal(lock)
	}
	got := installed(e)["alpha"]
	if !slices.Equal(agentsOf(got), []string{"claude-code", "agents"}) || got["managed"] != true || got["kind"] != "source" || got["hub"] != false {
		t.Fatal(got)
	}
	// Not served by the hub until asked.
	if slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") {
		t.Fatal("served without asking")
	}
	e.cli("skills", "set", "alpha", "--hub", "on")
	waitFor(t, "the hub to serve alpha", func() bool { return slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
	if installed(e)["alpha"]["hub"] != true {
		t.Fatal("hub flag")
	}

	// Per agent: links off and on.
	if r := e.cli("skills", "set", "alpha", "--claude-code", "off", "--agents", "off"); r["exitError"] != nil {
		t.Fatal(r)
	}
	for _, dir := range []string{".claude/skills", ".agents/skills"} {
		if _, err := os.Lstat(filepath.Join(e.userHome(), dir, "alpha")); err == nil {
			t.Fatalf("still linked in %s", dir)
		}
	}
	if a := agentsOf(installed(e)["alpha"]); !slices.Equal(a, []string{"hub"}) {
		t.Fatal(a)
	}
	e.cli("skills", "set", "alpha", "--enabled", "off")
	waitFor(t, "alpha off everywhere", func() bool { return !slices.Contains(uris(allSkills(t, s)), "skill://alpha/SKILL.md") })
	e.cli("skills", "set", "alpha", "--enabled", "on")
	if a := agentsOf(installed(e)["alpha"]); !slices.Equal(a, []string{"claude-code", "agents"}) {
		t.Fatal(a)
	}

	// Check, then update, a new commit.
	if r := e.cli("skills", "check"); dig(r, "results", 0, "status") != "unchanged" {
		t.Fatal(r)
	}
	os.WriteFile(filepath.Join(repo, "skills/alpha/extra.md"), []byte("more\n"), 0o644)
	git(t, repo, "add", ".")
	git(t, repo, "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "more")
	r := e.cli("skills", "check")
	if dig(r, "results", 0, "status") != "available" {
		t.Fatal(r)
	}
	if from, to := dig(r, "results", 0, "from"), dig(r, "results", 0, "to"); from == nil || to == nil || from == to {
		t.Fatalf("commits: %v → %v", from, to)
	}
	if _, err := os.Stat(filepath.Join(e.store("alpha"), "extra.md")); err == nil {
		t.Fatal("check installed the update")
	}
	if r := e.cli("skills", "update", "alpha"); dig(r, "results", 0, "status") != "updated" {
		t.Fatal(r)
	}
	if _, err := os.Stat(filepath.Join(e.userHome(), ".claude/skills/alpha/extra.md")); err != nil {
		t.Fatal("the update didn't reach the linked folder")
	}

	// A skill put there by hand blocks an install of the same name, and
	// isn't removed.
	writeSkill(t, filepath.Join(e.userHome(), ".agents/skills/beta"), "beta", "Mine.", "")
	if r := e.cli("skills", "add", url, "--skill", "beta"); r["error"] == nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "remove", "beta"); r["error"] == nil {
		t.Fatal(r)
	}
	if got := installed(e)["beta"]; got["kind"] != "local" || got["managed"] != false || got["agentsFolder"] != "folder" {
		t.Fatal(got)
	}

	// Remove takes the store copy, the links and the lock entry.
	if r := e.cli("skills", "remove", "alpha"); r["exitError"] != nil {
		t.Fatal(r)
	}
	for _, p := range []string{e.store("alpha"), filepath.Join(e.userHome(), ".claude/skills/alpha"), filepath.Join(e.userHome(), ".agents/skills/alpha")} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s left behind", p)
		}
	}
	b, _ = os.ReadFile(filepath.Join(e.userHome(), ".agents/.skill-lock.json"))
	if strings.Contains(string(b), `"alpha"`) {
		t.Fatal("lock entry left")
	}
}

// A folder source installs without a hub, and only for the agents asked.
func TestSkillsManagerFolderSourceWithoutAHub(t *testing.T) {
	e := newEnv(t)
	src := filepath.Join(e.root, "my-skill")
	writeSkill(t, src, "my-skill", "Mine.", "# Mine\n")
	if r := e.cli("skills", "add", src, "--agent", "codex"); r["exitError"] != nil {
		t.Fatal(r)
	}
	got := installed(e)["my-skill"]
	if a := agentsOf(got); !slices.Equal(a, []string{"agents"}) || got["source"] != src {
		t.Fatal(got)
	}
	if _, err := os.Lstat(filepath.Join(e.userHome(), ".claude/skills/my-skill")); err == nil {
		t.Fatal("linked for Claude Code without asking")
	}
	if r := e.cli("skills", "add", src, "--agent", "cursor"); r["error"] == nil {
		t.Fatal(r)
	}
}

// manage moves real folders (as npx skills leaves them) into the store and
// links them back, keeping their source for updates.
func TestSkillsManageAdoptsAgentFolders(t *testing.T) {
	e := newEnv(t)
	// npx skills' layout: a real folder in ~/.agents/skills, a link from
	// ~/.claude/skills, and its lock entry.
	writeSkill(t, filepath.Join(e.userHome(), ".agents/skills/npx-one"), "npx-one", "From npx.", "")
	os.MkdirAll(filepath.Join(e.userHome(), ".claude/skills"), 0o755)
	os.Symlink("../../.agents/skills/npx-one", filepath.Join(e.userHome(), ".claude/skills/npx-one"))
	os.WriteFile(filepath.Join(e.userHome(), ".agents/.skill-lock.json"), []byte(`{"version":3,"skills":{"npx-one":{"source":"o/r","sourceType":"github","sourceUrl":"https://github.com/o/r.git"}}}`), 0o644)
	// A real folder straight in ~/.claude/skills.
	writeSkill(t, filepath.Join(e.userHome(), ".claude/skills/mine"), "mine", "By hand.", "")

	before := installed(e)
	if before["npx-one"]["managed"] != false || before["mine"]["claude"] != "folder" {
		t.Fatal(before)
	}
	r := e.cli("skills", "manage", "--all", "-y")
	if r["exitError"] != nil || len(r["results"].([]any)) != 2 {
		t.Fatal(r)
	}
	after := installed(e)
	for _, n := range []string{"npx-one", "mine"} {
		if after[n]["managed"] != true {
			t.Fatal(after[n])
		}
	}
	if got := linkTarget(t, filepath.Join(e.userHome(), ".agents/skills/npx-one")); got != e.store("npx-one") {
		t.Fatal(got)
	}
	if got := linkTarget(t, filepath.Join(e.userHome(), ".claude/skills/npx-one")); got != e.store("npx-one") {
		t.Fatalf("claude link %q", got)
	}
	if got := linkTarget(t, filepath.Join(e.userHome(), ".claude/skills/mine")); got != e.store("mine") {
		t.Fatal(got)
	}
	if after["npx-one"]["kind"] != "source" || after["npx-one"]["source"] != "o/r" {
		t.Fatal(after["npx-one"])
	}
	if !slices.Equal(agentsOf(after["mine"]), []string{"claude-code"}) {
		t.Fatal(agentsOf(after["mine"]))
	}
	// Now it can reach other agents too.
	e.cli("skills", "set", "mine", "--agents", "on")
	if !slices.Equal(agentsOf(installed(e)["mine"]), []string{"claude-code", "agents"}) {
		t.Fatal("agents link")
	}
	if r := e.cli("skills", "manage", "mine"); r["error"] == nil {
		t.Fatal("managed twice")
	}
}

// A skill with its own copy in both agents' folders: identical copies
// become one; different ones need a choice, and the other copy goes to the
// Trash.
func TestSkillsManageTwoCopies(t *testing.T) {
	e := newEnv(t)
	for _, dir := range []string{".agents/skills", ".claude/skills"} {
		writeSkill(t, filepath.Join(e.userHome(), dir, "same"), "same", "Same.", "same\n")
	}
	writeSkill(t, filepath.Join(e.userHome(), ".agents/skills/differ"), "differ", "Old.", "agents copy\n")
	writeSkill(t, filepath.Join(e.userHome(), ".claude/skills/differ"), "differ", "New.", "claude copy\n")

	got := installed(e)
	if got["same"]["copies"] != nil || got["differ"]["copies"] == nil {
		t.Fatal(got["same"], got["differ"])
	}
	// --all skips the one that needs a choice.
	r := e.cli("skills", "manage", "--all", "-y")
	if r["exitError"] != nil || len(r["results"].([]any)) != 1 || dig(r, "results", 0, "name") != "same" {
		t.Fatal(r)
	}
	if installed(e)["same"]["managed"] != true {
		t.Fatal("same not managed")
	}
	if fails := e.cli("skills", "manage", "differ"); !strings.Contains(fmt.Sprint(fails["error"]), "two different copies") {
		t.Fatal(fails)
	}
	if r := e.cli("skills", "manage", "differ", "--keep", "claude", "-y"); r["exitError"] != nil {
		t.Fatal(r)
	}
	body, _ := os.ReadFile(filepath.Join(e.store("differ"), "SKILL.md"))
	if !strings.Contains(string(body), "claude copy") {
		t.Fatal("kept the wrong copy")
	}
	for _, dir := range []string{".agents/skills", ".claude/skills"} {
		if got := linkTarget(t, filepath.Join(e.userHome(), dir, "differ")); got != e.store("differ") {
			t.Fatalf("%s: %q", dir, got)
		}
	}
	trashed, _ := os.ReadFile(filepath.Join(e.userHome(), ".Trash/differ/SKILL.md"))
	if !strings.Contains(string(trashed), "agents copy") {
		t.Fatal("the other copy isn't in the Trash")
	}
}

// skills store npx keeps managed skills in ~/.agents/skills, as npx skills
// does: switching moves them over and repoints Claude Code's links, new
// installs land there, and switching back moves them into MCP Hub's store.
func TestSkillsStoreFollowsNpxSkillsLayout(t *testing.T) {
	e := newEnv(t)
	repo := filepath.Join(e.root, "repo")
	gitRepo(t, repo, "alpha", "beta")
	url := "file://" + repo
	agentsDir := filepath.Join(e.userHome(), ".agents", "skills")
	claudeDir := filepath.Join(e.userHome(), ".claude", "skills")
	os.MkdirAll(claudeDir, 0o755)

	if r := e.cli("skills", "add", url, "--skill", "alpha"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if show := e.cli("skills", "show", "alpha"); !strings.Contains(fmt.Sprint(show["content"]), "# alpha") || show["files"] == nil {
		t.Fatalf("skills show: %v", show)
	}
	if r := e.cli("skills", "show", "nope"); r["error"] == nil {
		t.Fatal(r)
	}
	if got := dig(e.cli("skills", "store"), "store"); got != "hub" {
		t.Fatalf("default store: %v", got)
	}
	if r := e.cli("skills", "store", "npx"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if fi, err := os.Lstat(filepath.Join(agentsDir, "alpha")); err != nil || !fi.IsDir() {
		t.Fatalf("alpha isn't a folder in ~/.agents/skills: %v", err)
	}
	if got := linkTarget(t, filepath.Join(claudeDir, "alpha")); got != filepath.Join(agentsDir, "alpha") {
		t.Fatalf("Claude Code's link: %s", got)
	}
	if _, err := os.Stat(e.store("alpha")); err == nil {
		t.Fatal("still in MCP Hub's store")
	}

	// New installs land in ~/.agents/skills; the agents folder can't be
	// unlinked, Claude Code's can.
	if r := e.cli("skills", "add", url, "--skill", "beta"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if fi, err := os.Lstat(filepath.Join(agentsDir, "beta")); err != nil || !fi.IsDir() {
		t.Fatal("beta isn't a folder in ~/.agents/skills")
	}
	inst := installed(e)
	if inst["beta"]["managed"] != true || !slices.Contains(agentsOf(inst["beta"]), "claude-code") {
		t.Fatalf("beta: %v", inst["beta"])
	}
	if r := e.cli("skills", "set", "beta", "--agents", "off"); r["exitError"] == nil {
		t.Fatal("unlinked the folder that holds the skill")
	}
	if r := e.cli("skills", "set", "beta", "--claude-code", "off"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if _, err := os.Lstat(filepath.Join(claudeDir, "beta")); err == nil {
		t.Fatal("Claude Code's link stayed")
	}
	if r := e.cli("skills", "update"); r["exitError"] != nil {
		t.Fatalf("update in the npx layout: %v", r)
	}
	if rep := e.cli("skills"); dig(rep, "storeKind") != "npx" {
		t.Fatalf("report: %v", dig(rep, "storeKind"))
	}

	// Back to the hub's store: folders move, links follow.
	if r := e.cli("skills", "store", "hub"); r["exitError"] != nil {
		t.Fatal(r)
	}
	for _, n := range []string{"alpha", "beta"} {
		if _, err := os.Stat(filepath.Join(e.store(n), "SKILL.md")); err != nil {
			t.Fatalf("%s isn't in MCP Hub's store", n)
		}
		if got := linkTarget(t, filepath.Join(agentsDir, n)); got != e.store(n) {
			t.Fatalf("%s agents link: %s", n, got)
		}
	}
	if got := linkTarget(t, filepath.Join(claudeDir, "alpha")); got != e.store("alpha") {
		t.Fatalf("Claude Code's link after moving back: %s", got)
	}
	if r := e.cli("skills", "update"); r["exitError"] != nil {
		t.Fatal(r)
	}
}

// skills set --hub only reports what it did; errors come back as JSON;
// a skill linked from another MCP Hub's store shows as such and moves into
// this one; a different copy in this store and an agent's folder needs
// --keep store|agent.
func TestSkillsStoresAndErrorsForEmbedders(t *testing.T) {
	e := newEnv(t)
	repo := filepath.Join(e.root, "repo")
	gitRepo(t, repo, "alpha")
	e.writeConfig(e.fake("echo", []string{"echo"}))
	e.startDaemon()
	if r := e.cli("skills", "add", "file://"+repo, "--skill", "alpha"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "set", "alpha", "--hub", "on"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if got := installed(e)["alpha"]; got["hub"] != true || got["managed"] != true || got["store"] != "this" {
		t.Fatalf("alpha after --hub on: %v", got)
	}

	// A missing skill is an error, as JSON on stdout.
	out, err := e.cliRaw("--json", "skills", "set", "nope", "--hub", "on")
	var v map[string]any
	if err == nil || json.Unmarshal(out, &v) != nil || !strings.Contains(fmt.Sprint(v["error"]), "nope") {
		t.Fatalf("err %v, out %s", err, out)
	}
	if out, _ := e.cliRaw("--json", "servers", "show"); !strings.HasPrefix(strings.TrimSpace(string(out)), "{") {
		t.Fatalf("argument error isn't JSON: %s", out)
	}

	// Linked from another MCP Hub's store (the standalone app's, say).
	other := filepath.Join(e.root, "otherapp", "mcp-hub", "Data", "skills", "beta")
	writeSkill(t, other, "beta", "Beta.", "# beta\n")
	agentsDir := filepath.Join(e.userHome(), ".agents", "skills")
	claudeDir := filepath.Join(e.userHome(), ".claude", "skills")
	os.MkdirAll(claudeDir, 0o755)
	os.Symlink(other, filepath.Join(agentsDir, "beta"))
	os.Symlink(other, filepath.Join(claudeDir, "beta"))
	got := installed(e)["beta"]
	if got["managed"] != false || got["store"] != "other" || !strings.HasSuffix(fmt.Sprint(got["path"]), "/beta") {
		t.Fatalf("beta: %v", got)
	}
	if r := e.cli("skills", "set", "beta", "--agents", "off"); r["error"] == nil {
		t.Fatal("set worked on another store's skill")
	}
	if r := e.cli("skills", "manage", "beta", "-y"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if got := installed(e)["beta"]; got["managed"] != true || got["store"] != "this" {
		t.Fatalf("beta after manage: %v", got)
	}
	for _, d := range []string{agentsDir, claudeDir} {
		if linkTarget(t, filepath.Join(d, "beta")) != e.store("beta") {
			t.Fatalf("%s/beta doesn't link to the store", d)
		}
	}

	// A different copy in an agent's folder: --keep agent wins.
	os.Remove(filepath.Join(claudeDir, "alpha"))
	writeSkill(t, filepath.Join(claudeDir, "alpha"), "alpha", "Edited alpha.", "# alpha edited\n")
	if r := e.cli("skills", "manage", "alpha", "-y"); r["error"] == nil {
		t.Fatal("managed a conflicting copy without --keep")
	}
	if r := e.cli("skills", "manage", "alpha", "--keep", "agent", "-y"); r["exitError"] != nil || len(r["results"].([]any)) != 1 {
		t.Fatal(r)
	}
	b, _ := os.ReadFile(filepath.Join(e.store("alpha"), "SKILL.md"))
	if !strings.Contains(string(b), "edited") || linkTarget(t, filepath.Join(claudeDir, "alpha")) != e.store("alpha") {
		t.Fatalf("store copy: %s", b)
	}
}
