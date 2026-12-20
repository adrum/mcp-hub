// Package cli is mcp-hub's command line, as a cobra command an app can
// mount in its own CLI (Butler does) or run on its own (cmd/mcp-hub).
//
// All of mcp-hub's behavior lives here and in the packages under it; UIs
// are thin wrappers that run these commands with --json (or use the client
// package directly).
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/agents"
	"github.com/adrum/mcp-hub/client"
	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/daemon"
	"github.com/adrum/mcp-hub/internal/proc"
	"github.com/adrum/mcp-hub/oauth"
	"github.com/adrum/mcp-hub/protocol"
	"github.com/adrum/mcp-hub/skills"
)

// Options configure the command for the app that mounts it.
type Options struct {
	// Use is the command's name ("mcp-hub", or "mcp-hub" under butler).
	Use string
	// Version is reported to agents, clients and --version.
	Version string
	// Layout says where things live (default config.DefaultLayout).
	Layout func() config.Layout
	// ShimCommand is how an agent starts the shim (default: this binary
	// with no arguments). It's what `claude mcp add` registers.
	ShimCommand []string
	// DaemonCommand starts a hub in the background (default: this binary
	// with "daemon"). Set it to nil when the app runs the hub itself (Butler
	// runs daemon.Run inside its own daemon) and set StartHub instead.
	DaemonCommand []string
	// StartHub, when set, replaces starting DaemonCommand.
	StartHub func() error
	// LaunchAgentLabel enables `install` and `uninstall` ("" hides them).
	LaunchAgentLabel string
	// ServerName is what agents call the hub ("mcp-hub").
	ServerName string
	// SkillsHome is where installed skills live (default: MCP Hub's store,
	// linked from ~/.agents/skills and ~/.claude/skills). The config's
	// skills.store "npx" keeps them in ~/.agents/skills instead.
	SkillsHome func() skills.Home
	// Tokens keeps remote servers' OAuth sign-ins (default: the Keychain on
	// macOS, else files under the layout's data folder).
	Tokens oauth.Store
	// OAuthClientURL is where MCP Hub's OAuth client ID metadata document
	// is served (see `config client-metadata`); MCP_HUB_OAUTH_CLIENT_URL
	// overrides it. Without one, MCP Hub registers itself with each
	// authorization server.
	OAuthClientURL string
	// OAuthRedirect, when set, gives the redirect `servers login` uses (an
	// app's own callback address); nil runs a loopback listener.
	OAuthRedirect func() oauth.Redirector
	// OAuthClient is how `servers login` presents itself to authorization
	// servers (oauth.DefaultClient, "MCP Hub", when its Name is empty).
	OAuthClient oauth.ClientInfo
	// AppName is the app's name in messages ("MCP Hub"); an embedding app
	// sets its own (Butler).
	AppName string
	// HTTPSocket is where the hub serves MCP over HTTP when enabled (see
	// daemon.Options).
	HTTPSocket string
	// HTTPAddr is a TCP address to serve MCP over HTTP on as well (see
	// daemon.Options).
	HTTPAddr string
	// BuiltinsFunc gives built-in servers that change while the hub runs
	// (see daemon.Options).
	BuiltinsFunc func() []config.Server
	// BuiltinSkillFolders are folders of skills the embedding app ships,
	// served over MCP unless turned off (see daemon.Options).
	BuiltinSkillFolders []string
}

func (o *Options) defaults() {
	if o.Use == "" {
		o.Use = "mcp-hub"
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	if o.Layout == nil {
		o.Layout = config.DefaultLayout
	}
	exe := executable()
	if o.ShimCommand == nil {
		o.ShimCommand = []string{exe}
	}
	if o.DaemonCommand == nil && o.StartHub == nil {
		o.DaemonCommand = []string{exe, "daemon"}
	}
	if o.ServerName == "" {
		o.ServerName = "mcp-hub"
	}
	if o.AppName == "" {
		o.AppName = protocol.DefaultAppName
	}
	agents.AppName, skills.AppName, config.AppName = o.AppName, o.AppName, o.AppName

	skills.UserAgent = "mcp-hub/" + o.Version
	oauth.UserAgent = "mcp-hub/" + o.Version
	oauth.ClientMetadataURL = o.OAuthClientURL
	if u := os.Getenv("MCP_HUB_OAUTH_CLIENT_URL"); u != "" {
		oauth.ClientMetadataURL = u
	}
}

func (a *app) skillsHome() skills.Home {
	h := a.baseSkillsHome()
	if cfg, err := config.Load(a.layout().ConfigFile); err == nil {
		h = h.WithStore(cfg.SkillsStore)
		cfg.BuiltinSkillFolders = a.BuiltinSkillFolders
		for _, d := range cfg.AllSkillFolders() {
			h.Folders = append(h.Folders, config.Expand(d, a.layout().BaseDir()))
		}
	}
	return h
}

// baseSkillsHome is the skills home before the config's store setting.
func (a *app) baseSkillsHome() skills.Home {
	if a.SkillsHome != nil {
		return a.SkillsHome()
	}
	return skills.HomeFor(a.layout())
}

func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return "mcp-hub"
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		return r
	}
	return exe
}

type app struct {
	Options
	json bool
	out  io.Writer
	root *cobra.Command
}

// command is how users run this command tree: "mcp-hub", or the
// embedding app's path to it ("butler ai").
func (a *app) command() string {
	if a.root != nil {
		return a.root.CommandPath()
	}
	return a.Use
}

// NewCommand is mcp-hub's command tree.
func NewCommand(o Options) *cobra.Command {
	o.defaults()
	a := &app{Options: o, out: os.Stdout}
	root := &cobra.Command{
		Use:   o.Use,
		Short: "One shared MCP server for every agent session",
		Long: "mcp-hub runs each of your MCP servers once and shares it with every agent session.\n\n" +
			"With no command it's the MCP server an agent runs (over stdio). It relays to the hub,\n" +
			"starting the hub when none is running.",
		Version:       o.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runShim()
		},
	}
	root.PersistentFlags().BoolVar(&a.json, "json", false, "print JSON (for scripts and UIs)")
	root.AddCommand(
		a.daemonCmd(), a.startCmd(), a.stopCmd(), a.statusCmd(), a.serversCmd(),
		a.sessionsCmd(), a.skillsCmd(), a.importCmd(), a.agentsCmd(), a.configCmd(), a.httpCmd(),
		a.historyCmd(),
	)
	root.AddCommand(a.launchCmds()...)
	if b := strings.TrimSuffix(filepath.Base(executable()), ".exe"); b == "mcp-hub" {
		// Only mcp-hub's own binary, not an app embedding the commands.
		root.AddCommand(a.linkCmd())
	}
	if o.LaunchAgentLabel != "" {
		root.AddCommand(a.installCmd(), a.uninstallCmd())
	}
	a.jsonErrors(root)
	a.root = root
	a.brandHelp(root)
	return root
}

// jsonErrors makes every command, under --json, print a failure as
// {"error": "..."} on stdout and return an error the caller needn't print
// again (see Shown), for apps that embed the command as well as Main.
func (a *app) jsonErrors(c *cobra.Command) {
	if run := c.RunE; run != nil {
		c.RunE = func(cmd *cobra.Command, args []string) error {
			err := run(cmd, args)
			if err == nil || !a.json || Shown(err) {
				return err
			}
			a.print(map[string]string{"error": err.Error()}, nil)
			return &shownError{err.Error()}
		}
	}
	if args := c.Args; args != nil {
		c.Args = func(cmd *cobra.Command, in []string) error {
			err := args(cmd, in)
			if err != nil && a.json {
				a.print(map[string]string{"error": err.Error()}, nil)
				return &shownError{err.Error()}
			}
			return err
		}
	}
	c.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if a.json {
			a.print(map[string]string{"error": err.Error()}, nil)
			return &shownError{err.Error()}
		}
		return err
	})
	for _, sub := range c.Commands() {
		a.jsonErrors(sub)
	}
}

// Shown reports whether a command's error has already been printed (as
// JSON under --json, or with its results), so an embedding app shouldn't
// print it again; it should still exit non-zero.
func Shown(err error) bool {
	var shown *shownError
	return errors.As(err, &shown)
}

// Main runs the command as a program and exits.
func Main(o Options) {
	cmd := NewCommand(o)
	if err := cmd.Execute(); err != nil {
		var shown *shownError
		if errors.As(err, &shown) {
			os.Exit(1)
		}
		jsonOut := false
		for _, arg := range os.Args[1:] {
			if arg == "--json" {
				jsonOut = true
			}
		}
		if jsonOut {
			json.NewEncoder(os.Stdout).Encode(map[string]string{"error": err.Error()})
		} else {
			fmt.Fprintf(os.Stderr, "%s: %v\n", cmd.Name(), err)
		}
		os.Exit(1)
	}
}

// shownError is an error the command already printed (with its results).
type shownError struct{ msg string }

func (e *shownError) Error() string { return e.msg }

// failWith prints a partial result with the error (one JSON object with
// --json) and returns an error Main won't print again.
func (a *app) failWith(msg string, result any, human func(w io.Writer)) error {
	if a.json {
		b, _ := json.Marshal(result)
		var m map[string]any
		json.Unmarshal(b, &m)
		if m == nil {
			m = map[string]any{}
		}
		m["error"] = msg
		a.print(m, nil)
	} else {
		human(a.out)
		fmt.Fprintf(os.Stderr, "%s: %s\n", a.Use, msg)
	}
	return &shownError{msg}
}

// print shows v as JSON with --json, else runs human.
func (a *app) print(v any, human func(w io.Writer)) error {
	if a.json {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	human(a.out)
	return nil
}

func (a *app) layout() config.Layout {
	l := a.Layout()
	if err := l.Migrate(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", a.Use, err)
	}
	return l
}

// dial connects to a running hub (ErrNotRunning when there's none).
func (a *app) dial() (*client.Client, error) {
	return client.Dial(a.layout().Socket)
}

// edit runs a config edit through the hub when it runs (so it applies at
// once), else straight on the file.
func (a *app) edit(method string, params any, offline func(path string) (string, error)) error {
	var msg string
	c, err := a.dial()
	if err == nil {
		defer c.Close()
		msg, err = c.Edit(method, params)
	} else {
		msg, err = offline(a.layout().ConfigFile)
	}
	if err != nil {
		return err
	}
	return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
}

// MARK: shim and daemon

func (a *app) runShim() error {
	l := a.layout()
	return a.shim(l)
}

func (a *app) daemonCmd() *cobra.Command {
	idle := -1
	takeOver := false
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the hub in the foreground (what the LaunchAgent and the shim start)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			exit := time.Duration(0)
			if idle < 0 {
				if s, err := strconv.Atoi(os.Getenv("MCP_HUB_IDLE_EXIT")); err == nil && s > 0 {
					exit = time.Duration(s) * time.Second
				}
			} else {
				exit = time.Duration(idle) * time.Second
			}
			prime := time.Duration(0)
			if s, err := strconv.Atoi(os.Getenv("MCP_HUB_PRIME_WAIT_SECS")); err == nil && s >= 0 {
				prime = time.Duration(s) * time.Second
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			o := a.daemonOptions(exit, prime)
			o.TakeOver = takeOver
			return daemon.Run(ctx, o)
		},
	}
	cmd.Flags().IntVar(&idle, "idle-exit", -1, "exit after this many seconds with no sessions (0: never)")
	cmd.Flags().BoolVar(&takeOver, "take-over", false, "replace a hub already running on the socket (what the LaunchAgent runs)")
	return cmd
}

func (a *app) daemonOptions(idle, prime time.Duration) daemon.Options {
	o := daemon.Options{
		Layout: a.layout(), Version: a.Version, IdleExit: idle, PrimeWait: prime,
		HubNames: []string{a.ServerName, filepath.Base(a.ShimCommand[0])}, AddCommand: a.ShimCommand, ServerName: a.ServerName,
	}
	home := a.baseSkillsHome()
	o.SkillsHome = &home
	o.Tokens = a.Tokens
	o.BuiltinSkillFolders = a.BuiltinSkillFolders
	o.BuiltinsFunc = a.BuiltinsFunc
	o.HTTPSocket, o.HTTPAddr = a.HTTPSocket, a.HTTPAddr
	o.AppName, o.Command = a.AppName, a.command()
	if a.LaunchAgentLabel != "" {
		o.LaunchAgent = a.launchAgentState
	}
	return o
}

// startBackground starts a hub that keeps running after this process (and
// exits after idle when idle > 0).
func (a *app) startBackground(idle int) error {
	if a.StartHub != nil {
		return a.StartHub()
	}
	l := a.layout()
	if config.IsDefault() && a.LaunchAgentLabel != "" && a.launchAgentInstalled() {
		target := fmt.Sprintf("gui/%d/%s", os.Getuid(), a.LaunchAgentLabel)
		if exec.Command("/bin/launchctl", "kickstart", target).Run() == nil {
			return nil
		}
		if exec.Command("/bin/launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), a.plistPath()).Run() == nil {
			return nil
		}
	}
	if len(a.DaemonCommand) == 0 {
		return errors.New("no way to start the hub")
	}
	if err := daemon.PrepareDir(filepath.Dir(l.Socket)); err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(l.LogFile), 0o700)
	log, err := os.OpenFile(l.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(a.DaemonCommand[0], a.DaemonCommand[1:]...)
	cmd.Dir = "/"
	cmd.Stderr = log
	cmd.Env = append(os.Environ(), fmt.Sprintf("MCP_HUB_IDLE_EXIT=%d", idle))
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("can't start the hub: %w", err)
	}
	go cmd.Wait()
	return nil
}

// waitForHub waits until a hub answers.
func (a *app) waitForHub(d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		c, err := a.dial()
		if err == nil {
			c.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (a *app) startCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the hub in the background (it keeps running until stopped)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			msg := "The hub is already running"
			if c, err := a.dial(); err == nil {
				c.Close()
			} else {
				if err := a.startBackground(0); err != nil {
					return err
				}
				if err := a.waitForHub(10 * time.Second); err != nil {
					return fmt.Errorf("the hub didn't start; see %s", config.Tilde(a.layout().LogFile))
				}
				msg = "Started the hub"
			}
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}

func (a *app) stopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the hub and its servers (agents start it again when they need it)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.dial()
			if err != nil {
				return a.print(protocol.Edited{Message: "The hub isn't running"}, func(w io.Writer) { fmt.Fprintln(w, "The hub isn't running") })
			}
			st, err := c.Status()
			c.Close()
			if err != nil {
				return err
			}
			if a.LaunchAgentLabel != "" && a.launchAgentInstalled() && config.IsDefault() {
				return fmt.Errorf("the LaunchAgent keeps the hub running; run `%s uninstall` to stop it for good", a.Use)
			}
			if err := proc.Signal(st.PID, syscall.SIGTERM); err != nil {
				return fmt.Errorf("can't stop pid %d: %w", st.PID, err)
			}
			msg := "Stopped the hub"
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}
