package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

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
	var claude, hub, enabled string
	cmd := &cobra.Command{
		Use:   "set NAME [--enabled on|off] [--claude-code on|off] [--hub on|off]",
		Short: "Turn an installed skill on or off, everywhere or per agent",
		Long: "--enabled turns a skill on or off for every agent: linked for Claude Code or not, and\n" +
			"served by the hub or not. --claude-code and --hub set one at a time. (Codex reads\n" +
			"~/.agents/skills directly.)",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if enabled != "" {
				on, err := onOff(enabled)
				if err != nil {
					return err
				}
				if skills.ClaudeInstalled(a.skillsHome()) {
					if err := skills.SetClaude(a.skillsHome(), name, on); err != nil {
						return err
					}
				}
				if err := a.setHubSkill(name, on); err != nil {
					return err
				}
				msg := "Turned on " + name
				if !on {
					msg = fmt.Sprintf("Turned off %s. Agents no longer see it.", name)
				}
				return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
			}
			if claude == "" && hub == "" {
				return errors.New("say --enabled on|off, or --claude-code on|off and/or --hub on|off")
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
	cmd.Flags().StringVar(&enabled, "enabled", "", "turn it on or off for every agent (on|off)")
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

func (a *app) skillFindCmd() *cobra.Command {
	var owner string
	var limit int
	cmd := &cobra.Command{
		Use:   "find QUERY...",
		Short: "Search skills.sh for Agent Skills",
		Long: "Search skills.sh, the open skills directory, as `npx skills find` does. Install a\n" +
			"result with `skills add <source> --skill <name>`. --owner limits the search to one\n" +
			"GitHub owner (an official skills repo, say).",
		Example: "  mcp-hub skills find react native\n  mcp-hub skills find deploy --owner vercel-labs",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			have := map[string]bool{}
			if list, err := skills.List(a.skillsHome(), nil); err == nil {
				for _, s := range list {
					have[s.Name] = true
				}
			}
			found, err := skills.Search(strings.Join(args, " "), owner, limit, func(n string) bool { return have[n] })
			if err != nil {
				return err
			}
			return a.print(found, func(w io.Writer) {
				if len(found.Skills) == 0 {
					fmt.Fprintf(w, "nothing on skills.sh matches %q\n", found.Query)
					return
				}
				tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
				for _, s := range found.Skills {
					mark := " "
					if s.Installed {
						mark = "✓"
					}
					fmt.Fprintf(tw, "%s %s\t%s\t%s\n", mark, s.Source+"@"+s.SkillID, installs(s.Installs), s.URL)
				}
				tw.Flush()
				fmt.Fprintf(w, "\nInstall one with: %s skills add <source> --skill <name>\n", a.Use)
			})
		},
	}
	cmd.Flags().StringVar(&owner, "owner", "", "only skills from this GitHub owner")
	cmd.Flags().IntVar(&limit, "limit", 25, "at most this many results")
	return cmd
}

func installs(n int64) string {
	switch {
	case n >= 1_000_000:
		return strings.Replace(fmt.Sprintf("%.1fM", float64(n)/1e6), ".0M", "M", 1) + " installs"
	case n >= 1_000:
		return strings.Replace(fmt.Sprintf("%.1fK", float64(n)/1e3), ".0K", "K", 1) + " installs"
	}
	return fmt.Sprintf("%d installs", n)
}

func (a *app) skillAuditCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "audit ID",
		Short:   "Show skills.sh's security audits of a skill (its id: owner/repo/skill)",
		Example: "  mcp-hub skills audit vercel-labs/skills/find-skills",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := skills.Audits(args[0])
			if err != nil {
				return err
			}
			return a.print(res, func(w io.Writer) {
				if len(res.Audits) == 0 {
					fmt.Fprintf(w, "no audits of %s yet\n", res.ID)
				}
				for _, au := range res.Audits {
					risk := ""
					switch r := strings.ToLower(au.RiskLevel); r {
					case "":
					case "none":
						risk = " (no known risk)"
					case "safe":
						risk = " (safe)"
					default:
						risk = " (" + r + " risk)"
					}
					fmt.Fprintf(w, "%-4s %s%s\n     %s\n", au.Status, au.Provider, risk, oneLine(au.Summary, 100))
				}
			})
		},
	}
}

func (a *app) skillCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check [name...]",
		Short: "See which skills installed from a source have updates",
		RunE: func(cmd *cobra.Command, args []string) error {
			results, err := skills.Check(a.skillsHome(), args)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"results": results}, func(w io.Writer) {
				n := 0
				for _, r := range results {
					switch r.Status {
					case "available":
						n++
						fmt.Fprintf(w, "↑ %s has an update\n", r.Name)
					case "failed":
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					}
				}
				if n == 0 {
					fmt.Fprintln(w, "Everything is up to date")
				} else {
					fmt.Fprintf(w, "\nUpdate with: %s skills update\n", a.Use)
				}
			})
		},
	}
}

func (a *app) skillShareCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "share on|off",
		Short: "Serve installed skills to every agent through the hub, or stop",
		Long: "With sharing on, the hub serves the skills in ~/.agents/skills over MCP to every agent\n" +
			"it's connected to (Cursor, Codex, any MCP client). Claude Code reads its own skills\n" +
			"folder either way.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			on, err := onOff(args[0])
			if err != nil {
				return err
			}
			msg := "The hub shares installed skills with every agent"
			if on {
				err = a.ensureHubServes()
			} else {
				msg = "The hub no longer shares installed skills"
				err = a.stopHubServing()
			}
			if err != nil {
				return err
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}

// stopHubServing takes the installed-skills folder out of the hub's config.
func (a *app) stopHubServing() error {
	h := a.skillsHome()
	l := a.layout()
	cfg, err := config.Load(l.ConfigFile)
	if err != nil {
		return err
	}
	for _, f := range cfg.SkillFolders {
		if config.Expand(f, l.BaseDir()) != h.Canonical {
			continue
		}
		if c, err := a.dial(); err == nil {
			defer c.Close()
			_, err = c.Edit(protocol.MethodSkillFolderDel, map[string]any{"path": f})
			return err
		}
		_, err := config.RemoveSkillFolder(l.ConfigFile, f)
		return err
	}
	return nil
}
