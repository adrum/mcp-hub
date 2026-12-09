package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/austindrummond/mcp-hub/config"
	"github.com/austindrummond/mcp-hub/protocol"
)

// MARK: import

func (a *app) importCmd() *cobra.Command {
	var req protocol.ImportRequest
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Copy Claude Code's user-scope stdio servers into the hub",
		Long: "Copy the user-scope stdio servers from ~/.claude.json (or --from) into the hub's\n" +
			"config. The agent's config is never changed: the commands that switch it over to the\n" +
			"hub are printed for you to run. Servers that can't be shared yet (porthole, glab) are\n" +
			"left out unless --include names them.",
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
	cmd.Flags().StringArrayVar(&req.Include, "include", nil, "import a server that's normally left out (repeatable)")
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
	fmt.Fprintf(w, "Reading user-scope mcpServers from %s\n", config.Tilde(p.From))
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

func findClaude() string {
	home := config.Home()
	candidates := []string{filepath.Join(home, ".local/bin/claude"), filepath.Join(home, ".claude/local/claude")}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		candidates = append(candidates, filepath.Join(d, "claude"))
	}
	candidates = append(candidates, "/opt/homebrew/bin/claude", "/usr/local/bin/claude")
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

func (a *app) agentsCmd() *cobra.Command {
	check := false
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "Show how to connect agents to the hub",
		Long: "Show the command any stdio MCP client runs to use the hub, and whether Claude Code\n" +
			"has it. --check asks Claude Code (`claude mcp get`), which can take a while.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rep := protocol.AgentsReport{Command: a.ShimCommand}
			claude := protocol.AgentInfo{Name: "claude-code"}
			if p := findClaude(); p != "" {
				claude.Installed, claude.Path = true, p
				if check {
					ok := exec.Command(p, "mcp", "get", a.ServerName).Run() == nil
					claude.Configured = &ok
				}
			}
			rep.Agents = append(rep.Agents, claude)
			return a.print(rep, func(w io.Writer) {
				words := make([]string, len(rep.Command))
				for i, s := range rep.Command {
					words[i] = config.Quote(s)
				}
				fmt.Fprintf(w, "Any stdio MCP client: run %s\n", strings.Join(words, " "))
				switch {
				case !claude.Installed:
					fmt.Fprintln(w, "Claude Code: not found")
				case claude.Configured == nil:
					fmt.Fprintf(w, "Claude Code: found at %s (--check to see whether it has the hub)\n", config.Tilde(claude.Path))
				case *claude.Configured:
					fmt.Fprintln(w, "Claude Code: has the hub")
				default:
					fmt.Fprintf(w, "Claude Code: doesn't have the hub yet (`%s agents add claude-code`)\n", a.Use)
				}
			})
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "ask each agent whether it has the hub")
	add := &cobra.Command{
		Use:   "add claude-code",
		Short: "Add the hub to Claude Code for all your projects (user scope)",
		Long: "Run `claude mcp add --scope user` for the hub. This changes Claude Code's settings;\n" +
			"remove the servers the hub now runs with the commands `import` prints.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "claude-code" && args[0] != "claude" {
				return fmt.Errorf("only claude-code can be added automatically; for others, use the command `%s agents` prints", a.Use)
			}
			p := findClaude()
			if p == "" {
				return fmt.Errorf("Claude Code isn't installed")
			}
			argv := append([]string{"mcp", "add", "--scope", "user", a.ServerName, "--"}, a.ShimCommand...)
			if out, err := exec.Command(p, argv...).CombinedOutput(); err != nil {
				return fmt.Errorf("claude mcp add failed: %s", strings.TrimSpace(string(out)))
			}
			msg := "Added the hub to Claude Code for all your projects"
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	remove := &cobra.Command{
		Use:   "remove claude-code",
		Short: "Take the hub out of Claude Code (user scope)",
		Long:  "Run `claude mcp remove --scope user` for the hub. Your other Claude Code servers stay.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "claude-code" && args[0] != "claude" {
				return fmt.Errorf("only claude-code can be changed automatically")
			}
			p := findClaude()
			if p == "" {
				return fmt.Errorf("Claude Code isn't installed")
			}
			msg := "Claude Code no longer uses the hub"
			if exec.Command(p, "mcp", "get", a.ServerName).Run() != nil {
				msg = "Claude Code didn't have the hub"
			} else if out, err := exec.Command(p, "mcp", "remove", "--scope", "user", a.ServerName).CombinedOutput(); err != nil {
				return fmt.Errorf("claude mcp remove failed: %s", strings.TrimSpace(string(out)))
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.AddCommand(add, remove)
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
			for _, s := range a.DaemonCommand {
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
			exec.Command("/bin/launchctl", "bootout", domain+"/"+a.LaunchAgentLabel).Run()
			if err := a.stopRunningHub(10 * time.Second); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
				return err
			}
			if out, err := exec.Command("/bin/launchctl", "bootstrap", domain, path).CombinedOutput(); err != nil {
				return fmt.Errorf("launchctl bootstrap failed: %s", strings.TrimSpace(string(out)))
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
	syscall.Kill(st.PID, syscall.SIGTERM)
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if c, err := a.dial(); err != nil {
			return nil
		} else {
			c.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	syscall.Kill(st.PID, syscall.SIGKILL)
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
