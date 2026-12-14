package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// Where managed skills' files live: MCP Hub's own store (linked into
// ~/.agents/skills and ~/.claude/skills), or the npx skills layout, where
// ~/.agents/skills holds them and ~/.claude/skills links there, so the npx
// skills CLI and MCP Hub share the same copies.
const (
	StoreHub = "hub"
	StoreNPX = "npx"
)

// WithStore is the home with managed skills kept where store says.
func (h Home) WithStore(store string) Home {
	if store == StoreNPX {
		h.Store = h.Canonical
	}
	return h
}

// NPX: managed skills live in ~/.agents/skills itself.
func (h Home) NPX() bool { return h.Store != "" && h.Store == h.Canonical }

// StoreKind names the layout: StoreNPX or StoreHub.
func (h Home) StoreKind() string {
	if h.NPX() {
		return StoreNPX
	}
	return StoreHub
}

// ownFolder: the agent's folder is the store itself (agents, in the npx
// layout), so the skill is there without a link.
func (h Home) ownFolder(agent string) bool { return h.linkDir(agent) == h.Store }

// MigrateStore moves the managed skills from h's store to the other
// layout's and repoints the links, so agents see no change. Going to npx,
// each skill's folder takes the place of its link in ~/.agents/skills (a
// real folder of the same name already there is left alone and reported).
// Going to the hub, every real folder in ~/.agents/skills moves into the
// hub's store, leaving a link behind.
func MigrateStore(h Home, hubStore, to string) ([]protocol.SkillResult, error) {
	results := []protocol.SkillResult{}
	switch {
	case to == StoreNPX && !h.NPX():
		names, err := skillDirs(h.Store)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			r := protocol.SkillResult{Name: name, Status: "moved", From: config.Tilde(h.Store), To: config.Tilde(h.Canonical)}
			if err := moveSkill(h, name, h.Store, h.Canonical); err != nil {
				r.Status, r.Error = "failed", err.Error()
			}
			results = append(results, r)
		}
	case to == StoreHub && h.NPX():
		names, err := skillDirs(h.Canonical)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if linkState(h.Canonical, name) != "folder" {
				continue
			}
			r := protocol.SkillResult{Name: name, Status: "moved", From: config.Tilde(h.Canonical), To: config.Tilde(hubStore)}
			if err := moveSkill(h, name, h.Canonical, hubStore); err != nil {
				r.Status, r.Error = "failed", err.Error()
			}
			results = append(results, r)
		}
	case to != StoreHub && to != StoreNPX:
		return nil, fmt.Errorf("the store is %s or %s, not %q", StoreHub, StoreNPX, to)
	}
	return results, nil
}

// skillDirs are the folders in dir holding a SKILL.md.
func skillDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".") || strings.HasSuffix(n, stagingSuffix) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(dir, n)); err != nil || !fi.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, n, "SKILL.md")); err == nil {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// moveSkill moves name's folder from one store to the other, leaving a
// link where it was when that's an agent's folder, and repointing links in
// the agents' folders that pointed at the old place.
func moveSkill(h Home, name, from, to string) error {
	src, dest := filepath.Join(from, name), filepath.Join(to, name)
	switch linkState(to, name) {
	case "folder":
		return fmt.Errorf("%s already has its own %s", config.Tilde(to), name)
	case "link":
		dropLink(to, name)
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dest); err != nil {
		if err := copyDir(src, dest); err != nil {
			os.RemoveAll(dest)
			return err
		}
		if err := os.RemoveAll(src); err != nil {
			return err
		}
	}
	for _, dir := range []string{h.Canonical, h.Claude} {
		if dir == to {
			continue
		}
		if dir == from || linksTo(dir, name, src) {
			dropLink(dir, name)
			if err := ensureLink(dir, name, dest); err != nil {
				return err
			}
		}
	}
	return nil
}

// Keep values for a skill in this store that also has its own folder in an
// agent's folder.
const (
	KeepStore = "store"
	KeepAgent = "agent"
)

// otherStore is the folder a skill's links lead to when that's another
// MCP Hub's store (not this one, not an app's bundle), else "".
func (h Home) otherStore(name string) string {
	if h.managed(name) {
		return ""
	}
	for _, dir := range []string{h.Canonical, h.Claude} {
		if linkState(dir, name) != "link" {
			continue
		}
		t, err := filepath.EvalSymlinks(filepath.Join(dir, name))
		if err != nil || strings.Contains(t, ".app/") {
			continue
		}
		parent := filepath.Dir(t)
		store, _ := filepath.EvalSymlinks(h.Store)
		if parent == store || parent == h.Store {
			continue
		}
		// An MCP Hub store: a "skills" folder of a folder named for MCP Hub
		// (the app's Data/skills, Butler's Data/mcp-hub/skills).
		if filepath.Base(parent) == "skills" && strings.Contains(strings.ToLower(parent), "mcp-hub") {
			if _, err := os.Stat(filepath.Join(t, "SKILL.md")); err == nil {
				return t
			}
		}
	}
	return ""
}

// adoptFromOtherStore moves a skill from another MCP Hub's store into this
// one and points the agents' links at it.
func (h Home) adoptFromOtherStore(name, from string) error {
	dest := h.storePath(name)
	if err := os.MkdirAll(h.Store, 0o755); err != nil {
		return err
	}
	if err := os.Rename(from, dest); err != nil {
		if err := copyDir(from, dest); err != nil {
			os.RemoveAll(dest)
			return err
		}
		if err := os.RemoveAll(from); err != nil {
			return err
		}
	}
	for _, dir := range []string{h.Canonical, h.Claude} {
		if linkState(dir, name) != "link" {
			continue
		}
		if t := mustReadlink(filepath.Join(dir, name)); t == from || filepath.Clean(t) == filepath.Clean(from) || !exists(filepath.Join(dir, name)) {
			dropLink(dir, name)
			if !h.ownFolder(map[string]string{h.Canonical: AgentAgents, h.Claude: AgentClaude}[dir]) {
				if err := ensureLink(dir, name, dest); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// settleAgentCopy: a skill in this store also has its own folder in an
// agent's folder. Identical copies become one; for different ones keep
// says which stays (store or agent), and the other goes to the Trash.
// Either way the agent's folder ends up linking to the store.
func (h Home) settleAgentCopy(name, keep string) error {
	var agentDir string
	for _, dir := range []string{h.Canonical, h.Claude} {
		if linkState(dir, name) == "folder" {
			agentDir = dir
		}
	}
	if agentDir == "" {
		return fmt.Errorf("%s is already managed by %s", name, AppName)
	}
	store, agent := h.storePath(name), filepath.Join(agentDir, name)
	same := folderHash(store) == folderHash(agent)
	switch {
	case same || keep == KeepStore:
		if err := trash(agent); err != nil {
			return fmt.Errorf("can't move %s to the Trash: %v", config.Tilde(agent), err)
		}
	case keep == KeepAgent:
		if err := trash(store); err != nil {
			return fmt.Errorf("can't move %s to the Trash: %v", config.Tilde(store), err)
		}
		if err := os.Rename(agent, store); err != nil {
			if err := copyDir(agent, store); err != nil {
				return err
			}
			os.RemoveAll(agent)
		}
	default:
		return fmt.Errorf("%s has a different copy in %s's store and in %s; choose which to keep (store or agent)", name, AppName, config.Tilde(agentDir))
	}
	return ensureLink(agentDir, name, store)
}
