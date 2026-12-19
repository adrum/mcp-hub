package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
	"github.com/adrum/mcp-hub/skills"
)

// setServed has the hub serve a managed skill over MCP, or stop.
// serveSkill turns serving a skill over MCP on or off: a skill in this
// store goes on (or off) the served list; one in a folder the hub serves is
// turned on or off there. Anything else is an error, not a silent no-op.
func (a *app) serveSkill(h skills.Home, name string, on bool) error {
	list, err := skills.List(h, nil, nil)
	if err != nil {
		return err
	}
	var found *protocol.InstalledSkill
	for i := range list {
		if list[i].Name == name {
			found = &list[i]
		}
	}
	if found != nil && (found.Managed || found.Linkable) {
		return a.setServed(name, on)
	}
	if cfg, err := config.Load(a.layout().ConfigFile); err == nil {
		cfg.BuiltinSkillFolders = a.BuiltinSkillFolders
		for _, d := range cfg.AllSkillFolders() {
			dir := config.Expand(d, a.layout().BaseDir())
			if _, err := os.Stat(filepath.Join(dir, name, "SKILL.md")); err == nil {
				return a.setHubSkill(name, on)
			}
		}
	}
	if found == nil {
		return fmt.Errorf("no installed skill named %s", name)
	}
	return fmt.Errorf("%s isn't in this hub's store or a folder the hub serves; manage it first (`skills manage %s`)", name, name)
}

func (a *app) setServed(name string, on bool) error {
	if c, err := a.dial(); err == nil {
		defer c.Close()
		_, err = c.Edit(protocol.MethodSkillServe, map[string]any{"skill": name, "enabled": on})
		return err
	}
	_, err := config.SetSkillServed(a.layout().ConfigFile, name, on)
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
		Long: "Install Agent Skills into MCP Hub's store and link them where agents look: a\n" +
			"symlink in ~/.claude/skills for Claude Code and one in ~/.agents/skills for Codex and\n" +
			"npx skills (--agent claude-code and/or agents; both by default). --agent hub also has\n" +
			"the hub serve it over MCP to every agent. The source is recorded in\n" +
			"~/.agents/.skill-lock.json, as npx skills does, for `skills update`.\n\n" +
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
			// Serving an Xcode skill by this name was never meant for the
			// person's own.
			var servedApps []string
			if cfg, err := config.Load(a.layout().ConfigFile); err == nil {
				list, _ := skills.List(h, cfg.SkillServed, nil)
				for _, s := range list {
					if s.Linkable && s.Hub {
						servedApps = append(servedApps, s.Name)
					}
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
			if !o.Preview && !slices.Contains(res.Agents, skills.AgentHub) {
				for _, r := range res.Results {
					if r.Status == "installed" && slices.Contains(servedApps, r.Name) {
						if err := a.setServed(r.Name, false); err != nil {
							return fmt.Errorf("installed, but the hub still serves %s: %w", r.Name, err)
						}
					}
				}
			}
			if !o.Preview && slices.Contains(res.Agents, skills.AgentHub) {
				for _, r := range res.Results {
					if r.Status == "installed" {
						if err := a.setServed(r.Name, true); err != nil {
							return fmt.Errorf("installed, but the hub can't serve %s: %w", r.Name, err)
						}
					}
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
	cmd.Flags().StringArrayVar(&o.Agents, "agent", nil, "claude-code, agents and/or hub (default: claude-code and agents)")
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

// skillFolder finds an installed or served skill's folder by name.
func (a *app) skillFolder(name string) string {
	if list, err := skills.List(a.skillsHome(), nil, nil); err == nil {
		for _, s := range list {
			if s.Name == name && s.Path != "" {
				return s.Path
			}
		}
	}
	if cfg, err := config.Load(a.layout().ConfigFile); err == nil {
		cfg.BuiltinSkillFolders = a.BuiltinSkillFolders
		for _, d := range cfg.AllSkillFolders() {
			dir := filepath.Join(config.Expand(d, a.layout().BaseDir()), name)
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err == nil {
				return dir
			}
		}
	}
	return ""
}

func (a *app) skillShowCmd() *cobra.Command {
	var server string
	cmd := &cobra.Command{
		Use:   "show NAME | URI | --server SERVER NAME",
		Short: "Print a skill's SKILL.md and list the files beside it",
		Long: "Print an installed skill's SKILL.md and list the files beside it. For a skill the hub\n" +
			"serves, give its URI as `skills --json` lists it (skill://<server>.connector/... for a\n" +
			"server's), or --server and its name: it's read through the hub, which starts if it\n" +
			"isn't running.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if server != "" || strings.HasPrefix(name, "skill://") {
				return a.showServedSkill(name, server)
			}
			dir := a.skillFolder(name)
			if dir == "" {
				return fmt.Errorf("no installed skill named %s", name)
			}
			const limit = 1 << 20
			b, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
			if err != nil {
				return err
			}
			f := protocol.SkillFile{Name: name, Path: config.Tilde(dir), Files: []string{}}
			if len(b) > limit {
				b, f.Truncated = b[:limit], true
			}
			f.Content = string(b)
			root, _ := filepath.EvalSymlinks(dir)
			if root == "" {
				root = dir
			}
			filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
				if err != nil || p == root {
					return nil
				}
				if strings.HasPrefix(d.Name(), ".") {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.IsDir() && !(d.Name() == "SKILL.md" && filepath.Dir(p) == root) {
					if rel, err := filepath.Rel(root, p); err == nil && len(f.Files) < 500 {
						f.Files = append(f.Files, rel)
					}
				}
				return nil
			})
			return a.print(f, func(w io.Writer) {
				fmt.Fprint(w, f.Content)
				if len(f.Files) > 0 {
					fmt.Fprintf(w, "\n--- also in %s:\n", f.Path)
					for _, x := range f.Files {
						fmt.Fprintln(w, "  "+x)
					}
				}
			})
		},
	}
	cmd.Flags().StringVar(&server, "server", "", "the server serving the skill (read through the hub)")
	return cmd
}

func (a *app) skillExportCmd() *cobra.Command {
	out, force, keepBoth := ".", false, false
	cmd := &cobra.Command{
		Use:   "export NAME...",
		Short: "Package skills as .skill files to share",
		Long: "Write each skill to NAME.skill, a zip of its folder that Claude accepts as an upload.\n" +
			"Works for any installed skill, Xcode's, and those in folders the hub serves.",
		Example: "  mcp-hub skills export swiftui-specialist --output ~/Downloads",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			exist := skills.ExistsFail
			switch {
			case force:
				exist = skills.ExistsReplace
			case keepBoth:
				exist = skills.ExistsNumber
			}
			results := []protocol.SkillResult{}
			var why []string
			for _, name := range args {
				r := protocol.SkillResult{Name: name, Status: "exported"}
				err := fmt.Errorf("no installed skill named %s", name)
				if dir := a.skillFolder(name); dir != "" {
					r.To, err = skills.Export(dir, name, config.Expand(out, "."), exist)
				}
				if err != nil {
					r.Status, r.Error = "failed", err.Error()
					why = append(why, r.Error)
				}
				results = append(results, r)
			}
			res := map[string]any{"results": results}
			human := func(w io.Writer) {
				for _, r := range results {
					if r.Status == "failed" {
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					} else {
						fmt.Fprintf(w, "✓ %s\n", config.Tilde(r.To))
					}
				}
			}
			if len(why) > 0 {
				return a.failWith(strings.Join(why, "; "), res, human)
			}
			return a.print(res, human)
		},
	}
	cmd.Flags().StringVarP(&out, "output", "o", out, "the folder to write to")
	cmd.Flags().BoolVar(&force, "force", false, "replace a .skill file that's there")
	cmd.Flags().BoolVar(&keepBoth, "keep-both", false, "if one is there, write \"NAME 2.skill\" beside it")
	cmd.MarkFlagsMutuallyExclusive("force", "keep-both")
	return cmd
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

func (a *app) skillStoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "store [hub|npx]",
		Short: "Show or change where installed skills live",
		Long: "hub keeps the skills MCP Hub manages in its own store and links them into\n" +
			"~/.agents/skills and ~/.claude/skills. npx keeps them in ~/.agents/skills itself,\n" +
			"linked from ~/.claude/skills, the way npx skills does, so both tools share them.\n" +
			"Changing it moves the skills over and repoints the links; agents see no change.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			h := a.skillsHome()
			if len(args) == 0 {
				out := map[string]any{"store": h.StoreKind(), "path": config.Tilde(h.Store)}
				return a.print(out, func(w io.Writer) { fmt.Fprintf(w, "%s (%s)\n", h.StoreKind(), config.Tilde(h.Store)) })
			}
			to := args[0]
			if to != skills.StoreHub && to != skills.StoreNPX {
				return fmt.Errorf("the store is %s or %s, not %q", skills.StoreHub, skills.StoreNPX, to)
			}
			results, err := skills.MigrateStore(h, a.baseSkillsHome().Store, to)
			if err != nil {
				return err
			}
			if err := config.SetSkillsStore(a.layout().ConfigFile, to); err != nil {
				return err
			}
			if c, err := a.dial(); err == nil {
				c.Call(protocol.MethodReload, nil, nil)
				c.Close()
			}
			where := config.Tilde(h.WithStore(to).Store)
			if to == skills.StoreHub {
				where = config.Tilde(a.baseSkillsHome().Store)
			}
			msg := "Installed skills now live in " + where
			out := map[string]any{"message": msg, "store": to, "results": results}
			human := func(w io.Writer) {
				for _, r := range results {
					if r.Status == "failed" {
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					} else {
						fmt.Fprintf(w, "✓ moved %s\n", r.Name)
					}
				}
				fmt.Fprintln(w, msg)
			}
			var why []string
			for _, r := range results {
				if r.Status == "failed" {
					why = append(why, r.Name+": "+r.Error)
				}
			}
			if len(why) > 0 {
				return a.failWith(msg+", except: "+strings.Join(why, "; "), out, human)
			}
			return a.print(out, human)
		},
	}
}

func (a *app) skillSetCmd() *cobra.Command {
	var claude, agents, hub, enabled string
	cmd := &cobra.Command{
		Use:   "set NAME [--claude-code on|off] [--agents on|off] [--hub on|off] [--enabled on|off]",
		Short: "Choose where a managed skill reaches agents",
		Long: "For a skill MCP Hub manages: --claude-code links it into ~/.claude/skills,\n" +
			"--agents into ~/.agents/skills (Codex, npx skills), and --hub has the hub serve it over\n" +
			"MCP. --enabled on turns on Claude Code and agents; off turns all three off.\n" +
			"(For a skill in an agent's folder, `skills manage` it first; --hub still works for\n" +
			"skills the hub serves from a folder.)",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			h := a.skillsHome()
			if enabled != "" {
				on, err := onOff(enabled)
				if err != nil {
					return err
				}
				claude, agents = enabled, enabled
				if !on {
					hub = "off"
				}
			}
			if claude == "" && agents == "" && hub == "" {
				return errors.New("say --claude-code, --agents, --hub or --enabled, each on or off")
			}
			var done []string
			for _, f := range []struct{ value, agent, label string }{{claude, skills.AgentClaude, "Claude Code"}, {agents, skills.AgentAgents, "agents"}} {
				if f.value == "" {
					continue
				}
				on, err := onOff(f.value)
				if err != nil {
					return err
				}
				if err := skills.SetLink(h, name, f.agent, on); err != nil {
					return err
				}
				done = append(done, f.label+" "+map[bool]string{true: "on", false: "off"}[on])
			}
			if hub != "" {
				on, err := onOff(hub)
				if err != nil {
					return err
				}
				if err := a.serveSkill(h, name, on); err != nil {
					return err
				}
				done = append(done, "hub "+map[bool]string{true: "on", false: "off"}[on])
			}
			msg := fmt.Sprintf("%s: %s", name, strings.Join(done, ", "))
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.Flags().StringVar(&claude, "claude-code", "", "link it into ~/.claude/skills (on|off)")
	cmd.Flags().StringVar(&agents, "agents", "", "link it into ~/.agents/skills (on|off)")
	cmd.Flags().StringVar(&hub, "hub", "", "serve it over MCP from the hub (on|off)")
	cmd.Flags().StringVar(&enabled, "enabled", "", "on: Claude Code and agents; off: everywhere")
	return cmd
}

func (a *app) skillManageCmd() *cobra.Command {
	all := false
	yes := false
	keep := ""
	cmd := &cobra.Command{
		Use:   "manage NAME... | --all",
		Short: "Move skills from an agent's folder into MCP Hub, leaving symlinks",
		Long: "Move a skill's folder from ~/.claude/skills or ~/.agents/skills into MCP Hub's store\n" +
			"and leave a symlink where it was, so nothing changes for the agent and MCP Hub can link\n" +
			"it for other agents (and serve it through the hub) too. A skill with its own copy in\n" +
			"both folders: identical copies become one; different ones need --keep agents|claude,\n" +
			"and the copy you don't keep goes to the Trash. --all skips those.",
		RunE: func(cmd *cobra.Command, args []string) error {
			h := a.skillsHome()
			names := args
			if all {
				list, err := skills.List(h, nil, nil)
				if err != nil {
					return err
				}
				names = nil
				for _, s := range list {
					if !s.Managed && s.Copies == nil && (s.Claude == "folder" || s.AgentsLink == "folder") {
						names = append(names, s.Name)
					}
				}
			}
			if len(names) == 0 {
				return errors.New("name skills to manage, or say --all")
			}
			if !yes && !a.json && interactive() && !confirm(fmt.Sprintf("Move %d skill(s) into %s and link them back?", len(names), a.AppName)) {
				return errors.New("nothing moved")
			}
			results := []protocol.SkillResult{}
			failed := false
			for _, n := range names {
				r := protocol.SkillResult{Name: n, Status: "managed"}
				if err := skills.Manage(h, n, keep); err != nil {
					r.Status, r.Error, failed = "failed", err.Error(), true
				}
				results = append(results, r)
			}
			out := map[string]any{"results": results}
			human := func(w io.Writer) {
				for _, r := range results {
					if r.Status == "failed" {
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					} else {
						fmt.Fprintf(w, "✓ %s\n", r.Name)
					}
				}
			}
			if failed {
				var why []string
				for _, r := range results {
					if r.Status == "failed" {
						why = append(why, r.Error)
					}
				}
				return a.failWith(strings.Join(why, "; "), out, human)
			}
			return a.print(out, human)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every skill that lives in an agent's folder (but those with two different copies)")
	cmd.Flags().StringVar(&keep, "keep", "", "for a skill with two different copies: agents or claude (both agents' folders), or store or agent (this store and an agent's folder)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask first")
	return cmd
}

func renderInstalled(w io.Writer, list []protocol.InstalledSkill, command string) {
	if len(list) == 0 {
		fmt.Fprintf(w, "no skills installed (try `%s skills add owner/repo --list`)\n", command)
		return
	}
	fmt.Fprintln(w, "Installed:")
	for _, s := range list {
		from := s.Source
		switch {
		case s.Linkable:
			from = "(app: " + s.Source + ")"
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
			if list, err := skills.List(a.skillsHome(), nil, nil); err == nil {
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

// showServedSkill reads a skill the hub serves, through the hub, starting
// it when it isn't running.
func (a *app) showServedSkill(arg, server string) error {
	params := map[string]any{"uri": arg}
	if server != "" {
		params = map[string]any{"serverName": server, "name": arg}
	}
	c, err := a.dial()
	if err != nil {
		if err := a.startBackground(900); err != nil {
			return fmt.Errorf("the hub isn't running and couldn't start: %v", err)
		}
		if err := a.waitForHub(15 * time.Second); err != nil {
			return fmt.Errorf("the hub didn't start: %v", err)
		}
		if c, err = a.dial(); err != nil {
			return err
		}
	}
	defer c.Close()
	var f protocol.SkillFile
	if err := c.Call(protocol.MethodSkillRead, params, &f); err != nil {
		return err
	}
	return a.print(f, func(w io.Writer) {
		fmt.Fprint(w, f.Content)
		if len(f.Files) > 0 {
			fmt.Fprintf(w, "\n--- also in %s:\n", f.URI)
			for _, x := range f.Files {
				fmt.Fprintln(w, "  "+x)
			}
		}
	})
}
