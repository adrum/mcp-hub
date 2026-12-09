// Package skills is mcp-hub's skills manager: a Go take on the open skills
// CLI (npx skills), sharing its layout so the two interoperate. Each skill
// lives in ~/.agents/skills/<name> (which Codex reads), Claude Code gets a
// relative symlink to it from ~/.claude/skills/<name>, and
// ~/.agents/.skill-lock.json records where it came from so it can be
// updated. The hub serves the same folder over MCP to every session.
//
// Adapted from Butler's skill manager, which uses the same layout.
package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/austindrummond/mcp-hub/config"
	"github.com/austindrummond/mcp-hub/protocol"
)

// Agents a skill can be installed for.
const (
	AgentClaude = "claude-code"
	AgentCodex  = "codex"
	AgentHub    = "hub"
)

// AllAgents are the agents `add` installs for by default.
var AllAgents = []string{AgentClaude, AgentCodex, AgentHub}

// Home holds the managed folders: canonical (~/.agents/skills), the Claude
// Code folder that links to it, and the lock file.
type Home struct {
	Canonical string `json:"canonical"`
	Claude    string `json:"claude"`
	Lock      string `json:"lock"`
}

// DefaultHome is the npx skills layout under the user's home folder.
func DefaultHome() Home {
	h := config.Home()
	return Home{
		Canonical: filepath.Join(h, ".agents", "skills"),
		Claude:    filepath.Join(h, ".claude", "skills"),
		Lock:      filepath.Join(h, ".agents", ".skill-lock.json"),
	}
}

// HubFolder is how the hub's config names the canonical folder.
func (h Home) HubFolder() string { return config.Tilde(h.Canonical) }

const stagingSuffix = ".mcp-hub-new"

// Source is where skills come from: a GitHub owner/repo, any git URL, or a
// local folder.
type Source struct {
	Display, Type, URL string // Type: github | git | local
}

var githubRepoRE = regexp.MustCompile(`^(?:https?://github\.com/)?([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// ParseSource reads owner/repo, a GitHub URL, any git URL or a folder.
func ParseSource(arg string) (Source, error) {
	arg = strings.TrimSpace(arg)
	if p := config.Expand(arg, "."); arg != "" {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			abs, _ := filepath.Abs(p)
			return Source{Display: abs, Type: "local", URL: abs}, nil
		}
	}
	if strings.HasPrefix(arg, "git@") || strings.HasPrefix(arg, "ssh://") ||
		(strings.Contains(arg, "://") && !strings.Contains(arg, "github.com/")) {
		return Source{Display: arg, Type: "git", URL: arg}, nil
	}
	if m := githubRepoRE.FindStringSubmatch(arg); m != nil {
		repo := m[1] + "/" + m[2]
		return Source{Display: repo, Type: "github", URL: "https://github.com/" + repo + ".git"}, nil
	}
	return Source{}, fmt.Errorf("%q isn't a folder, a GitHub owner/repo, or a git URL", arg)
}

// fetch gets a source's files into a temporary folder (a shallow clone for
// git) and returns it, the commit it's at, and a cleanup func.
func fetch(src Source) (dir, commit string, cleanup func(), err error) {
	if src.Type == "local" {
		return src.URL, "", func() {}, nil
	}
	tmp, err := os.MkdirTemp("", "mcp-hub-skill-")
	if err != nil {
		return "", "", nil, err
	}
	cleanup = func() { os.RemoveAll(tmp) }
	cmd := exec.Command("git", "clone", "--depth", "1", "--quiet", src.URL, tmp)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("couldn't fetch %s: %s", src.Display, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("git", "-C", tmp, "rev-parse", "HEAD").Output(); err == nil {
		commit = strings.TrimSpace(string(out))
	}
	return tmp, commit, cleanup, nil
}

type found struct {
	protocol.FoundSkill
	dir string // absolute folder holding SKILL.md
}

// frontMatter reads a SKILL.md's name and description.
func frontMatter(content string) (name, description string) {
	rest, ok := strings.CutPrefix(content, "---")
	if !ok {
		return "", ""
	}
	head, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(rest, "\r"), "\n"), "\n---")
	var fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if yaml.Unmarshal([]byte(head), &fm) == nil {
		return strings.TrimSpace(fm.Name), strings.TrimSpace(fm.Description)
	}
	return "", ""
}

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// discover finds every SKILL.md in a source, a few levels deep.
func discover(root string) []found {
	var out []found
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" || strings.Count(rel, string(filepath.Separator)) >= 4 {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "SKILL.md" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		name, desc := frontMatter(string(data))
		if name == "" {
			name = filepath.Base(filepath.Dir(p))
		}
		if !validName.MatchString(name) {
			return nil
		}
		out = append(out, found{FoundSkill: protocol.FoundSkill{Name: name, Description: desc, Path: filepath.ToSlash(rel), Scripts: scripts(filepath.Dir(p))}, dir: filepath.Dir(p)})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// folderHash fingerprints a skill's files, to tell whether an update
// changed anything.
func folderHash(dir string) string {
	h := sha256.New()
	var files []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	for _, f := range files {
		rel, _ := filepath.Rel(dir, f)
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fmt.Fprintf(h, "%s\x00%d\x00", filepath.ToSlash(rel), len(data))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil // links and devices aren't part of a skill
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()|0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// scripts lists a skill's executable or script files, so the person sees
// what an agent might run before installing it.
func scripts(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		ext := strings.ToLower(filepath.Ext(p))
		if (err == nil && info.Mode()&0o111 != 0) || ext == ".sh" || ext == ".py" || ext == ".js" || ext == ".ts" || ext == ".rb" || ext == ".ps1" {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if len(out) > 6 {
		out = append(out[:6], fmt.Sprintf("and %d more", len(out)-6))
	}
	return out
}

// lock is the lock file, kept as loose JSON so fields npx skills writes and
// mcp-hub doesn't know survive a rewrite.
type lock struct {
	path string
	doc  map[string]any
}

func readLock(path string) (*lock, error) {
	l := &lock{path: path, doc: map[string]any{"version": float64(3), "skills": map[string]any{}}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &l.doc); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if _, ok := l.doc["skills"].(map[string]any); !ok {
		l.doc["skills"] = map[string]any{}
	}
	return l, nil
}

func (l *lock) skills() map[string]any { return l.doc["skills"].(map[string]any) }

func (l *lock) entry(name string) map[string]any {
	e, _ := l.skills()[name].(map[string]any)
	return e
}

func (l *lock) save() error {
	data, err := json.MarshalIndent(l.doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}

func str(e map[string]any, k string) string { s, _ := e[k].(string); return s }

// linkClaude points ~/.claude/skills/<name> at the canonical folder,
// relatively, as npx skills does. Anything else already there is left.
func linkClaude(h Home, name string) error {
	link := filepath.Join(h.Claude, name)
	rel, err := filepath.Rel(h.Claude, filepath.Join(h.Canonical, name))
	if err != nil {
		return err
	}
	if cur, err := os.Readlink(link); err == nil {
		if cur == rel || cur == filepath.Join(h.Canonical, name) {
			return nil
		}
		return fmt.Errorf("%s already links somewhere else (%s)", config.Tilde(link), cur)
	}
	if _, err := os.Lstat(link); err == nil {
		return fmt.Errorf("%s already exists and isn't a link", config.Tilde(link))
	}
	if err := os.MkdirAll(h.Claude, 0o755); err != nil {
		return err
	}
	return os.Symlink(rel, link)
}

// unlinkClaude removes ~/.claude/skills/<name> when it links to the
// canonical folder.
func unlinkClaude(h Home, name string) {
	link := filepath.Join(h.Claude, name)
	if target, err := os.Readlink(link); err == nil && filepath.Base(target) == name {
		os.Remove(link)
	}
}

// AddOptions say what to install.
type AddOptions struct {
	Source string
	// Skills to install by name; with none, a one-skill source installs it.
	Skills []string
	All    bool
	// Agents to install for (default AllAgents). The hub agent is handled by
	// the caller (it means the hub serves Home.Canonical).
	Agents []string
	// Preview lists the source's skills without installing anything.
	Preview bool
}

// CheckAgents validates agent names (and fills in the default).
func CheckAgents(agents []string) ([]string, error) {
	if len(agents) == 0 {
		return AllAgents, nil
	}
	var out []string
	for _, a := range agents {
		switch a {
		case "claude":
			a = AgentClaude
		case AgentClaude, AgentCodex, AgentHub:
		default:
			return nil, fmt.Errorf("unknown agent %q (use %s)", a, strings.Join(AllAgents, ", "))
		}
		out = append(out, a)
	}
	return out, nil
}

func pick(all []found, names []string, everything bool) ([]found, error) {
	if everything {
		return all, nil
	}
	if len(names) == 0 {
		if len(all) == 1 {
			return all, nil
		}
		return nil, fmt.Errorf("this source has %d skills; pick with --skill <name> or take them all with --all", len(all))
	}
	var picked []found
	for _, n := range names {
		var hit *found
		for i := range all {
			if all[i].Name == n {
				hit = &all[i]
			}
		}
		if hit == nil {
			return nil, fmt.Errorf("no skill named %q in this source", n)
		}
		picked = append(picked, *hit)
	}
	return picked, nil
}

// Add installs skills from a source (or, with Preview, lists them).
func Add(h Home, o AddOptions) (*protocol.SkillsAdded, error) {
	src, err := ParseSource(o.Source)
	if err != nil {
		return nil, err
	}
	agents, err := CheckAgents(o.Agents)
	if err != nil {
		return nil, err
	}
	dir, commit, cleanup, err := fetch(src)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	all := discover(dir)
	if len(all) == 0 {
		return nil, fmt.Errorf("no SKILL.md in %s", src.Display)
	}
	res := &protocol.SkillsAdded{Source: src.Display, Found: []protocol.FoundSkill{}, Results: []protocol.SkillResult{}, Agents: agents}
	for _, f := range all {
		fsk := f.FoundSkill
		_, err := os.Stat(filepath.Join(h.Canonical, f.Name, "SKILL.md"))
		fsk.Installed = err == nil
		res.Found = append(res.Found, fsk)
	}
	if o.Preview {
		return res, nil
	}
	picked, err := pick(all, o.Skills, o.All)
	if err != nil {
		return res, err
	}
	l, err := readLock(h.Lock)
	if err != nil {
		return nil, err
	}
	for _, s := range picked {
		r := protocol.SkillResult{Name: s.Name, Status: "installed"}
		if err := install(h, l, src, commit, s, agents); err != nil {
			r.Status, r.Error = "failed", err.Error()
		}
		res.Results = append(res.Results, r)
	}
	return res, l.save()
}

// install copies one skill into place, links it for Claude Code, and
// records it. A folder already there is replaced only when the lock says it
// came from this same source.
func install(h Home, l *lock, src Source, commit string, s found, agents []string) error {
	dest := filepath.Join(h.Canonical, s.Name)
	if info, err := os.Lstat(dest); err == nil {
		prev := l.entry(s.Name)
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a link (an app's bundled skill?); leaving it alone", config.Tilde(dest))
		case prev == nil:
			return fmt.Errorf("%s already exists and wasn't installed from a source; move it aside first", config.Tilde(dest))
		case str(prev, "sourceUrl") != src.URL:
			return fmt.Errorf("%s came from %s; remove it first to install this one", s.Name, str(prev, "source"))
		}
	}
	staging := dest + stagingSuffix
	os.RemoveAll(staging)
	if err := os.MkdirAll(h.Canonical, 0o755); err != nil {
		return err
	}
	if err := copyDir(s.dir, staging); err != nil {
		os.RemoveAll(staging)
		return err
	}
	os.RemoveAll(dest)
	if err := os.Rename(staging, dest); err != nil {
		return err
	}
	for _, a := range agents {
		if a == AgentClaude {
			if err := linkClaude(h, s.Name); err != nil {
				return err
			}
		}
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	e := l.entry(s.Name)
	if e == nil {
		e = map[string]any{"installedAt": now}
	}
	e["source"], e["sourceType"], e["sourceUrl"] = src.Display, src.Type, src.URL
	e["skillPath"] = s.Path
	e["skillFolderHash"] = folderHash(dest)
	e["updatedAt"] = now
	if commit != "" {
		e["commit"] = commit
	} else {
		delete(e, "commit")
	}
	l.skills()[s.Name] = e
	return nil
}

// List is every skill in the agents' skill folders. hubServes says whether
// the hub serves a skill by name (nil: it doesn't serve the folder).
func List(h Home, hubServes func(name string) bool) ([]protocol.InstalledSkill, error) {
	l, err := readLock(h.Lock)
	if err != nil {
		return nil, err
	}
	byName := map[string]*protocol.InstalledSkill{}
	add := func(dir, agent string) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") || strings.HasSuffix(name, stagingSuffix) {
				continue
			}
			p := filepath.Join(dir, name)
			data, err := os.ReadFile(filepath.Join(p, "SKILL.md"))
			if err != nil {
				continue
			}
			m := byName[name]
			if m == nil {
				_, desc := frontMatter(string(data))
				m = &protocol.InstalledSkill{Name: name, Description: desc, Path: p, Kind: "local", Agents: []string{}}
				if target, err := os.Readlink(p); err == nil && strings.Contains(target, ".app/") {
					m.Kind = "app"
				}
				if le := l.entry(name); le != nil {
					m.Kind, m.Source, m.SourceType = "source", str(le, "source"), str(le, "sourceType")
					m.UpdatedAt, m.Commit = str(le, "updatedAt"), str(le, "commit")
				}
				byName[name] = m
			}
			m.Agents = append(m.Agents, agent)
		}
	}
	add(h.Canonical, AgentCodex)
	add(h.Claude, AgentClaude)
	out := []protocol.InstalledSkill{}
	for _, m := range byName {
		if hubServes != nil && m.Path == filepath.Join(h.Canonical, m.Name) && hubServes(m.Name) {
			m.Agents = append(m.Agents, AgentHub)
		}
		sort.Strings(m.Agents)
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Update fetches each skill's source again and replaces the skill when its
// files changed. With no names, every skill installed from a source.
func Update(h Home, names []string) ([]protocol.SkillResult, error) {
	return refresh(h, names, true)
}

// Check fetches each skill's source and says which have updates (status
// "available") without changing anything, as npx skills check does.
func Check(h Home, names []string) ([]protocol.SkillResult, error) {
	return refresh(h, names, false)
}

func refresh(h Home, names []string, apply bool) ([]protocol.SkillResult, error) {
	l, err := readLock(h.Lock)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		for n := range l.skills() {
			names = append(names, n)
		}
		sort.Strings(names)
	}
	// One fetch per source, however many skills come from it.
	type fetched struct {
		dir, commit string
		all         []found
		err         error
	}
	cache := map[string]*fetched{}
	var cleanups []func()
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()
	results := []protocol.SkillResult{}
	fail := func(n, why string) {
		results = append(results, protocol.SkillResult{Name: n, Status: "failed", Error: why})
	}
	for _, n := range names {
		e := l.entry(n)
		if e == nil {
			fail(n, "not installed from a source")
			continue
		}
		src := Source{Display: str(e, "source"), Type: str(e, "sourceType"), URL: str(e, "sourceUrl")}
		if src.Type == "local" {
			if _, err := os.Stat(src.URL); err != nil {
				fail(n, fmt.Sprintf("its folder %s is gone", src.URL))
				continue
			}
		}
		f := cache[src.URL]
		if f == nil {
			f = &fetched{}
			var cleanup func()
			f.dir, f.commit, cleanup, f.err = fetch(src)
			if f.err == nil {
				cleanups = append(cleanups, cleanup)
				f.all = discover(f.dir)
			}
			cache[src.URL] = f
		}
		if f.err != nil {
			fail(n, f.err.Error())
			continue
		}
		var s *found
		for i := range f.all {
			if f.all[i].Name == n {
				s = &f.all[i]
			}
		}
		if s == nil {
			fail(n, src.Display+" no longer has it")
			continue
		}
		if folderHash(s.dir) == folderHash(filepath.Join(h.Canonical, n)) {
			results = append(results, protocol.SkillResult{Name: n, Status: "unchanged"})
			continue
		}
		if !apply {
			results = append(results, protocol.SkillResult{Name: n, Status: "available"})
			continue
		}
		agents := []string{AgentCodex}
		if _, err := os.Lstat(filepath.Join(h.Claude, n)); err == nil {
			agents = append(agents, AgentClaude)
		}
		if err := install(h, l, src, f.commit, *s, agents); err != nil {
			fail(n, err.Error())
			continue
		}
		results = append(results, protocol.SkillResult{Name: n, Status: "updated"})
	}
	if !apply {
		return results, nil
	}
	return results, l.save()
}

// Remove deletes a skill installed from a source: its Claude Code link, its
// folder and its lock entry.
func Remove(h Home, name string) error {
	l, err := readLock(h.Lock)
	if err != nil {
		return err
	}
	dest := filepath.Join(h.Canonical, name)
	if l.entry(name) == nil {
		return fmt.Errorf("%s wasn't installed from a source; remove it by hand if you mean to (%s)", name, config.Tilde(dest))
	}
	unlinkClaude(h, name)
	if info, err := os.Lstat(dest); err == nil && info.Mode()&fs.ModeSymlink == 0 {
		if err := os.RemoveAll(dest); err != nil {
			return err
		}
	}
	delete(l.skills(), name)
	return l.save()
}

// ClaudeInstalled says whether Claude Code's skills folder exists (whether
// linking for it means anything).
func ClaudeInstalled(h Home) bool {
	_, err := os.Stat(filepath.Dir(h.Claude))
	return err == nil
}

// SetClaude links or unlinks an installed skill for Claude Code. (Codex
// always reads the canonical folder; the hub is turned on and off by the
// caller.)
func SetClaude(h Home, name string, on bool) error {
	if _, err := os.Stat(filepath.Join(h.Canonical, name, "SKILL.md")); err != nil {
		return fmt.Errorf("%s isn't installed in %s", name, config.Tilde(h.Canonical))
	}
	if on {
		return linkClaude(h, name)
	}
	unlinkClaude(h, name)
	return nil
}
