//go:build !windows

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestXcodeSkillsAndExport(t *testing.T) {
	for _, store := range []string{"hub", "npx"} {
		t.Run(store, func(t *testing.T) {
			e := newEnv(t)
			xcode := filepath.Join(e.root, "xcode")
			writeSkill(t, filepath.Join(xcode, "swifty"), "swifty", "Apple's.", "# swifty\n")
			e.extra = []string{"MCP_HUB_XCODE_SKILLS=" + xcode}
			e.cli("skills", "store", store)

			m := installed(e)["swifty"]
			if m == nil || m["kind"] != "app" || m["linkable"] != true || m["managed"] != false || len(agentsOf(m)) != 0 {
				t.Fatalf("listed as %v", m)
			}

			e.cli("skills", "set", "swifty", "--claude-code", "on", "--agents", "on", "--hub", "on")
			m = installed(e)["swifty"]
			if m["kind"] != "app" || m["managed"] != false || !slices.Equal(agentsOf(m), []string{"claude-code", "agents", "hub"}) {
				t.Fatalf("after turning on: %v", m)
			}
			claude := filepath.Join(e.userHome(), ".claude", "skills", "swifty")
			if got, want := linkTarget(t, claude), filepath.Join(e.home(), "Data", "app-skills", "xcode", "swifty"); got != want {
				t.Fatalf("links to %s, not %s", got, want)
			}

			// Served over MCP.
			if f := e.cli("skills", "show", "skill://swifty/SKILL.md"); !strings.Contains(dig(f, "content").(string), "# swifty") {
				t.Fatalf("served %v", f)
			}

			// An Xcode update reaches the linked skill.
			writeSkill(t, filepath.Join(xcode, "swifty"), "swifty", "Apple's.", "# newer\n")
			installed(e)
			if b, err := os.ReadFile(filepath.Join(claude, "SKILL.md")); err != nil || !strings.Contains(string(b), "# newer") {
				t.Fatalf("%s %v", b, err)
			}

			// Installing a skill by the same name waits until Xcode's is off,
			// and leaves nothing behind.
			own := filepath.Join(e.root, "own")
			writeSkill(t, own, "swifty", "Mine.", "# mine\n")
			res := e.cli("skills", "add", own, "-y")
			if !strings.Contains(fmt.Sprint(res), "turn it off first") {
				t.Fatalf("add said %v", res)
			}
			if m = installed(e)["swifty"]; m["kind"] != "app" {
				t.Fatalf("after a refused add: %v", m)
			}

			e.cli("skills", "set", "swifty", "--enabled", "off")
			if m = installed(e)["swifty"]; len(agentsOf(m)) != 0 {
				t.Fatalf("after turning off: %v", m)
			}
			if _, err := os.Lstat(claude); !os.IsNotExist(err) {
				t.Fatalf("link left: %v", err)
			}
		})
	}
}

func TestXcodeSkillsEdges(t *testing.T) {
	e := newEnv(t)
	xcode := filepath.Join(e.root, "xcode")
	for _, n := range []string{"kept", "dropped", "mine"} {
		writeSkill(t, filepath.Join(xcode, n), n, "Apple's.", "# apple "+n+"\n")
	}
	e.extra = []string{"MCP_HUB_XCODE_SKILLS=" + xcode}
	claude := filepath.Join(e.userHome(), ".claude", "skills")
	agents := filepath.Join(e.userHome(), ".agents", "skills")

	// Turning one on needs no listing first.
	e.cli("skills", "set", "dropped", "--claude-code", "on")

	// A served folder's own skill wins over Apple's by that name.
	folder := filepath.Join(e.root, "folder")
	writeSkill(t, filepath.Join(folder, "mine"), "mine", "Mine.", "# my own\n")
	e.cli("skills", "folders", "add", folder)
	if m := installed(e)["mine"]; m != nil {
		t.Fatalf("Apple's listed over mine: %v", m)
	}
	if f := e.cli("skills", "show", "mine"); !strings.Contains(dig(f, "content").(string), "# my own") {
		t.Fatalf("shows %v", f)
	}

	// A served ~/.agents/skills doesn't serve a link to Apple's unasked.
	e.cli("skills", "set", "kept", "--agents", "on")
	e.cli("skills", "folders", "add", agents)
	if res := e.cli("skills", "show", "skill://kept/SKILL.md"); res["content"] != nil {
		t.Fatalf("served though Hub is off: %v", res)
	}

	// A skill Xcode drops takes its links with it.
	os.RemoveAll(filepath.Join(xcode, "dropped"))
	installed(e)
	if _, err := os.Lstat(filepath.Join(claude, "dropped")); !os.IsNotExist(err) {
		t.Fatalf("link left: %v", err)
	}

}
