package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/agents"
	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

func (a *app) hubNames() []string {
	return []string{a.ServerName, filepath.Base(a.ShimCommand[0])}
}

func (a *app) backupDir() string {
	return filepath.Join(filepath.Dir(a.layout().CacheDir), "backups")
}

// agentReport is an agent's servers, each marked against the hub.
func (a *app) agentReport(ag agents.Agent) (protocol.AgentServers, error) {
	rep := protocol.AgentServers{Agent: ag.ID(), Name: ag.Name(), Installed: ag.CLI() != "", Config: config.Tilde(ag.ConfigFile()), Servers: []protocol.AgentServer{}}
	if !rep.Installed {
		return rep, nil
	}
	list, err := ag.List()
	if err != nil {
		return rep, err
	}
	cfg, _ := config.Load(a.layout().ConfigFile)
	if cfg == nil {
		cfg = &config.Config{}
	}
	for _, s := range list {
		s.IsHub = config.IsHub(s.Name, s.Command, a.hubNames())
		if s.IsHub {
			rep.HubAdded = true
		}
		if hs, ok := cfg.Server(s.Name); ok {
			s.InHub = true
			s.SameAsHub = (s.Transport == "stdio" || s.Transport == "http") && config.SameLaunch(hs, asConfig(s))
		}
		switch {
		case s.IsHub:
			s.Why = "this is " + a.AppName
		case s.Transport != "stdio" && s.Transport != "http":
			s.Why = a.AppName + " connects to remote servers over Streamable HTTP, not " + s.Transport
		case s.Transport == "http":
			s.Shareable = true
			s.Caution = fmt.Sprintf("If it needs a sign-in (OAuth), sign %s in to it once after moving: Sign In in %s, or `%s servers login %s`.", a.AppName, a.AppName, a.command(), s.Name)
		default:
			s.Why, s.Mode = unshareable(s)
			s.Shareable = s.Why == ""
			if m, ok := config.ModeFor[s.Name]; ok && s.Shareable {
				s.Mode = m
			}
			switch s.Mode {
			case config.ModePerSession:
				s.Caution = a.AppName + " runs one for each session, since it keeps state for whoever uses it."
			case config.ModePerProject:
				s.Caution = a.AppName + " runs one for each project folder, since it works on the folder a session runs in."
			}
		}
		rep.Servers = append(rep.Servers, s)
	}
	return rep, nil
}

// interpreters run a script named by their first argument.
var interpreters = map[string]bool{
	"php": true, "node": true, "python": true, "python3": true, "ruby": true,
	"bun": true, "deno": true, "bash": true, "sh": true, "zsh": true, "perl": true,
}

// unshareable says why one process can't serve every session, or "".
// unshareable says why a server can't move to the hub at all, or the mode
// it needs there: per-session for one an app bundles (it may keep state
// for each session), per-project for one that runs relative to the
// session's folder.
func unshareable(s protocol.AgentServer) (why, mode string) {
	home := config.Home()
	switch {
	case strings.HasPrefix(s.Command, filepath.Join(home, ".codex", "plugins")+"/"):
		return "it comes with a Codex plugin, which manages it", ""
	case strings.Contains(s.Command, ".app/") && !strings.Contains(s.Command, "MCP Hub.app/"):
		return "", config.ModePerSession
	case s.Cwd == "." || strings.HasPrefix(s.Cwd, "./") || strings.HasPrefix(s.Command, "./"):
		return "", config.ModePerProject
	}
	if interpreters[filepath.Base(s.Command)] {
		for _, a := range s.Args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			for _, x := range s.Args {
				if strings.Contains(x, ".app/") {
					return "", config.ModePerSession
				}
			}
			if !filepath.IsAbs(a) {
				return "", config.ModePerProject
			}
			break
		}
	}
	return "", ""
}

func asConfig(s protocol.AgentServer) config.Server {
	env := s.Env
	if env == nil {
		env = map[string]string{}
	}
	args := s.Args
	if args == nil {
		args = []string{}
	}
	mode := s.Mode
	if mode == "" {
		mode = config.ModeShared
	}
	if s.Transport == "http" {
		return config.Server{Name: s.Name, URL: s.URL, Headers: s.Headers, Args: []string{}, Env: map[string]string{}, Enabled: true, Mode: mode}
	}
	return config.Server{Name: s.Name, Command: s.Command, Args: args, Env: env, Cwd: s.Cwd, Enabled: true, Mode: mode}
}

func (a *app) agentServersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "servers [" + agents.IDs + "]",
		Short: "List and change the MCP servers your agents run themselves",
		Long: "Each agent has its own MCP servers besides MCP Hub. These commands list them, add,\n" +
			"change and remove them (Claude Code and Codex through their own CLIs, Claude Desktop,\n" +
			"Grok Build, VS Code and OpenCode in their config files), backing up the config first, and\n" +
			"move them to the hub.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			list := agents.All()
			if len(args) == 1 {
				ag, err := agents.Get(args[0])
				if err != nil {
					return err
				}
				list = []agents.Agent{ag}
			}
			var reps []protocol.AgentServers
			for _, ag := range list {
				rep, err := a.agentReport(ag)
				if err != nil {
					if len(list) == 1 {
						return err
					}
					// One unreadable config doesn't hide the other agents.
					rep.Error = err.Error()
				}
				reps = append(reps, rep)
			}
			return a.print(map[string]any{"agents": reps}, func(w io.Writer) {
				for _, rep := range reps {
					if !rep.Installed {
						fmt.Fprintf(w, "%s: not installed\n\n", rep.Name)
						continue
					}
					fmt.Fprintf(w, "%s (%s)\n", rep.Name, rep.Config)
					if rep.Error != "" {
						fmt.Fprintf(w, "  can't read it: %s\n\n", rep.Error)
						continue
					}
					tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
					for _, s := range rep.Servers {
						what := s.URL
						if s.Transport == "stdio" {
							what = config.CommandLine(asConfig(s))
						}
						note := ""
						switch {
						case s.IsHub:
							note = a.AppName
						case s.SameAsHub:
							note = "also in the hub (move to drop the duplicate)"
						case s.InHub:
							note = "the hub has a different " + s.Name
						case !s.Shareable:
							note = "stays: " + s.Why
						}
						fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", s.Name, s.Transport, what, note)
					}
					tw.Flush()
					fmt.Fprintln(w)
				}
			})
		},
	}
	cmd.AddCommand(a.agentServerAddCmd(false), a.agentServerAddCmd(true), a.agentServerRemoveCmd(), a.agentServerMoveCmd())
	return cmd
}

// agentServerAddCmd is `add` or (replace) `set`.
func (a *app) agentServerAddCmd(replace bool) *cobra.Command {
	var env, headers []string
	var line, url, cwd string
	use, short := "add AGENT NAME [--env K=V]... (-- COMMAND [ARGS...] | --url URL)", "Add an MCP server to an agent"
	if replace {
		use, short = "set AGENT NAME [--env K=V]... (-- COMMAND [ARGS...] | --url URL)", "Change one of an agent's MCP servers (replaces its definition)"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Example: "  mcp-hub agents servers add claude-code sentry --env SENTRY_ACCESS_TOKEN=... -- npx -y @sentry/mcp-server\n" +
			"  mcp-hub agents servers add codex docs --url https://example.com/mcp",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ag, err := agents.Get(args[0])
			if err != nil {
				return err
			}
			s := protocol.AgentServer{Name: args[1], Transport: "stdio", Cwd: cwd, Enabled: true}
			if url != "" {
				s.Transport, s.URL = "http", url
				if len(args) > 2 || line != "" {
					return errors.New("give a command or --url, not both")
				}
			} else {
				words, err := commandWords(line, args[2:])
				if err != nil {
					return err
				}
				if len(words) == 0 {
					return errors.New("give the command after --, or --url")
				}
				s.Command, s.Args = words[0], words[1:]
			}
			if s.Env, err = envFlags(env); err != nil {
				return err
			}
			if s.Headers, err = envFlags(headers); err != nil {
				return err
			}
			if _, err := agents.Backup(ag, a.backupDir()); err != nil {
				return fmt.Errorf("can't back up %s: %w", config.Tilde(ag.ConfigFile()), err)
			}
			msg := fmt.Sprintf("Added %s to %s", s.Name, ag.Name())
			if replace {
				list, err := ag.List()
				if err != nil {
					return err
				}
				var old *protocol.AgentServer
				for i := range list {
					if list[i].Name == s.Name {
						old = &list[i]
					}
				}
				if old == nil {
					return fmt.Errorf("%s has no server named %s", ag.Name(), s.Name)
				}
				if err := agents.Replace(ag, *old, s); err != nil {
					return err
				}
				msg = fmt.Sprintf("Updated %s in %s", s.Name, ag.Name())
			} else if err := ag.Add(s); err != nil {
				return err
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.Flags().StringArrayVar(&env, "env", nil, "an environment variable (KEY=VALUE, repeatable)")
	cmd.Flags().StringArrayVar(&headers, "header", nil, "an HTTP header for a remote server (KEY=VALUE, repeatable)")
	cmd.Flags().StringVar(&line, "command-line", "", "the command as one string, split like a shell would")
	cmd.Flags().StringVar(&url, "url", "", "a remote (streamable HTTP) server's URL")
	cmd.Flags().StringVar(&cwd, "cwd", "", "the folder it runs in")
	return cmd
}

func (a *app) agentServerRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove AGENT NAME...",
		Short: "Remove MCP servers from an agent",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ag, err := agents.Get(args[0])
			if err != nil {
				return err
			}
			if _, err := agents.Backup(ag, a.backupDir()); err != nil {
				return fmt.Errorf("can't back up %s: %w", config.Tilde(ag.ConfigFile()), err)
			}
			for _, n := range args[1:] {
				if err := ag.Remove(n); err != nil {
					return err
				}
			}
			msg := fmt.Sprintf("Removed %s from %s", strings.Join(args[1:], ", "), ag.Name())
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}

// moveToHub copies one agent server into the hub (unless the hub already
// runs the same thing) and, unless keep, takes it out of the agent.
func (a *app) moveToHub(ag agents.Agent, s protocol.AgentServer, keep bool) error {
	if !s.Shareable {
		return fmt.Errorf("%s stays in %s: %s", s.Name, ag.Name(), s.Why)
	}
	if s.InHub && !s.SameAsHub {
		return fmt.Errorf("%s already has a different server named %s; rename or remove one first", a.AppName, s.Name)
	}
	if !s.InHub {
		hs := asConfig(s)
		if c, err := a.dial(); err == nil {
			_, err = c.Edit(protocol.MethodServerAdd, map[string]any{"server": hs})
			c.Close()
			if err != nil {
				return err
			}
		} else if _, err := config.AddServer(a.layout().ConfigFile, hs); err != nil {
			return err
		}
	}
	if keep {
		return nil
	}
	return ag.Remove(s.Name)
}

// asAgentServer is a hub server as an agent would run it.
func asAgentServer(s config.Server) protocol.AgentServer {
	if s.URL != "" {
		return protocol.AgentServer{Name: s.Name, Transport: "http", URL: s.URL, Headers: s.Headers, Enabled: true}
	}
	return protocol.AgentServer{Name: s.Name, Transport: "stdio", Command: s.Command, Args: s.Args, Env: s.Env, Cwd: s.Cwd, Enabled: true}
}

// moveToAgent gives an agent the hub's server (unless it already runs the
// same thing) and, unless keep, takes it out of the hub.
func (a *app) moveToAgent(ag agents.Agent, rep protocol.AgentServers, hs config.Server, keep bool) error {
	have := false
	for _, s := range rep.Servers {
		if s.Name != hs.Name {
			continue
		}
		if s.IsHub {
			return fmt.Errorf("%s already names %s itself in %s", hs.Name, a.AppName, ag.Name())
		}
		if !config.SameLaunch(hs, asConfig(s)) {
			return fmt.Errorf("%s already has a different server named %s; rename or remove one first", ag.Name(), hs.Name)
		}
		have = true
	}
	if !have {
		if err := ag.Add(asAgentServer(hs)); err != nil {
			return err
		}
	}
	if keep {
		return nil
	}
	name := hs.Name
	if c, err := a.dial(); err == nil {
		defer c.Close()
		_, err = c.Edit(protocol.MethodServerRemove, map[string]any{"name": name})
		return err
	}
	_, err := config.RemoveServer(a.layout().ConfigFile, name)
	return err
}

func (a *app) serverMoveCmd() *cobra.Command {
	var to string
	keep := false
	cmd := &cobra.Command{
		Use:   "move NAME... --to AGENT",
		Short: "Move hub servers back to an agent, to run there itself",
		Long: "Add each server to the agent (" + strings.ReplaceAll(agents.IDs, "|", ", ") + ") as the hub runs it,\n" +
			"backing up the agent's config first, then take it out of the hub. --keep leaves it in\n" +
			"the hub too. The agent starts its own copy, so other agents stop getting it unless\n" +
			"you keep it in the hub.",
		Example: "  mcp-hub servers move sentry --to claude-code\n  mcp-hub servers move docs --to cursor --keep",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if to == "" {
				return errors.New("say which agent with --to")
			}
			ag, err := agents.Get(to)
			if err != nil {
				return err
			}
			rep, err := a.agentReport(ag)
			if err != nil {
				return err
			}
			if !rep.Installed {
				return fmt.Errorf("%s isn't installed", ag.Name())
			}
			cfg, err := config.Load(a.layout().ConfigFile)
			if err != nil {
				return err
			}
			if _, err := agents.Backup(ag, a.backupDir()); err != nil {
				return fmt.Errorf("can't back up %s: %w", config.Tilde(ag.ConfigFile()), err)
			}
			results := []protocol.SkillResult{}
			for _, name := range args {
				r := protocol.SkillResult{Name: name, Status: "moved"}
				if keep {
					r.Status = "copied"
				}
				if hs, ok := cfg.Server(name); !ok {
					r.Status, r.Error = "failed", a.AppName+" has no server named "+name
				} else if err := a.moveToAgent(ag, rep, hs, keep); err != nil {
					r.Status, r.Error = "failed", err.Error()
				}
				results = append(results, r)
			}
			out := map[string]any{"results": results}
			human := func(w io.Writer) {
				for _, r := range results {
					switch r.Status {
					case "failed":
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					case "copied":
						fmt.Fprintf(w, "✓ %s now runs in %s too\n", r.Name, ag.Name())
					default:
						fmt.Fprintf(w, "✓ %s now runs in %s instead of the hub\n", r.Name, ag.Name())
					}
				}
			}
			var why []string
			for _, r := range results {
				if r.Status == "failed" {
					why = append(why, r.Error)
				}
			}
			if len(why) > 0 {
				return a.failWith(strings.Join(why, "; "), out, human)
			}
			return a.print(out, human)
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "the agent: "+agents.IDs)
	cmd.Flags().BoolVar(&keep, "keep", false, "keep it in the hub too")
	return cmd
}

func (a *app) agentServerMoveCmd() *cobra.Command {
	all, keep := false, false
	cmd := &cobra.Command{
		Use:   "move AGENT NAME... | --all",
		Short: "Move an agent's MCP servers to the hub",
		Long: "Copy each server into the hub (if the hub doesn't already run the same thing), take it\n" +
			"out of the agent, and make sure the agent has MCP Hub, so it gets the server through\n" +
			"the hub. --all moves every server that can be shared.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ag, err := agents.Get(args[0])
			if err != nil {
				return err
			}
			rep, err := a.agentReport(ag)
			if err != nil {
				return err
			}
			want := map[string]bool{}
			for _, n := range args[1:] {
				want[n] = true
			}
			if !all && len(want) == 0 {
				return errors.New("name servers to move, or say --all")
			}
			if !keep {
				if _, err := agents.Backup(ag, a.backupDir()); err != nil {
					return fmt.Errorf("can't back up %s: %w", config.Tilde(ag.ConfigFile()), err)
				}
			}
			results := []protocol.SkillResult{}
			for _, s := range rep.Servers {
				if !(want[s.Name] || (all && s.Shareable)) {
					continue
				}
				delete(want, s.Name)
				r := protocol.SkillResult{Name: s.Name, Status: "moved"}
				if keep {
					r.Status = "copied"
				}
				if err := a.moveToHub(ag, s, keep); err != nil {
					r.Status, r.Error = "failed", err.Error()
				}
				results = append(results, r)
			}
			for n := range want {
				results = append(results, protocol.SkillResult{Name: n, Status: "failed", Error: fmt.Sprintf("%s has no server named %s", ag.Name(), n)})
			}
			moved := 0
			for _, r := range results {
				if r.Status == "moved" {
					moved++
				}
			}
			// --keep leaves the agent as it was: it doesn't get the hub either.
			if moved > 0 && !rep.HubAdded {
				if err := ag.Add(protocol.AgentServer{Name: a.ServerName, Transport: "stdio", Command: a.ShimCommand[0], Args: a.ShimCommand[1:]}); err != nil {
					return fmt.Errorf("moved, but adding %s to %s failed: %w", a.AppName, ag.Name(), err)
				}
			}
			out := map[string]any{"results": results}
			human := func(w io.Writer) {
				for _, r := range results {
					if r.Status == "failed" {
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					} else if r.Status == "copied" {
						fmt.Fprintf(w, "✓ %s now runs in the hub too\n", r.Name)
					} else {
						fmt.Fprintf(w, "✓ %s now runs in the hub\n", r.Name)
					}
				}
			}
			var why []string
			for _, r := range results {
				if r.Status == "failed" {
					why = append(why, r.Error)
				}
			}
			if len(why) > 0 {
				return a.failWith(strings.Join(why, "; "), out, human)
			}
			return a.print(out, human)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every server that can be shared")
	cmd.Flags().BoolVar(&keep, "keep", false, "copy into the hub and leave the agent's config alone (it isn't given the hub either)")
	return cmd
}
