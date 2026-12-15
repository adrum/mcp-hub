package cli

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrum/mcp-hub/skills"
)

// The hub-resume skill: /hub-resume in Claude Code and OpenCode ($hub-resume
// in Codex) lists past sessions from every agent and loads the one picked,
// through the hub's history tools. It's installed while session history is
// on.

//go:embed resumeskill/SKILL.md
var resumeSkill string

const resumeSkillName = "hub-resume"

// openCodeCommandMark is in the OpenCode command file the hub writes, so
// it's only ever removed when it's the hub's.
const openCodeCommandMark = "<!-- written by MCP Hub: hub history disable removes it -->"

// resumeSkillSource is where the hub keeps the skill's source folder.
func (a *app) resumeSkillSource() string {
	return filepath.Join(filepath.Dir(a.layout().CacheDir), "builtin-skills", resumeSkillName)
}

func openCodeCommandFile() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "opencode", "commands", resumeSkillName+".md")
}

// installResumeSkill installs (or updates) the skill for Claude Code and
// the agents that read ~/.agents/skills, and OpenCode's /hub-resume.
func (a *app) installResumeSkill() error {
	src := a.resumeSkillSource()
	if err := os.MkdirAll(src, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte(resumeSkill), 0o644); err != nil {
		return err
	}
	if _, err := skills.Add(a.skillsHome(), skills.AddOptions{Source: src, Skills: []string{resumeSkillName}}); err != nil {
		return err
	}
	// OpenCode: a command with the skill's steps, where OpenCode is installed.
	cmdFile := openCodeCommandFile()
	if _, err := os.Stat(filepath.Dir(filepath.Dir(cmdFile))); err != nil {
		return nil
	}
	if b, err := os.ReadFile(cmdFile); err == nil && !strings.Contains(string(b), openCodeCommandMark) {
		return nil // the person's own command by that name
	}
	body := resumeSkill
	if i := strings.Index(body, "\n---\n"); i >= 0 {
		body = body[i+5:]
	}
	text := "---\ndescription: Resume a past session from any agent (Claude Code, Codex or OpenCode)\n---\n" +
		openCodeCommandMark + "\n" + body + "\nWhat the person asked: $ARGUMENTS\n"
	if err := os.MkdirAll(filepath.Dir(cmdFile), 0o755); err != nil {
		return err
	}
	return os.WriteFile(cmdFile, []byte(text), 0o644)
}

// removeResumeSkill takes the skill and OpenCode's command away again.
func (a *app) removeResumeSkill() error {
	if b, err := os.ReadFile(openCodeCommandFile()); err == nil && strings.Contains(string(b), openCodeCommandMark) {
		os.Remove(openCodeCommandFile())
	}
	h := a.skillsHome()
	if _, err := os.Stat(filepath.Join(h.Store, resumeSkillName)); err != nil {
		return nil
	}
	return skills.Remove(h, resumeSkillName)
}
