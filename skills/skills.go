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

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// Where a skill reaches agents.
const (
	// AgentClaude: a link in ~/.claude/skills, which Claude Code reads.
	AgentClaude = "claude-code"
	// AgentAgents: a link in ~/.agents/skills, which Codex and npx skills
	// read.
	AgentAgents = "agents"
	// AgentHub: served over MCP to every agent connected to the hub.
	AgentHub = "hub"
)

// DefaultAgents are where `add` puts a skill unless told otherwise.
var DefaultAgents = []string{AgentClaude, AgentAgents}

// Home holds the folders skills live in: the hub's store (the skills it
// manages), ~/.agents/skills, ~/.claude/skills, and npx skills' lock file.
type Home struct {
	// Store holds the managed skills' files; agents get symlinks to them.
	Store string `json:"store"`
	// Canonical is ~/.agents/skills.
	Canonical string `json:"canonical"`
	Claude    string `json:"claude"`
	Lock      string `json:"lock"`
	// Apps holds the hub's copies of skills apps ship (Xcode's); "" for none.
	Apps string `json:"apps,omitempty"`
	// Folders are the other skill folders the hub serves; a skill in one
	// wins over an app's of the same name.
	Folders []string `json:"-"`
}

// HomeFor is the skills layout for a hub layout.
func HomeFor(l config.Layout) Home {
	h := config.Home()
	return Home{
		Store:     l.SkillsDir,
		Canonical: filepath.Join(h, ".agents", "skills"),
		Claude:    filepath.Join(h, ".claude", "skills"),
		Lock:      filepath.Join(h, ".agents", ".skill-lock.json"),
		Apps:      filepath.Join(filepath.Dir(l.SkillsDir), "app-skills"),
	}
}

// DefaultHome is HomeFor the default layout.
func DefaultHome() Home { return HomeFor(config.DefaultLayout()) }

// HubFolder is how the hub's config names ~/.agents/skills.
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
// frontVersion is the version a SKILL.md declares, if any: a top-level
// version, or metadata.version.
func frontVersion(content string) string {
	rest, ok := strings.CutPrefix(content, "---")
	if !ok {
		return ""
	}
	head, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(rest, "\r"), "\n"), "\n---")
	var fm struct {
		Version  any `yaml:"version"`
		Metadata struct {
			Version any `yaml:"version"`
		} `yaml:"metadata"`
	}
	if yaml.Unmarshal([]byte(head), &fm) != nil {
		return ""
	}
	for _, v := range []any{fm.Version, fm.Metadata.Version} {
		if v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
	}
	return ""
}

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

// MARK: links

// linkState is what sits at dir/name: "link", "folder" or "".
func linkState(dir, name string) string {
	fi, err := os.Lstat(filepath.Join(dir, name))
	switch {
	case err != nil:
		return ""
	case fi.Mode()&fs.ModeSymlink != 0:
		return "link"
	case fi.IsDir():
		return "folder"
	}
	return ""
}

// linksTo says whether dir/name is a symlink that resolves to target.
func linksTo(dir, name, target string) bool {
	link := filepath.Join(dir, name)
	dest, err := os.Readlink(link)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(dir, dest)
	}
	return filepath.Clean(dest) == filepath.Clean(target)
}

// ensureLink points dir/name at target. A different link or a real folder
// already there is left alone and reported.
func ensureLink(dir, name, target string) error {
	link := filepath.Join(dir, name)
	switch linkState(dir, name) {
	case "link":
		if linksTo(dir, name, target) {
			return nil
		}
		cur, _ := os.Readlink(link)
		return fmt.Errorf("%s already links somewhere else (%s)", config.Tilde(link), cur)
	case "folder":
		return fmt.Errorf("%s is a real folder; manage it with %s first", config.Tilde(link), AppName)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Symlink(target, link)
}

// linkTarget is where dir/name points, absolute and with ~, or "".
func linkTarget(dir, name string) string {
	dest, err := os.Readlink(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(dir, dest)
	}
	return config.Tilde(filepath.Clean(dest))
}

// dropLink removes dir/name when it's a symlink (to anything).
func dropLink(dir, name string) {
	if linkState(dir, name) == "link" {
		os.Remove(filepath.Join(dir, name))
	}
}

// managed says whether the hub's store holds the skill.
func (h Home) managed(name string) bool {
	// In the npx layout an app skill's link sits in the store itself.
	if h.appLink(h.Store, name) {
		return false
	}
	_, err := os.Stat(filepath.Join(h.Store, name, "SKILL.md"))
	return h.Store != "" && err == nil
}

func (h Home) storePath(name string) string { return filepath.Join(h.Store, name) }

// linkDir is the folder an agent's link lives in.
func (h Home) linkDir(agent string) string {
	if agent == AgentClaude {
		return h.Claude
	}
	return h.Canonical
}

// MARK: add

// AddOptions say what to install.
type AddOptions struct {
	Source string
	// Skills to install by name; with none, a one-skill source installs it.
	Skills []string
	All    bool
	// Agents: claude-code, agents and/or hub (default DefaultAgents). The
	// caller turns hub serving on.
	Agents []string
	// Preview lists the source's skills without installing anything.
	Preview bool
}

// CheckAgents validates agent names (and fills in the default).
func CheckAgents(agents []string) ([]string, error) {
	if len(agents) == 0 {
		return DefaultAgents, nil
	}
	var out []string
	for _, a := range agents {
		switch a {
		case "claude":
			a = AgentClaude
		case "codex":
			a = AgentAgents
		case AgentClaude, AgentAgents, AgentHub:
		default:
			return nil, fmt.Errorf("unknown agent %q (use claude-code, agents or hub)", a)
		}
		if !slicesContains(out, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

func slicesContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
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

// installedAnywhere says whether a skill by this name is installed.
func (h Home) installedAnywhere(name string) bool {
	return h.managed(name) || linkState(h.Canonical, name) != "" || linkState(h.Claude, name) != ""
}

// Add installs skills from a source into the hub's store and links them
// for the agents asked (or, with Preview, lists the source's skills).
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
		fsk.Installed = h.installedAnywhere(f.Name)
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

// install copies one skill into the store, links it for agents, and records
// it. A skill already there is replaced only when the lock says it came from
// the same source; a real folder an agent already has blocks it.
func install(h Home, l *lock, src Source, commit string, s found, agents []string) error {
	dest := h.storePath(s.Name)
	prev := l.entry(s.Name)
	// Checked first: failing at the link would leave a half-installed copy.
	if h.appLink(h.Claude, s.Name) || h.appLink(h.Canonical, s.Name) {
		return fmt.Errorf("Xcode's %s is turned on; turn it off first (skills set %s --enabled off)", s.Name, s.Name)
	}
	if h.managed(s.Name) && prev != nil && str(prev, "sourceUrl") != src.URL {
		return fmt.Errorf("%s came from %s; remove it first to install this one", s.Name, str(prev, "source"))
	}
	if h.managed(s.Name) && prev == nil {
		return fmt.Errorf("%s is already managed and wasn't installed from a source", s.Name)
	}
	for _, a := range agents {
		if a == AgentHub || h.ownFolder(a) {
			continue
		}
		if linkState(h.linkDir(a), s.Name) == "folder" {
			return fmt.Errorf("%s already has its own %s; manage it with %s or remove it first", config.Tilde(h.linkDir(a)), s.Name, AppName)
		}
	}
	if err := writeFolder(s.dir, dest); err != nil {
		return err
	}
	for _, a := range agents {
		if a == AgentHub || h.ownFolder(a) {
			continue
		}
		if err := ensureLink(h.linkDir(a), s.Name, dest); err != nil {
			return err
		}
	}
	record(l, s.Name, src, commit, s.Path, dest)
	return nil
}

// writeFolder replaces dest with a copy of src, atomically enough.
func writeFolder(src, dest string) error {
	staging := dest + stagingSuffix
	os.RemoveAll(staging)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := copyDir(src, staging); err != nil {
		os.RemoveAll(staging)
		return err
	}
	os.RemoveAll(dest)
	return os.Rename(staging, dest)
}

func record(l *lock, name string, src Source, commit, path, dest string) {
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	e := l.entry(name)
	if e == nil {
		e = map[string]any{"installedAt": now}
	}
	e["source"], e["sourceType"], e["sourceUrl"] = src.Display, src.Type, src.URL
	e["skillPath"] = path
	e["skillFolderHash"] = folderHash(dest)
	e["updatedAt"] = now
	if commit != "" {
		e["commit"] = commit
	} else {
		delete(e, "commit")
	}
	l.skills()[name] = e
}

// MARK: list

// List is every installed skill: the hub's managed ones and any real
// folders in ~/.agents/skills and ~/.claude/skills. served says whether the
// hub serves a managed skill; folderServed whether it serves one in
// ~/.agents/skills (when that whole folder is shared).
func List(h Home, served func(name string) bool, folderServed func(name string) bool) ([]protocol.InstalledSkill, error) {
	l, err := readLock(h.Lock)
	if err != nil {
		return nil, err
	}
	h.SyncXcodeSkills()
	names := map[string]bool{}
	if dir := h.XcodeSkillsDir(); dir != "" {
		found, _ := skillDirs(dir)
		for _, n := range found {
			// Not one the person's own skill of that name replaces.
			if h.appSkill(n) != "" {
				names[n] = true
			}
		}
	}
	for i, dir := range []string{h.Store, h.Canonical, h.Claude} {
		if dir == "" || (i == 1 && dir == h.Store) {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, ".") || strings.HasSuffix(n, stagingSuffix) {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, n, "SKILL.md")); err == nil {
				names[n] = true
			}
		}
	}
	out := []protocol.InstalledSkill{}
	for name := range names {
		m := protocol.InstalledSkill{Name: name, Kind: "local", Agents: []string{}}
		m.Managed = h.managed(name)
		m.Copies = h.copies(name)
		m.Claude, m.AgentsLink = linkState(h.Claude, name), linkState(h.Canonical, name)
		m.ClaudeTarget, m.AgentsTarget = linkTarget(h.Claude, name), linkTarget(h.Canonical, name)
		app := h.appSkill(name)
		switch {
		case app != "":
			m.Kind, m.Path, m.Linkable = "app", app, true
			m.Source = strings.TrimSpace("Xcode " + readXcodeInfo(h.XcodeSkillsDir()).Version)
			m.Hub = served != nil && served(name)
		case m.Managed:
			m.Path = h.storePath(name)
			m.Store = "this"
			m.Hub = served != nil && served(name)
		case h.otherStore(name) != "":
			m.Path = h.otherStore(name)
			m.Store = "other"
		case m.AgentsLink == "folder":
			m.Path = filepath.Join(h.Canonical, name)
			m.Hub = folderServed != nil && folderServed(name)
		case m.Claude == "folder":
			m.Path = filepath.Join(h.Claude, name)
		default:
			// Links only (to an app's bundled skill, say).
			for _, dir := range []string{h.Canonical, h.Claude} {
				if linkState(dir, name) == "link" {
					m.Path = filepath.Join(dir, name)
					break
				}
			}
			if t, err := filepath.EvalSymlinks(m.Path); err == nil && (strings.Contains(t, ".app/") || strings.Contains(filepath.ToSlash(t), "/app-skills/")) {
				m.Kind = "app"
			}
		}
		if data, err := os.ReadFile(filepath.Join(m.Path, "SKILL.md")); err == nil {
			_, m.Description = frontMatter(string(data))
			m.Version = frontVersion(string(data))
		}
		if le := l.entry(name); le != nil && app == "" {
			m.Kind, m.Source, m.SourceType = "source", str(le, "source"), str(le, "sourceType")
			m.UpdatedAt, m.Commit = str(le, "updatedAt"), str(le, "commit")
		}
		if m.Claude != "" {
			m.Agents = append(m.Agents, AgentClaude)
		}
		if m.AgentsLink != "" {
			m.Agents = append(m.Agents, AgentAgents)
		}
		if m.Hub {
			m.Agents = append(m.Agents, AgentHub)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// MARK: manage

// Keep values for Manage when a skill has two copies.
const (
	KeepAgents = "agents"
	KeepClaude = "claude"
)

// newest is when anything in a folder last changed.
func newest(dir string) time.Time {
	var t time.Time
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			if fi, err := d.Info(); err == nil && fi.ModTime().After(t) {
				t = fi.ModTime()
			}
		}
		return nil
	})
	return t
}

// copies describes a skill with its own, different folder in both agents'
// folders (nil otherwise; identical copies count as one).
func (h Home) copies(name string) *protocol.SkillCopies {
	if linkState(h.Claude, name) != "folder" || linkState(h.Canonical, name) != "folder" {
		return nil
	}
	c, a := filepath.Join(h.Claude, name), filepath.Join(h.Canonical, name)
	if folderHash(c) == folderHash(a) {
		return nil
	}
	ct, at := newest(c), newest(a)
	out := &protocol.SkillCopies{ClaudeModified: ct.UTC().Format(time.RFC3339), AgentsModified: at.UTC().Format(time.RFC3339), Newer: KeepAgents}
	if ct.After(at) {
		out.Newer = KeepClaude
	}
	return out
}

// trash moves a folder to the user's Trash, under a name that's free.
func trash(dir string) error {
	bin := filepath.Join(config.Home(), ".Trash")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return err
	}
	base := filepath.Base(dir)
	dest := filepath.Join(bin, base)
	for i := 2; ; i++ {
		if _, err := os.Lstat(dest); err != nil {
			break
		}
		dest = filepath.Join(bin, fmt.Sprintf("%s %d", base, i))
	}
	return os.Rename(dir, dest)
}

// Manage moves a skill that lives in an agent's folder into the hub's store
// and leaves a symlink where it was, so the agent sees no change and MCP Hub
// can link it for other agents too. When both agents' folders have their
// own copy, identical copies become one (the duplicate goes to the Trash);
// different ones need keep ("agents" or "claude") to say which stays, and
// the other goes to the Trash.
func Manage(h Home, name, keep string) error {
	if dir := h.otherStore(name); dir != "" {
		return h.adoptFromOtherStore(name, dir)
	}
	if h.managed(name) && !h.NPX() {
		return h.settleAgentCopy(name, keep)
	}
	if h.managed(name) && !(h.NPX() && linkState(h.Claude, name) == "folder") {
		return fmt.Errorf("%s is already managed by %s", name, AppName)
	}
	if linkState(h.Claude, name) == "folder" && linkState(h.Canonical, name) == "folder" {
		drop := ""
		switch {
		case keep == KeepAgents:
			drop = filepath.Join(h.Claude, name)
		case keep == KeepClaude:
			drop = filepath.Join(h.Canonical, name)
		case h.copies(name) == nil:
			drop = filepath.Join(h.Claude, name) // identical: keep one
		default:
			c := h.copies(name)
			return fmt.Errorf("%s has two different copies, in %s (changed %s) and %s (changed %s); choose which to keep",
				name, config.Tilde(h.Claude), c.ClaudeModified[:10], config.Tilde(h.Canonical), c.AgentsModified[:10])
		}
		if err := trash(drop); err != nil {
			return fmt.Errorf("can't move %s to the Trash: %v", config.Tilde(drop), err)
		}
		// The other agent keeps seeing it, through a link.
		defer func() {
			if linkState(filepath.Dir(drop), name) == "" {
				ensureLink(filepath.Dir(drop), name, h.storePath(name))
			}
		}()
	} else if keep != "" {
		return fmt.Errorf("%s has only one copy; there's nothing to choose", name)
	}
	var from, other string
	switch {
	case h.NPX() && linkState(h.Canonical, name) == "folder":
		// It's in the store already; Claude Code just needs the link.
		if linkState(h.Claude, name) == "" {
			return ensureLink(h.Claude, name, h.storePath(name))
		}
		return nil
	case linkState(h.Canonical, name) == "folder":
		from, other = h.Canonical, h.Claude
	case linkState(h.Claude, name) == "folder":
		from, other = h.Claude, h.Canonical
	default:
		return fmt.Errorf("there's no folder named %s in %s or %s", name, config.Tilde(h.Canonical), config.Tilde(h.Claude))
	}
	src, dest := filepath.Join(from, name), h.storePath(name)
	if err := os.MkdirAll(h.Store, 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dest); err != nil {
		// Across volumes: copy, then remove the original.
		if err := copyDir(src, dest); err != nil {
			os.RemoveAll(dest)
			return err
		}
		if err := os.RemoveAll(src); err != nil {
			return err
		}
	}
	if err := os.Symlink(dest, src); err != nil {
		return err
	}
	// A link in the other folder that pointed at the old place follows it.
	if linksTo(other, name, src) {
		dropLink(other, name)
		if err := ensureLink(other, name, dest); err != nil {
			return err
		}
	}
	return nil
}

// SetLink links a managed skill for an agent (claude-code or agents), or
// unlinks it.
func SetLink(h Home, name, agent string, on bool) error {
	h.SyncXcodeSkills()
	if agent != AgentClaude && agent != AgentAgents {
		return fmt.Errorf("links are for claude-code or agents, not %q", agent)
	}
	dir := h.linkDir(agent)
	// A link to an app's skill can always be turned off, even once the
	// skill is gone or another of its name has taken over.
	if !on && h.appLink(dir, name) {
		dropLink(dir, name)
		return nil
	}
	app := h.appSkill(name)
	if app == "" && !h.managed(name) {
		return fmt.Errorf("%s isn't managed by %s; manage it first", name, AppName)
	}
	if app != "" {
		if on {
			return ensureLink(dir, name, app)
		}
		dropLink(dir, name)
		return nil
	}
	if h.ownFolder(agent) {
		if on {
			return nil
		}
		return fmt.Errorf("%s holds the skill itself (npx skills layout), so it can't be unlinked; remove the skill instead", config.Tilde(dir))
	}
	if on {
		return ensureLink(dir, name, h.storePath(name))
	}
	if linkState(dir, name) == "folder" {
		return fmt.Errorf("%s is a real folder, not %s's link", config.Tilde(filepath.Join(dir, name)), AppName)
	}
	dropLink(dir, name)
	return nil
}

// ClaudeInstalled says whether Claude Code's folder exists.
func ClaudeInstalled(h Home) bool {
	_, err := os.Stat(filepath.Dir(h.Claude))
	return err == nil
}

// MARK: update, remove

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

// where is the folder holding a skill's files: the store, or a real folder
// in an agent's folder.
func (h Home) where(name string) string {
	switch {
	case h.managed(name):
		return h.storePath(name)
	case linkState(h.Canonical, name) == "folder":
		return filepath.Join(h.Canonical, name)
	case linkState(h.Claude, name) == "folder":
		return filepath.Join(h.Claude, name)
	}
	return ""
}

func refresh(h Home, names []string, apply bool) ([]protocol.SkillResult, error) {
	l, err := readLock(h.Lock)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		for n := range l.skills() {
			if h.where(n) != "" {
				names = append(names, n)
			}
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
		dest := h.where(n)
		if e == nil || dest == "" {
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
		from, to := str(e, "commit"), f.commit
		if folderHash(s.dir) == folderHash(dest) {
			results = append(results, protocol.SkillResult{Name: n, Status: "unchanged", From: from, To: to})
			continue
		}
		if !apply {
			results = append(results, protocol.SkillResult{Name: n, Status: "available", From: from, To: to})
			continue
		}
		if err := writeFolder(s.dir, dest); err != nil {
			fail(n, err.Error())
			continue
		}
		record(l, n, src, f.commit, s.Path, dest)
		results = append(results, protocol.SkillResult{Name: n, Status: "updated", From: from, To: to})
	}
	if !apply {
		return results, nil
	}
	return results, l.save()
}

// Remove deletes a skill installed from a source: MCP Hub's links to it,
// its files and its lock entry.
func Remove(h Home, name string) error {
	l, err := readLock(h.Lock)
	if err != nil {
		return err
	}
	dest := h.where(name)
	if l.entry(name) == nil || dest == "" {
		return fmt.Errorf("%s wasn't installed from a source; remove it by hand if you mean to", name)
	}
	for _, dir := range []string{h.Claude, h.Canonical} {
		if linksTo(dir, name, dest) || (linkState(dir, name) == "link" && filepath.Base(mustReadlink(filepath.Join(dir, name))) == name) {
			dropLink(dir, name)
		}
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	delete(l.skills(), name)
	return l.save()
}

func mustReadlink(p string) string {
	t, _ := os.Readlink(p)
	return t
}
