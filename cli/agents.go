package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/agents"
	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/internal/proc"
	"github.com/adrum/mcp-hub/oauth"
	"github.com/adrum/mcp-hub/protocol"
)

// MARK: import

func (a *app) importCmd() *cobra.Command {
	var req protocol.ImportRequest
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Copy Claude Code's user-scope stdio servers into the hub",
		Long: "Copy the user-scope stdio servers from ~/.claude.json (or --from) into the hub's\n" +
			"config. The agent's config is never changed: the commands that switch it over to the\n" +
			"hub are printed for you to run. Servers that keep state for each session (porthole)\n" +
			"come in per session, and ones that work on the session's folder (glab) per project.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var plan *protocol.ImportPlan
			var err error
			if c, derr := a.dial(); derr == nil {
				defer c.Close()
				plan, err = c.Import(req)
			} else {
				plan, err = config.Import(a.importOptions(req))
			}
			if err != nil {
				return err
			}
			return a.print(plan, func(w io.Writer) { renderImport(w, plan) })
		},
	}
	cmd.Flags().BoolVarP(&req.DryRun, "dry-run", "n", false, "only show what would be imported")
	cmd.Flags().BoolVar(&req.Force, "force", false, "replace servers registered with a different command")
	cmd.Flags().StringVar(&req.From, "from", "", "the agent config to read (default ~/.claude.json)")
	cmd.Flags().StringArrayVar(&req.Include, "include", nil, "(nothing is left out any more; kept for compatibility)")
	cmd.Flags().MarkHidden("include")
	return cmd
}

func (a *app) importOptions(req protocol.ImportRequest) config.ImportOptions {
	return config.ImportOptions{
		ImportRequest: req, ConfigFile: a.layout().ConfigFile,
		HubNames:   []string{a.ServerName, filepath.Base(a.ShimCommand[0])},
		AddCommand: a.ShimCommand, ServerName: a.ServerName,
	}
}

func renderImport(w io.Writer, p *protocol.ImportPlan) {
	fmt.Fprintf(w, "Reading servers from %s\n", config.Tilde(p.From))
	verb := "Imported into"
	if p.DryRun {
		verb = "Would import into"
	}
	var stdio, remote, skipped []protocol.ImportItem
	for _, it := range p.Items {
		switch it.Action {
		case "remote":
			remote = append(remote, it)
		case "skipped":
			skipped = append(skipped, it)
		default:
			stdio = append(stdio, it)
		}
	}
	if len(stdio) == 0 {
		fmt.Fprintln(w, "\nNo stdio servers to import.")
	} else {
		fmt.Fprintf(w, "\n%s %s:\n", verb, config.Tilde(p.Config))
		for _, it := range stdio {
			mark, note := "+", ""
			switch it.Action {
			case "unchanged":
				mark, note = "=", "  (already registered)"
			case "replace":
				mark, note = "~", "  (replaces the registered command)"
			case "conflict":
				mark, note = "!", "  ("+it.Reason+")"
			}
			fmt.Fprintf(w, "  %s %-20s %s%s\n", mark, it.Name, it.Command, note)
			if len(it.EnvKeys) > 0 {
				fmt.Fprintf(w, "      env: %s\n", strings.Join(it.EnvKeys, ", "))
			}
		}
	}
	if len(remote) > 0 {
		fmt.Fprintln(w, "\nLeft in Claude Code (not stdio):")
		for _, it := range remote {
			fmt.Fprintf(w, "  - %s (%s)\n", it.Name, it.Reason)
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintln(w, "\nLeft out:")
		for _, it := range skipped {
			fmt.Fprintf(w, "  - %s: %s\n", it.Name, it.Reason)
		}
	}
	fmt.Fprintf(w, "\n%s was not changed.", config.Tilde(p.From))
	if len(p.Commands) == 0 {
		fmt.Fprintln(w)
		return
	}
	fmt.Fprintln(w, " To switch Claude Code over to the hub, run:")
	fmt.Fprintln(w)
	for _, c := range p.Commands {
		fmt.Fprintf(w, "  %s\n", c)
	}
	fmt.Fprintf(w, "\nBack up %s first; restoring it switches back.\n", config.Tilde(p.From))
}

// MARK: agents

func (a *app) agentsCmd() *cobra.Command {
	check := false
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "Connect agents to the hub and manage their own MCP servers",
		Long: "Show the command any stdio MCP client runs to use the hub, and whether each agent\n" +
			"(Claude Code, Codex, Claude Desktop, Grok Build, VS Code, OpenCode) has it. `agents servers` lists and changes the MCP servers they run themselves.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rep := protocol.AgentsReport{Command: a.ShimCommand, Agents: []protocol.AgentInfo{}}
			for _, ag := range agents.All() {
				info := protocol.AgentInfo{Name: ag.ID(), Path: ag.CLI(), Installed: ag.CLI() != ""}
				if info.Installed {
					if r, err := a.agentReport(ag); err == nil {
						on := r.HubAdded
						info.Configured = &on
					}
				}
				if inh, ok := ag.(agents.Inheriting); ok {
					info.InheritsFrom = inh.InheritsFrom()
					for _, id := range info.InheritsFrom {
						if from, err := agents.Get(id); err == nil && from.CLI() != "" {
							if r, err := a.agentReport(from); err == nil && r.HubAdded {
								info.HubVia = append(info.HubVia, id)
							}
						}
					}
				}
				rep.Agents = append(rep.Agents, info)
			}
			_ = check
			return a.print(rep, func(w io.Writer) {
				words := make([]string, len(rep.Command))
				for i, s := range rep.Command {
					words[i] = config.Quote(s)
				}
				fmt.Fprintf(w, "Any stdio MCP client: run %s\n", strings.Join(words, " "))
				for _, info := range rep.Agents {
					ag, _ := agents.Get(info.Name)
					switch {
					case !info.Installed:
						fmt.Fprintf(w, "%s: not found\n", ag.Name())
					case info.Configured != nil && *info.Configured:
						fmt.Fprintf(w, "%s: has the hub\n", ag.Name())
					case len(info.HubVia) > 0:
						fmt.Fprintf(w, "%s: has the hub through %s\n", ag.Name(), strings.Join(info.HubVia, " and "))
					default:
						fmt.Fprintf(w, "%s: doesn't have the hub yet (`%s agents add %s`)\n", ag.Name(), a.Use, info.Name)
					}
				}
			})
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "(kept for compatibility; agents are always checked)")
	hubEntry := func() protocol.AgentServer {
		return protocol.AgentServer{Name: a.ServerName, Transport: "stdio", Command: a.ShimCommand[0], Args: a.ShimCommand[1:]}
	}
	add := &cobra.Command{
		Use:   "add " + agents.IDs,
		Short: "Add the hub to an agent for all your projects (user scope)",
		Long: "Add MCP Hub to the agent through its own CLI. Move the servers the hub now runs out of\n" +
			"the agent with `agents servers move`.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ag, err := agents.Get(args[0])
			if err != nil {
				return err
			}
			if r, err := a.agentReport(ag); err == nil && r.HubAdded {
				msg := ag.Name() + " already has the hub"
				return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
			}
			if _, err := agents.Backup(ag, a.backupDir()); err != nil {
				return err
			}
			if err := ag.Add(hubEntry()); err != nil {
				return err
			}
			msg := "Added the hub to " + ag.Name() + " for all your projects"
			if ag.ID() == agents.ClaudeDesktop {
				msg += "; quit and reopen Claude Desktop to load it"
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	remove := &cobra.Command{
		Use:   "remove " + agents.IDs,
		Short: "Take the hub out of an agent (user scope)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ag, err := agents.Get(args[0])
			if err != nil {
				return err
			}
			r, err := a.agentReport(ag)
			if err != nil {
				return err
			}
			msg := ag.Name() + " didn't have the hub"
			for _, s := range r.Servers {
				if s.IsHub {
					if _, err := agents.Backup(ag, a.backupDir()); err != nil {
						return err
					}
					if err := ag.Remove(s.Name); err != nil {
						return err
					}
					msg = ag.Name() + " no longer uses the hub"
				}
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.AddCommand(add, remove, a.agentServersCmd())
	return cmd
}

// MARK: config

func (a *app) configCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show where the hub keeps its config, cache, socket and log",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			l := a.layout()
			return a.print(l, func(w io.Writer) {
				fmt.Fprintf(w, "config: %s\ncache:  %s\nsocket: %s\nlog:    %s\n", l.ConfigFile, l.CacheDir, l.Socket, l.LogFile)
			})
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "client-metadata [URL]",
		Short: "Print the OAuth client ID metadata document to serve at URL",
		Long: "Authorization servers that support client ID metadata documents take MCP Hub's\n" +
			"client id as a URL and read this document from it, instead of MCP Hub registering\n" +
			"itself. Serve it over HTTPS at URL and point MCP Hub there with\n" +
			"MCP_HUB_OAUTH_CLIENT_URL (or Options.OAuthClientURL when embedding).",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			u := oauth.ClientMetadataURL
			if len(args) == 1 {
				u = args[0]
			}
			if !strings.HasPrefix(u, "https://") {
				return errors.New("give the HTTPS URL the document will be served at")
			}
			doc := oauth.ClientMetadata(u)
			b, _ := json.MarshalIndent(doc, "", "  ")
			return a.print(doc, func(w io.Writer) { fmt.Fprintln(w, string(b)) })
		},
	})
	return cmd
}

// MARK: LaunchAgent

func (a *app) plistPath() string {
	return filepath.Join(config.Home(), "Library", "LaunchAgents", a.LaunchAgentLabel+".plist")
}

// launchAgentState is installed, not installed, or unavailable (a test
// setup, or an app that runs the hub itself, can't install it).
func (a *app) launchAgentState() string {
	switch {
	case !config.IsDefault() || len(a.DaemonCommand) == 0:
		return "unavailable"
	case a.launchAgentInstalled():
		return "installed"
	}
	return "not installed"
}

func (a *app) launchAgentInstalled() bool {
	_, err := os.Stat(a.plistPath())
	return err == nil
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// associated ties the LaunchAgent to the app that holds program, so macOS
// shows it under the app's name in Login Items rather than the binary's.
func associated(program string) string {
	i := strings.Index(program, ".app/Contents/MacOS/")
	if i < 0 {
		return ""
	}
	info := program[:i+len(".app")] + "/Contents/Info.plist"
	out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :CFBundleIdentifier", info).Output()
	id := strings.TrimSpace(string(out))
	if err != nil || id == "" {
		return ""
	}
	return fmt.Sprintf("\n  <key>AssociatedBundleIdentifiers</key>\n  <array><string>%s</string></array>", xmlEscape(id))
}

func (a *app) installCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Run the hub as a LaunchAgent, so it starts at login and restarts if it stops",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !config.IsDefault() {
				return fmt.Errorf("This is a test setup (MCP_HUB_HOME, MCP_HUB_SOCKET_DIR or MCP_HUB_CONFIG is set), so the LaunchAgent can't be installed")
			}
			if len(a.DaemonCommand) == 0 {
				return fmt.Errorf("This build runs the hub itself; there's nothing to install")
			}
			l := a.layout()
			os.MkdirAll(filepath.Dir(l.LogFile), 0o700)
			var progArgs strings.Builder
			for _, s := range append(append([]string{}, a.DaemonCommand...), "--take-over") {
				fmt.Fprintf(&progArgs, "<string>%s</string>", xmlEscape(s))
			}
			plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>%s</array>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>%s</string></dict>
  <key>WorkingDirectory</key><string>/</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardErrorPath</key><string>%s</string>%s
</dict>
</plist>
`, a.LaunchAgentLabel, progArgs.String(), xmlEscape(config.ChildPath()), xmlEscape(l.LogFile), associated(a.DaemonCommand[0]))
			path := a.plistPath()
			os.MkdirAll(filepath.Dir(path), 0o755)
			domain := fmt.Sprintf("gui/%d", os.Getuid())
			// Replace a previous registration (say, from an older binary path),
			// and any hub still running, so the new one can take the socket.
			target := domain + "/" + a.LaunchAgentLabel
			// The plist is written first: sessions whose hub went away load
			// the LaunchAgent themselves, and should get the new one.
			if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
				return err
			}
			exec.Command("/bin/launchctl", "bootout", target).Run()
			// bootout returns before launchd has removed the job; bootstrapping
			// again before that fails ("Input/output error").
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
				if exec.Command("/bin/launchctl", "print", target).Run() != nil {
					break
				}
			}
			if err := a.stopRunningHub(10 * time.Second); err != nil {
				return err
			}
			var out []byte
			var err error
			for try := 0; ; try++ {
				if out, err = exec.Command("/bin/launchctl", "bootstrap", domain, path).CombinedOutput(); err == nil {
					break
				}
				// A session's shim loaded it meanwhile (from the new plist).
				if exec.Command("/bin/launchctl", "print", target).Run() == nil {
					break
				}
				if try == 4 {
					return fmt.Errorf("launchctl bootstrap failed: %s", strings.TrimSpace(string(out)))
				}
				time.Sleep(time.Duration(try+1) * 300 * time.Millisecond)
			}
			msg := "The hub now starts at login and restarts if it stops"
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) {
				fmt.Fprintf(w, "%s\ninstalled %s\nlog: %s\n", msg, config.Tilde(path), config.Tilde(l.LogFile))
			})
		},
	}
}

// stopRunningHub asks a running hub to exit and waits until its socket is
// free (SIGKILL after the wait).
func (a *app) stopRunningHub(wait time.Duration) error {
	c, err := a.dial()
	if err != nil {
		return nil
	}
	st, err := c.Status()
	c.Close()
	if err != nil || st.PID <= 0 {
		return nil
	}
	proc.Signal(st.PID, syscall.SIGTERM)
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if c, err := a.dial(); err != nil {
			return nil
		} else {
			c.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	proc.Signal(st.PID, syscall.SIGKILL)
	time.Sleep(300 * time.Millisecond)
	return nil
}

func (a *app) uninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the LaunchAgent (agents still start the hub when they need it)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			exec.Command("/bin/launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), a.LaunchAgentLabel)).Run()
			msg := "The LaunchAgent wasn't installed"
			if err := os.Remove(a.plistPath()); err == nil {
				msg = "The hub no longer starts at login"
			} else if !os.IsNotExist(err) {
				return err
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}
