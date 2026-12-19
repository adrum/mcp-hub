package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/client"
	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/daemon"
	"github.com/adrum/mcp-hub/protocol"
	"github.com/adrum/mcp-hub/shim"
)

func (a *app) shim(l config.Layout) error {
	idle := 900
	if s, err := strconv.Atoi(os.Getenv("MCP_HUB_IDLE_EXIT")); err == nil {
		idle = s
	}
	return shim.Run(shim.Options{
		Socket:   l.Socket,
		StartHub: func() error { return a.startBackground(idle) },
		Hint:     fmt.Sprintf("Check `%s status`.", a.Use),
	})
}

// MARK: status

// snapshot is everything a UI shows, from the hub or (when it isn't
// running) from the config.
func (a *app) snapshot(c *client.Client) protocol.Snapshot {
	l := a.layout()
	if c != nil {
		st, err1 := c.Status()
		sv, err2 := c.Servers()
		sk, err3 := c.Skills()
		if err1 == nil && err2 == nil && err3 == nil {
			st.Custom = !config.IsDefault()
			return protocol.Snapshot{Status: st, Servers: sv, Skills: sk}
		}
	}
	snap := protocol.Snapshot{Status: protocol.Status{Socket: l.Socket, Config: l.ConfigFile, Log: l.LogFile, Custom: !config.IsDefault()}}
	if a.LaunchAgentLabel != "" {
		snap.Status.LaunchAgent = a.launchAgentState()
	}
	cfg, err := config.Load(l.ConfigFile)
	if err != nil {
		cfg = &config.Config{Skipped: []protocol.Skipped{{Name: "config", Reason: err.Error()}}}
	}
	snap.Servers = daemon.OfflineServers(cfg, l)
	snap.Status.Servers = len(snap.Servers.Servers)
	cfg.BuiltinSkillFolders = a.BuiltinSkillFolders
	snap.Skills = daemon.LocalSkillsReport(cfg, l, a.skillsHome())
	snap.Status.Skills = len(snap.Skills.Skills)
	return snap
}

func (a *app) statusCmd() *cobra.Command {
	watch := false
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the hub, its servers and sessions",
		Long: "Show the hub, its servers and sessions.\n\n" +
			"With --watch --json it prints a snapshot (status, servers, skills) as one line of\n" +
			"JSON, then another whenever something changes, until interrupted. UIs read this.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if watch {
				return a.watch()
			}
			c, err := a.dial()
			if err == nil {
				defer c.Close()
			} else {
				c = nil
			}
			snap := a.snapshot(c)
			var sessions protocol.SessionsReport
			if c != nil {
				sessions, _ = c.Sessions()
			}
			return a.print(snap.Status, func(w io.Writer) { a.renderStatus(w, snap, sessions) })
		},
	}
	cmd.Flags().BoolVar(&watch, "watch", false, "keep printing snapshots as the hub changes")
	return cmd
}

func (a *app) renderStatus(w io.Writer, snap protocol.Snapshot, sessions protocol.SessionsReport) {
	st := snap.Status
	if st.Running {
		fmt.Fprintf(w, "hub: %s (pid %d) on %s\n", st.Version, st.PID, config.Tilde(st.Socket))
	} else {
		fmt.Fprintf(w, "hub: not running (socket %s)\n", config.Tilde(st.Socket))
	}
	if st.LaunchAgent != "" {
		fmt.Fprintf(w, "LaunchAgent: %s\n", st.LaunchAgent)
	}
	fmt.Fprintf(w, "config: %s\nlog: %s\n", config.Tilde(st.Config), config.Tilde(st.Log))
	fmt.Fprintf(w, "servers: %d configured, %d running (%s), %d tools, %d skills\n", st.Servers, st.Up, mib(st.MemoryKiB), st.Tools, st.Skills)
	if st.Running {
		fmt.Fprintf(w, "sessions: %d\n", len(sessions.Sessions))
		for _, s := range sessions.Sessions {
			client := s.Client
			if client == "" {
				client = "unknown client"
			}
			fmt.Fprintf(w, "  #%d %s (pid %d, %s)\n", s.ID, config.Tilde(s.Cwd), s.PPID, client)
		}
	}
}

// watch prints a snapshot line now and on every change, reconnecting as
// the hub comes and goes.
func (a *app) watch() error {
	enc := json.NewEncoder(a.out)
	// A UI reads this; when it goes away (this process is orphaned), stop
	// rather than linger until the next write fails.
	parent := os.Getppid()
	go func() {
		for range time.Tick(2 * time.Second) {
			if os.Getppid() != parent {
				os.Exit(0)
			}
		}
	}()
	last := ""
	emit := func(s protocol.Snapshot) {
		b, _ := json.Marshal(s)
		if string(b) == last {
			return
		}
		last = string(b)
		if a.json {
			enc.Encode(s)
		} else {
			fmt.Fprintf(a.out, "%s  %d sessions, %d of %d servers running\n", time.Now().Format("15:04:05"), s.Status.Sessions, s.Status.Up, s.Status.Servers)
		}
	}
	for {
		c, err := a.dial()
		if err != nil {
			emit(a.snapshot(nil))
			time.Sleep(2 * time.Second)
			continue
		}
		if err := c.Subscribe(); err != nil {
			c.Close()
			continue
		}
		emit(a.snapshot(c))
		tick := time.NewTicker(5 * time.Second) // memory and "last call" drift
	loop:
		for {
			select {
			case <-c.Events():
			case <-tick.C:
			case <-c.Done():
				break loop
			}
			emit(a.snapshot(c))
		}
		tick.Stop()
		c.Close()
	}
}

func mib(kib int64) string {
	if kib <= 0 {
		return "-"
	}
	if kib >= 1024*1024 {
		return fmt.Sprintf("%.1f GB", float64(kib)/(1024*1024))
	}
	return fmt.Sprintf("%d MB", (kib+1023)/1024)
}

func ago(t int64) string {
	if t == 0 {
		return "never"
	}
	d := time.Now().Unix() - t
	switch {
	case d < 60:
		return fmt.Sprintf("%ds ago", max(d, 0))
	case d < 3600:
		return fmt.Sprintf("%dm ago", d/60)
	case d < 86400:
		return fmt.Sprintf("%dh ago", d/3600)
	}
	return fmt.Sprintf("%dd ago", d/86400)
}

// MARK: servers

func (a *app) serversCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "servers",
		Short: "List and manage the MCP servers the hub runs",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return a.listServers() },
	}
	list := &cobra.Command{Use: "list", Short: "List servers: state, pid, memory, sessions, last call, tools", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return a.listServers() }}
	cmd.AddCommand(list, a.serverAddCmd(), a.serverSetCmd(), a.serverRemoveCmd(), a.serverMoveCmd(), a.serverLoginCmd(), a.serverLogoutCmd(), a.serverReloadCmd(), a.serverToolsCmd(), a.serverRefreshCmd(),
		a.serverEnableCmd(true), a.serverEnableCmd(false), a.serverRestartCmd(), a.serverShowCmd())
	return cmd
}

func (a *app) listServers() error {
	c, err := a.dial()
	if err == nil {
		defer c.Close()
	} else {
		c = nil
	}
	rep := a.snapshot(c).Servers
	return a.print(rep, func(w io.Writer) { renderServers(w, rep, a.command()) })
}

func renderServers(w io.Writer, rep protocol.ServersReport, command string) {
	if !rep.HubRunning {
		fmt.Fprintln(w, "hub: not running")
	}
	if len(rep.Servers) == 0 {
		fmt.Fprintf(w, "no servers configured (try `%s import --dry-run` or `%s servers add`)\n", command, command)
	} else {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATE\tPID\tMEMORY\tSESSIONS\tLAST CALL\tTOOLS")
		for _, s := range rep.Servers {
			state := s.State
			if s.State == "backoff" {
				state = fmt.Sprintf("backoff %.1fs", float64(s.BackoffMs)/1000)
			}
			pid, tools := "-", "?"
			if s.PID > 0 {
				pid = strconv.Itoa(s.PID)
			}
			if s.Tools != nil {
				tools = strconv.Itoa(*s.Tools)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", s.Name, state, pid, mib(s.MemoryKiB), s.Sessions, ago(s.LastCall), tools)
		}
		tw.Flush()
	}
	for _, s := range rep.Servers {
		if s.LastError != "" && s.State != "running" {
			fmt.Fprintf(w, "%s: last error: %s\n", s.Name, s.LastError)
		}
	}
	for _, s := range rep.Skipped {
		fmt.Fprintf(w, "%s: skipped: %s\n", s.Name, s.Reason)
	}
}

// envFlags parses KEY=VALUE pairs.
func envFlags(pairs []string) (map[string]string, error) {
	env := map[string]string{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--env takes KEY=VALUE, not %q", p)
		}
		env[k] = v
	}
	return env, nil
}

func commandWords(line string, args []string) ([]string, error) {
	if line != "" {
		if len(args) > 0 {
			return nil, errors.New("give the command after -- or with --command-line, not both")
		}
		return config.SplitCommand(line)
	}
	return args, nil
}

func (a *app) serverAddCmd() *cobra.Command {
	var env, headers []string
	var cwd, line, url, mode string
	var idle int
	var disabled bool
	cmd := &cobra.Command{
		Use:   "add NAME [--env K=V]... (-- COMMAND [ARGS...] | --url URL [--header K=V]...)",
		Short: "Add a local or remote server (it starts or connects the first time an agent needs it)",
		Example: "  mcp-hub servers add sentry --env SENTRY_ACCESS_TOKEN=... -- npx -y @sentry/mcp-server\n" +
			`  mcp-hub servers add blender --command-line "uv run --directory ~/blender-mcp blender-mcp"` + "\n" +
			"  mcp-hub servers add docs --url https://example.com/mcp --header 'Authorization=Bearer ...'",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := envFlags(env)
			if err != nil {
				return err
			}
			h, err := envFlags(headers)
			if err != nil {
				return err
			}
			if mode == "" {
				mode = config.ModeShared
			}
			if !slices.Contains(config.Modes, mode) {
				return fmt.Errorf("the mode is shared, per-session or per-project, not %q", mode)
			}
			s := protocol.ServerConfig{Name: args[0], Env: e, Args: []string{}, Cwd: cwd, Enabled: !disabled, Mode: mode, IdleTimeoutSecs: idle}
			if url != "" {
				if line != "" || len(args) > 1 {
					return errors.New("give a command or --url, not both")
				}
				s.URL, s.Headers = url, h
			} else {
				words, err := commandWords(line, args[1:])
				if err != nil {
					return err
				}
				if len(words) == 0 {
					return errors.New("give the command that starts the server after --, or --url for a remote one")
				}
				s.Command, s.Args = words[0], words[1:]
			}
			return a.edit(protocol.MethodServerAdd, map[string]any{"server": s}, func(path string) (string, error) { return config.AddServer(path, s) })
		},
	}
	cmd.Flags().StringArrayVar(&env, "env", nil, "an environment variable for a local server (KEY=VALUE, repeatable)")
	cmd.Flags().StringArrayVar(&headers, "header", nil, "an HTTP header for a remote server (KEY=VALUE, repeatable)")
	cmd.Flags().StringVar(&url, "url", "", "a remote (Streamable HTTP) server's URL")
	cmd.Flags().StringVar(&cwd, "cwd", "", "the folder a local server runs in (default: your home folder)")
	cmd.Flags().StringVar(&line, "command-line", "", "the command as one string, split like a shell would")
	cmd.Flags().IntVar(&idle, "idle-timeout", 0, "seconds idle before it's stopped (default 600)")
	cmd.Flags().StringVar(&mode, "mode", "", "shared (default: one process for every session), per-session or per-project (one per working folder)")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "add it turned off")
	return cmd
}

func (a *app) serverSetCmd() *cobra.Command {
	var env, unset, headers, unsetHeaders []string
	var cwd, line, url, mode string
	var idle int
	cmd := &cobra.Command{
		Use:   "set NAME [flags] [-- COMMAND [ARGS...]]",
		Short: "Change a server's command or URL, environment, headers, folder or idle timeout",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p protocol.ServerPatch
			words, err := commandWords(line, args[1:])
			if err != nil {
				return err
			}
			if len(words) > 0 {
				rest := words[1:]
				p.Command, p.Args = &words[0], &rest
			}
			if cmd.Flags().Changed("url") {
				p.URL = &url
			}
			if p.SetEnv, err = envFlags(env); err != nil {
				return err
			}
			if p.SetHeader, err = envFlags(headers); err != nil {
				return err
			}
			p.UnsetEnv, p.UnsetHeader = unset, unsetHeaders
			if cmd.Flags().Changed("cwd") {
				p.Cwd = &cwd
			}
			if cmd.Flags().Changed("idle-timeout") {
				p.IdleTimeoutSecs = &idle
			}
			if cmd.Flags().Changed("mode") {
				p.Mode = &mode
			}
			name := args[0]
			return a.edit(protocol.MethodServerUpdate, map[string]any{"name": name, "patch": p}, func(path string) (string, error) { return config.UpdateServer(path, name, p) })
		},
	}
	cmd.Flags().StringArrayVar(&env, "env", nil, "set an environment variable (KEY=VALUE, repeatable)")
	cmd.Flags().StringArrayVar(&unset, "unset-env", nil, "remove an environment variable (repeatable)")
	cmd.Flags().StringArrayVar(&headers, "header", nil, "set an HTTP header (KEY=VALUE, repeatable)")
	cmd.Flags().StringArrayVar(&unsetHeaders, "unset-header", nil, "remove an HTTP header (repeatable)")
	cmd.Flags().StringVar(&url, "url", "", "the remote server's URL")
	cmd.Flags().StringVar(&cwd, "cwd", "", "the folder it runs in (\"\" for your home folder)")
	cmd.Flags().StringVar(&line, "command-line", "", "the new command as one string")
	cmd.Flags().IntVar(&idle, "idle-timeout", 0, "seconds idle before it's stopped")
	cmd.Flags().StringVar(&mode, "mode", "", "shared, per-session or per-project")
	return cmd
}

func (a *app) serverRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use: "remove NAME", Aliases: []string{"rm"}, Short: "Remove a server", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			return a.edit(protocol.MethodServerRemove, map[string]any{"name": name}, func(path string) (string, error) { return config.RemoveServer(path, name) })
		},
	}
}

func (a *app) serverEnableCmd(on bool) *cobra.Command {
	use, short := "enable NAME", "Turn a server on"
	if !on {
		use, short = "disable NAME", "Turn a server off (its tools leave every session)"
	}
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			return a.edit(protocol.MethodServerEnable, map[string]any{"name": name, "enabled": on}, func(path string) (string, error) { return config.SetServerEnabled(path, name, on) })
		},
	}
}

func (a *app) serverRestartCmd() *cobra.Command {
	return &cobra.Command{
		Use: "restart NAME", Short: "Stop a running server; the next call starts it again", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.dial()
			if err != nil {
				return err
			}
			defer c.Close()
			msg, err := c.Edit(protocol.MethodServerRestart, map[string]any{"name": args[0]})
			if err != nil {
				return err
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}

func (a *app) serverShowCmd() *cobra.Command {
	return &cobra.Command{
		Use: "show NAME", Short: "Show a server's config entry", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(a.layout().ConfigFile)
			if err != nil {
				return err
			}
			s, ok := cfg.Server(args[0])
			if !ok {
				return fmt.Errorf("there's no server named %s", args[0])
			}
			return a.print(s, func(w io.Writer) {
				fmt.Fprintf(w, "name: %s\ncommand: %s\nenabled: %v\n", s.Name, config.CommandLine(s), s.Enabled)
				if s.Cwd != "" {
					fmt.Fprintf(w, "cwd: %s\n", s.Cwd)
				}
				fmt.Fprintf(w, "idle timeout: %d s\n", s.IdleTimeoutSecs)
				for _, k := range config.SortedKeys(s.Env) {
					fmt.Fprintf(w, "env %s=%s\n", k, mask(s.Env[k]))
				}
				for _, k := range config.SortedKeys(s.Headers) {
					fmt.Fprintf(w, "header %s: %s\n", k, mask(s.Headers[k]))
				}
			})
		},
	}
}

// mask hides most of a value that may be a secret.
func mask(v string) string {
	if len(v) <= 4 {
		return strings.Repeat("•", len(v))
	}
	return v[:2] + strings.Repeat("•", min(len(v)-4, 12)) + v[len(v)-2:]
}

// MARK: sessions

func (a *app) sessionsCmd() *cobra.Command {
	return &cobra.Command{
		Use: "sessions", Short: "List the connected agent sessions", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.dial()
			if err != nil {
				return err
			}
			defer c.Close()
			rep, err := c.Sessions()
			if err != nil {
				return err
			}
			return a.print(rep, func(w io.Writer) {
				if len(rep.Sessions) == 0 {
					fmt.Fprintln(w, "no sessions connected")
				}
				for _, s := range rep.Sessions {
					fmt.Fprintf(w, "#%d %s (pid %d, %s, since %s)\n", s.ID, config.Tilde(s.Cwd), s.PPID, s.Client, ago(s.ConnectedAt))
				}
			})
		},
	}
}

// MARK: skills

func (a *app) skillsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skills",
		Short: "Install Agent Skills and choose what the hub serves",
		Long: "Install, update and remove Agent Skills the way npx skills does (add, update,\n" +
			"remove), into MCP Hub's store linked from ~/.agents/skills and ~/.claude/skills, or\n" +
			"(`skills store npx`) into ~/.agents/skills itself, as npx skills keeps them.\n\n" +
			"The hub serves skills to every agent over MCP: the skills in its skill folders\n" +
			"(installed skills included) and the skills your servers offer, passed through under\n" +
			"skill://<server>.connector/. Turn any of them off by id: a folder skill's name, or\n" +
			"<server>/<name> for a server's.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return a.listSkills() },
	}
	list := &cobra.Command{Use: "list", Short: "List skill folders and every skill", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return a.listSkills() }}
	folders := &cobra.Command{Use: "folders", Short: "Add or remove folders of skills"}
	folders.AddCommand(
		&cobra.Command{Use: "add PATH", Short: "Serve the skills in a folder of skill folders", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				p := args[0]
				return a.edit(protocol.MethodSkillFolderAdd, map[string]any{"path": p}, func(path string) (string, error) { return config.AddSkillFolder(path, p) })
			}},
		&cobra.Command{Use: "remove PATH", Aliases: []string{"rm"}, Short: "Stop serving a folder's skills", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				p := args[0]
				return a.edit(protocol.MethodSkillFolderDel, map[string]any{"path": p}, func(path string) (string, error) { return config.RemoveSkillFolder(path, p) })
			}},
	)
	toggle := func(on bool) *cobra.Command {
		use, short := "enable ID", "Serve a skill again"
		if !on {
			use, short = "disable ID", "Stop serving a skill (a folder skill's name, or server/name)"
		}
		return &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				id := args[0]
				return a.edit(protocol.MethodSkillEnable, map[string]any{"skill": id, "enabled": on}, func(path string) (string, error) { return config.SetSkillEnabled(path, id, on) })
			}}
	}
	cmd.AddCommand(list, a.skillFindCmd(), a.skillAuditCmd(), a.skillAddCmd(), a.skillCheckCmd(), a.skillUpdateCmd(), a.skillManageCmd(), a.skillRemoveCmd(), a.skillSetCmd(), a.skillStoreCmd(), a.skillShowCmd(), a.skillExportCmd(), folders, toggle(true), toggle(false))
	return cmd
}

func (a *app) listSkills() error {
	c, err := a.dial()
	if err == nil {
		defer c.Close()
	} else {
		c = nil
	}
	rep := a.snapshot(c).Skills
	return a.print(rep, func(w io.Writer) {
		renderInstalled(w, rep.Installed, a.command())
		fmt.Fprintln(w)
		if c == nil {
			fmt.Fprintln(w, "hub: not running (servers' skills show when it runs)")
		}
		if len(rep.Folders) == 0 {
			fmt.Fprintf(w, "no skill folders (add one with `%s skills folders add PATH`)\n", a.command())
		}
		for _, f := range rep.Folders {
			note := fmt.Sprintf("%d skills", f.Skills)
			if !f.Exists {
				note = "missing"
			}
			fmt.Fprintf(w, "folder %s (%s)\n", f.Path, note)
		}
		if len(rep.Skills) > 0 {
			fmt.Fprintln(w, "\nServed by the hub:")
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tSOURCE\tSTATE\tDESCRIPTION")
			for _, s := range rep.Skills {
				src := s.Folder
				if s.Source == "server" {
					src = "server " + s.Server
				}
				state := "on"
				if !s.Enabled {
					state = "off"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.ID, src, state, oneLine(s.Description, 60))
			}
			tw.Flush()
		}
	})
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func (a *app) serverReloadCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reload",
		Short: "Read the config again (and the embedding app's built-in servers)",
		Long: "Read the config file again, and ask the embedding app for its built-in servers again:\n" +
			"servers added or removed start or stop, and sessions stay connected.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.dial()
			if err != nil {
				return errors.New("the hub isn't running; it reads the config when it starts")
			}
			defer c.Close()
			if err := c.Call(protocol.MethodReload, nil, nil); err != nil {
				return err
			}
			msg := "Reloaded"
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}

func (a *app) serverToolsCmd() *cobra.Command {
	refresh := false
	cmd := &cobra.Command{
		Use:   "tools NAME [--refresh]",
		Short: "List a server's tools as agents see them",
		Long: "List a server's tools, named as agents call them, from the tool cache. --refresh\n" +
			"starts (or connects to) the server and lists them again, updating the cache.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			var rep protocol.ServerTools
			if c, err := a.dial(); err == nil {
				defer c.Close()
				if err := c.Call(protocol.MethodServerTools, map[string]any{"name": name, "refresh": refresh}, &rep); err != nil {
					return err
				}
			} else if refresh {
				return errors.New("the hub isn't running; start it to refresh a server's tools")
			} else {
				cfg, err := config.Load(a.layout().ConfigFile)
				if err != nil {
					return err
				}
				if rep, err = daemon.OfflineTools(cfg, a.layout(), name); err != nil {
					return err
				}
			}
			return a.print(rep, func(w io.Writer) {
				if len(rep.Tools) == 0 {
					fmt.Fprintf(w, "%s has no tools\n", name)
				}
				tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
				for _, t := range rep.Tools {
					fmt.Fprintf(tw, "%s\t%s\n", t.Name, firstLine(t.Description))
				}
				tw.Flush()
			})
		},
	}
	cmd.Flags().BoolVar(&refresh, "refresh", false, "ask the server again (starting it if needed)")
	return cmd
}

func (a *app) serverRefreshCmd() *cobra.Command {
	all := false
	cmd := &cobra.Command{
		Use:   "refresh NAME... | --all",
		Short: "Ask servers for their tools again (starting them if needed)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !all && len(args) == 0 {
				return errors.New("name servers to refresh, or say --all")
			}
			c, err := a.dial()
			if err != nil {
				return errors.New("the hub isn't running; start it to refresh servers")
			}
			defer c.Close()
			var rep protocol.ServersRefreshed
			if err := c.Call(protocol.MethodServerRefresh, map[string]any{"names": args, "all": all}, &rep); err != nil {
				return err
			}
			human := func(w io.Writer) {
				for _, r := range rep.Results {
					if r.Status == "failed" {
						fmt.Fprintf(w, "✗ %s: %s\n", r.Name, r.Error)
					} else {
						fmt.Fprintf(w, "✓ %s: %d tools\n", r.Name, r.Tools)
					}
				}
			}
			var why []string
			for _, r := range rep.Results {
				if r.Status == "failed" {
					why = append(why, r.Name+": "+r.Error)
				}
			}
			if len(why) > 0 {
				return a.failWith(strings.Join(why, "; "), rep, human)
			}
			return a.print(rep, human)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every server that's turned on")
	return cmd
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 100 {
		s = s[:97] + "..."
	}
	return s
}
