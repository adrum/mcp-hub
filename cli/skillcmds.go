package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/austindrummond/mcp-hub/config"
	"github.com/austindrummond/mcp-hub/protocol"
	"github.com/austindrummond/mcp-hub/skills"
)

// ensureHubServes makes the hub serve the installed-skills folder.
func (a *app) ensureHubServes() error {
	h := a.skillsHome()
	l := a.layout()
	cfg, err := config.Load(l.ConfigFile)
	if err != nil {
		return err
	}
	for _, f := range cfg.SkillFolders {
		if config.Expand(f, l.BaseDir()) == h.Canonical {
			return nil
		}
	}
	if err := os.MkdirAll(h.Canonical, 0o755); err != nil {
		return err
	}
	folder := h.HubFolder()
	if c, err := a.dial(); err == nil {
		defer c.Close()
		_, err = c.Edit(protocol.MethodSkillFolderAdd, map[string]any{"path": folder})
		return err
	}
	_, err = config.AddSkillFolder(l.ConfigFile, folder)
	return err
}

// setHubSkill turns serving one skill on or off.
func (a *app) setHubSkill(id string, on bool) error {
	if c, err := a.dial(); err == nil {
		defer c.Close()
		_, err = c.Edit(protocol.MethodSkillEnable, map[string]any{"skill": id, "enabled": on})
		return err
	}
	_, err := config.SetSkillEnabled(a.layout().ConfigFile, id, on)
	return err
}

func interactive() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func confirm(question string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y")
}

func (a *app) skillAddCmd() *cobra.Command {
	var o skills.AddOptions
	yes := false
	cmd := &cobra.Command{
		Use:   "add <owner/repo | git URL | folder>",
		Short: "Install Agent Skills from GitHub, any git repository, or a folder",
		Long: "Install Agent Skills, as npx skills does and in the same places: each skill in\n" +
			"~/.agents/skills/<name> (Codex reads it there), linked from ~/.claude/skills/<name>\n" +
			"for Claude Code, its source recorded in ~/.agents/.skill-lock.json for `skills\n" +
			"update`. The hub serves the folder over MCP to every session too.\n\n" +
			"A source with one skill installs it; with several, name them with --skill or take\n" +
			"them all with --all. --list shows a source's skills without installing.",
		Example: "  mcp-hub skills add expo/skills --skill expo-router\n" +
			"  mcp-hub skills add git@example.com:team/skills.git --all\n" +
			"  mcp-hub skills add ./my-skill --agent claude-code",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.Source = args[0]
			h := a.skillsHome()
			if !o.Preview && !yes && !a.json && interactive() {
				// Show what's there and ask first.
				preview := o
				preview.Preview = true
				res, err := skills.Add(h, preview)
				if err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "From %s:\n", res.Source)
				for _, s := range res.Found {
					if len(o.Skills) > 0 && !slices.Contains(o.Skills, s.Name) {
						continue
					}
					fmt.Fprintf(os.Stderr, "  %-24s %s\n", s.Name, oneLine(s.Description, 80))
					if len(s.Scripts) > 0 {
						fmt.Fprintf(os.Stderr, "  %-24s includes scripts your agent may run: %s\n", "", strings.Join(s.Scripts, ", "))
					}
				}
				if !confirm("Install these for " + strings.Join(res.Agents, ", ") + "?") {
					return errors.New("nothing installed")
				}
			}
			res, err := skills.Add(h, o)
			if err != nil {
				if res != nil && a.json {
					return a.print(map[string]any{"error": err.Error(), "found": res.Found}, nil)
				}
				if res != nil {
					var b strings.Builder
					for _, s := range res.Found {
						fmt.Fprintf(&b, "\n  %-24s %s", s.Name, oneLine(s.Description, 80))
					}
					return fmt.Errorf("%v\nSkills here:%s", err, b.String())
				}
				return err
			}
			if !o.Preview && slices.Contains(res.Agents, skills.AgentHub) {
				if err := a.ensureHubServes(); err != nil {
					return fmt.Errorf("installed, but the hub can't serve them: %w", err)
				}
			}
			human := func(w io.Writer) {
				if o.Preview {
					fmt.Fprintf(w, "Skills in %s:\n", res.Source)
					for _, s := range res.Found {
						mark := " "
						if s.Installed {
							mark = "✓"
						}
						fmt.Fprintf(w, "%s %-24s %s\n", mark, s.Name, oneLine(s.Description, 80))
					}
					return
				}
				for _, r := range res.Results {
					if r.Status == "failed" {
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					} else {
						fmt.Fprintf(w, "✓ %s\n", r.Name)
					}
				}
			}
			for _, r := range res.Results {
				if r.Status == "failed" {
					return a.failWith("some skills weren't installed", res, human)
				}
			}
			return a.print(res, human)
		},
	}
	cmd.Flags().StringArrayVar(&o.Skills, "skill", nil, "a skill to install from the source (repeatable)")
	cmd.Flags().BoolVar(&o.All, "all", false, "install every skill in the source")
	cmd.Flags().StringArrayVar(&o.Agents, "agent", nil, "claude-code, codex and/or hub (default: all three)")
	cmd.Flags().BoolVar(&o.Preview, "list", false, "list the source's skills without installing")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	return cmd
}

func (a *app) skillUpdateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update [name...]",
		Short: "Update skills installed from a source to their source's latest",
		RunE: func(cmd *cobra.Command, args []string) error {
			results, err := skills.Update(a.skillsHome(), args)
			if err != nil {
				return err
			}
			out := map[string]any{"results": results}
			human := func(w io.Writer) {
				if len(results) == 0 {
					fmt.Fprintln(w, "no skills installed from a source")
				}
				for _, r := range results {
					switch r.Status {
					case "failed":
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					case "unchanged":
						fmt.Fprintf(w, "  %s is up to date\n", r.Name)
					default:
						fmt.Fprintf(w, "✓ %s updated\n", r.Name)
					}
				}
			}
			for _, r := range results {
				if r.Status == "failed" {
					return a.failWith("some skills weren't updated", out, human)
				}
			}
			return a.print(out, human)
		},
	}
}

func (a *app) skillRemoveCmd() *cobra.Command {
	yes := false
	cmd := &cobra.Command{
		Use: "remove NAME", Aliases: []string{"rm", "uninstall"}, Short: "Uninstall a skill installed from a source", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !yes && !a.json && interactive() && !confirm("Remove the "+name+" skill?") {
				return errors.New("nothing removed")
			}
			if err := skills.Remove(a.skillsHome(), name); err != nil {
				return err
			}
			msg := "Removed " + name
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	return cmd
}

func onOff(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("say on or off, not %q", v)
}

func (a *app) skillSetCmd() *cobra.Command {
	var claude, hub string
	cmd := &cobra.Command{
		Use:   "set NAME [--claude-code on|off] [--hub on|off]",
		Short: "Choose which agents get an installed skill",
		Long: "Link or unlink an installed skill for Claude Code, and have the hub serve it over\n" +
			"MCP or not. (Codex reads ~/.agents/skills directly.)",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if claude == "" && hub == "" {
				return errors.New("say --claude-code on|off and/or --hub on|off")
			}
			var done []string
			if claude != "" {
				on, err := onOff(claude)
				if err != nil {
					return err
				}
				if err := skills.SetClaude(a.skillsHome(), name, on); err != nil {
					return err
				}
				done = append(done, "Claude Code "+map[bool]string{true: "on", false: "off"}[on])
			}
			if hub != "" {
				on, err := onOff(hub)
				if err != nil {
					return err
				}
				if on {
					if err := a.ensureHubServes(); err != nil {
						return err
					}
				}
				if err := a.setHubSkill(name, on); err != nil {
					return err
				}
				done = append(done, "hub "+map[bool]string{true: "on", false: "off"}[on])
			}
			msg := fmt.Sprintf("%s: %s", name, strings.Join(done, ", "))
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.Flags().StringVar(&claude, "claude-code", "", "link it for Claude Code (on|off)")
	cmd.Flags().StringVar(&hub, "hub", "", "serve it over MCP from the hub (on|off)")
	return cmd
}

func renderInstalled(w io.Writer, list []protocol.InstalledSkill) {
	if len(list) == 0 {
		fmt.Fprintln(w, "no skills installed (try `mcp-hub skills add owner/repo --list`)")
		return
	}
	fmt.Fprintln(w, "Installed:")
	for _, s := range list {
		from := s.Source
		switch {
		case s.Kind == "app":
			from = "(app)"
		case from == "":
			from = "(local)"
		}
		fmt.Fprintf(w, "  %-28s %-24s %s\n", s.Name, strings.Join(s.Agents, ","), from)
	}
}
