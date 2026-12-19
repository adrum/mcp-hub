package skills

// Apple ships Agent Skills inside Xcode (27 and later), as a plugin
// `agent plugin path` writes out. That folder is named for the Xcode build,
// so the hub keeps its own copy: links to it survive Xcode updates.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// envXcodeSkills names a folder of skills to use in place of Xcode's, or
// "off" (for tests).
const envXcodeSkills = "MCP_HUB_XCODE_SKILLS"

const xcodeStamp = ".xcode.json"

type xcodeInfo struct {
	// Key changes when Xcode does.
	Key     string `json:"key"`
	Version string `json:"version,omitempty"`
}

var (
	xcodeMu sync.Mutex
	// xcodeFailed is the key that last failed, and xcodeFailedAt when, so
	// every list doesn't retry.
	xcodeFailed   string
	xcodeFailedAt time.Time
)

// XcodeSkillsDir holds the hub's copy of Xcode's skills, or "".
func (h Home) XcodeSkillsDir() string {
	if h.Apps == "" {
		return ""
	}
	return filepath.Join(h.Apps, "xcode")
}

func readXcodeInfo(dir string) (info xcodeInfo) {
	if data, err := os.ReadFile(filepath.Join(dir, xcodeStamp)); err == nil {
		json.Unmarshal(data, &info)
	}
	return info
}

// xcodeAgent finds the selected Xcode's `agent` tool and its developer
// folder. It never goes through xcrun, which offers to install the command
// line tools on a Mac without them.
func xcodeAgent() (agent, devDir string) {
	selected, _ := os.Readlink("/var/db/xcode_select_link")
	// Not DEVELOPER_DIR: a shell's and the hub's would take turns replacing
	// the copy.
	for _, d := range []string{selected, "/Applications/Xcode.app/Contents/Developer"} {
		if d == "" {
			continue
		}
		if p := filepath.Join(d, "usr", "bin", "agent"); exists(p) {
			return p, d
		}
	}
	return "", ""
}

// SyncXcodeSkills copies Xcode's skills into XcodeSkillsDir when Xcode has
// changed since the last copy. Without an Xcode that has any, the last copy
// stays, so links to it keep working.
func (h Home) SyncXcodeSkills() {
	dest := h.XcodeSkillsDir()
	override := os.Getenv(envXcodeSkills)
	if dest == "" || override == "off" {
		return
	}
	xcodeMu.Lock()
	defer xcodeMu.Unlock()
	var info xcodeInfo
	var agent, devDir string
	if override != "" {
		info.Key = override + " " + folderHash(override)
	} else {
		agent, devDir = xcodeAgent()
		fi, err := os.Stat(agent)
		if err != nil {
			return
		}
		info.Key = agent + " " + fi.ModTime().UTC().Format(time.RFC3339Nano)
	}
	failed := info.Key == xcodeFailed && time.Since(xcodeFailedAt) < time.Minute
	if failed || info.Key == readXcodeInfo(dest).Key {
		return
	}
	src := override
	if src == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, agent, "plugin", "path", "--plugin-format", "claude")
		cmd.Env = append(os.Environ(), "DEVELOPER_DIR="+devDir)
		out, err := cmd.Output()
		if err != nil {
			xcodeFailed, xcodeFailedAt = info.Key, time.Now()
			return
		}
		src = filepath.Join(strings.TrimSpace(string(out)), "skills")
		plist := filepath.Join(devDir, "..", "version.plist")
		if v, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", plist).Output(); err == nil {
			info.Version = strings.TrimSpace(string(v))
		}
	}
	if err := copyXcodeSkills(src, dest, info); err != nil {
		// Another process copying at the same time is as good.
		if readXcodeInfo(dest).Key != info.Key {
			xcodeFailed, xcodeFailedAt = info.Key, time.Now()
		}
		return
	}
	h.pruneAppLinks()
}

// pruneAppLinks removes agents' links to skills this Xcode no longer has.
func (h Home) pruneAppLinks() {
	for _, dir := range []string{h.Claude, h.Canonical} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if h.appLink(dir, e.Name()) && !exists(filepath.Join(dir, e.Name())) {
				dropLink(dir, e.Name())
			}
		}
	}
}

// copyXcodeSkills replaces dest with the skills in src.
func copyXcodeSkills(src, dest string, info xcodeInfo) error {
	names, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(dest), ".xcode-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0o755); err != nil {
		return err
	}
	count := 0
	for _, e := range names {
		from := filepath.Join(src, e.Name())
		if !validName.MatchString(e.Name()) || !exists(filepath.Join(from, "SKILL.md")) {
			continue
		}
		if err := copyDir(from, filepath.Join(staging, e.Name())); err != nil {
			return err
		}
		count++
	}
	if count == 0 {
		return os.ErrNotExist
	}
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, xcodeStamp), data, 0o644); err != nil {
		return err
	}
	old := staging + "-old"
	if err := os.Rename(dest, old); err != nil && !os.IsNotExist(err) {
		return err
	}
	defer os.RemoveAll(old)
	return os.Rename(staging, dest)
}

// shadowed says whether a folder the hub serves has the person's own skill
// by this name.
func (h Home) shadowed(name string) bool {
	for _, d := range h.Folders {
		if exists(filepath.Join(d, name, "SKILL.md")) && !h.appLink(d, name) {
			return true
		}
	}
	return false
}

// appSkill is the folder of the Xcode skill by this name, or "" when there
// is none or a skill of the person's own has the name.
func (h Home) appSkill(name string) string {
	dir := h.XcodeSkillsDir()
	if dir == "" || !exists(filepath.Join(dir, name, "SKILL.md")) || h.managed(name) || h.shadowed(name) {
		return ""
	}
	target := filepath.Join(dir, name)
	for _, d := range []string{h.Claude, h.Canonical} {
		switch linkState(d, name) {
		case "folder":
			return ""
		case "link":
			if !linksTo(d, name, target) {
				return ""
			}
		}
	}
	return target
}

// appLink says whether dir/name is a link to the hub's copy of an app's
// skill.
func (h Home) appLink(dir, name string) bool {
	x := h.XcodeSkillsDir()
	return x != "" && linksTo(dir, name, filepath.Join(x, name))
}
