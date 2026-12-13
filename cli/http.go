package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// httpReport is what `http` commands print.
type httpReport struct {
	Enabled bool     `json:"enabled"`
	Serving bool     `json:"serving"`
	Socket  string   `json:"socket,omitempty"`
	Addr    string   `json:"addr,omitempty"`
	Public  bool     `json:"public,omitempty"`
	Tokens  []string `json:"tokens"`
	// Token is set when a command made or showed one.
	Token    string `json:"token,omitempty"`
	Sessions int    `json:"sessions"`
	Message  string `json:"message,omitempty"`
}

func (a *app) httpSocket() string {
	if a.HTTPSocket != "" {
		return a.HTTPSocket
	}
	return filepath.Join(filepath.Dir(a.layout().Socket), "http.sock")
}

func (a *app) tokensFile() string { return config.TokensFile(a.layout().ConfigFile) }

func (a *app) httpReport() (httpReport, error) {
	cfg, err := config.Load(a.layout().ConfigFile)
	if err != nil {
		return httpReport{}, err
	}
	tok, err := config.LoadTokens(a.tokensFile())
	if err != nil {
		return httpReport{}, err
	}
	rep := httpReport{Enabled: cfg.HTTP.Enabled, Addr: cfg.HTTP.Addr, Public: cfg.HTTP.Public, Tokens: tok.Names()}
	if !cfg.HTTP.NoSocket {
		rep.Socket = a.httpSocket()
	}
	if rep.Addr == "" {
		rep.Addr = a.HTTPAddr
	}
	if c, err := a.dial(); err == nil {
		if st, err := c.Status(); err == nil && st.HTTP != nil {
			rep.Serving, rep.Sessions = st.HTTP.Serving, st.HTTP.Sessions
		}
		c.Close()
	}
	return rep, nil
}

func (a *app) printHTTP(rep httpReport) error {
	return a.print(rep, func(w io.Writer) {
		if rep.Message != "" {
			fmt.Fprintln(w, rep.Message)
		}
		state := "off"
		if rep.Enabled {
			state = "on"
			if rep.Serving {
				state = fmt.Sprintf("serving, %d sessions", rep.Sessions)
			}
		}
		fmt.Fprintf(w, "MCP over HTTP: %s\n", state)
		if rep.Socket != "" {
			fmt.Fprintf(w, "socket: %s\n", rep.Socket)
		}
		if rep.Addr != "" {
			fmt.Fprintf(w, "address: %s\n", rep.Addr)
		}
		fmt.Fprintf(w, "tokens: %v\n", rep.Tokens)
		if rep.Token != "" {
			fmt.Fprintf(w, "token: %s\n", rep.Token)
		}
	})
}

// ensureToken makes the named token if it's missing; it returns it.
func (a *app) ensureToken(name string, rotate bool) (string, bool, error) {
	tok, err := config.LoadTokens(a.tokensFile())
	if err != nil {
		return "", false, err
	}
	if t, ok := tok[name]; ok && !rotate {
		return t, false, nil
	}
	tok[name] = config.NewToken()
	return tok[name], true, config.SaveTokens(a.tokensFile(), tok)
}

func (a *app) reloadHub() {
	if c, err := a.dial(); err == nil {
		c.Call(protocol.MethodReload, nil, nil)
		c.Close()
	}
}

func (a *app) httpCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "http",
		Short: "Serve the hub over MCP Streamable HTTP too (off unless enabled)",
		Long: "Serve the hub to MCP clients over Streamable HTTP, on a unix socket and optionally a\n" +
			"TCP address (loopback only unless --public). Each request needs a bearer token; each\n" +
			"HTTP session is a hub session, with its project folder from the Mcp-Project-Dir header\n" +
			"or ?cwd=. Anyone with a token can use every tool the hub serves.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rep, err := a.httpReport()
			if err != nil {
				return err
			}
			return a.printHTTP(rep)
		},
	}
	status := &cobra.Command{Use: "status", Short: "Show whether it's on, where, and the token names", Args: cobra.NoArgs, RunE: cmd.RunE}
	var addr string
	public, socket := false, true
	port := 0
	enable := &cobra.Command{
		Use:   "enable [--port N | --addr HOST:PORT] [--socket=false] [--public]",
		Short: "Serve MCP over HTTP (making the default token if there's none)",
		Long: "Serve MCP over HTTP on the unix socket, a TCP port, or both: --port N listens on\n" +
			"127.0.0.1:N (--addr for another address, loopback unless --public), and\n" +
			"--socket=false leaves the socket out.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("port") && cmd.Flags().Changed("addr") {
				return errors.New("give --port or --addr, not both")
			}
			if cmd.Flags().Changed("port") && (port < 0 || port > 65535) {
				return fmt.Errorf("%d isn't a port", port)
			}
			if err := config.SetHTTP(a.layout().ConfigFile, func(h *config.HTTPConfig) {
				h.Enabled = true
				if cmd.Flags().Changed("addr") {
					h.Addr = addr
				}
				if cmd.Flags().Changed("port") {
					h.Addr = ""
					if port > 0 {
						h.Addr = fmt.Sprintf("127.0.0.1:%d", port)
					}
				}
				if cmd.Flags().Changed("public") {
					h.Public = public
				}
				if cmd.Flags().Changed("socket") {
					h.NoSocket = !socket
				}
			}); err != nil {
				return err
			}
			tok, _, err := a.ensureToken("default", false)
			if err != nil {
				return err
			}
			a.reloadHub()
			rep, err := a.httpReport()
			if err != nil {
				return err
			}
			rep.Token, rep.Message = tok, "Serving MCP over HTTP"
			return a.printHTTP(rep)
		},
	}
	enable.Flags().IntVar(&port, "port", 0, "listen on this TCP port on 127.0.0.1 (0 for none)")
	enable.Flags().StringVar(&addr, "addr", "", "listen on this TCP address (\"\" for none)")
	enable.Flags().BoolVar(&public, "public", false, "allow an address that isn't loopback")
	enable.Flags().BoolVar(&socket, "socket", true, "listen on the unix socket (--socket=false for TCP only)")
	disable := &cobra.Command{
		Use: "disable", Short: "Stop serving MCP over HTTP (tokens are kept)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := config.SetHTTP(a.layout().ConfigFile, func(h *config.HTTPConfig) { h.Enabled = false }); err != nil {
				return err
			}
			a.reloadHub()
			rep, err := a.httpReport()
			if err != nil {
				return err
			}
			rep.Message = "Stopped serving MCP over HTTP"
			return a.printHTTP(rep)
		},
	}
	rotate := false
	token := &cobra.Command{
		Use:   "token [NAME] [--rotate]",
		Short: "Print a token (default: default), or replace it with --rotate",
		Long: "Print the named token (\"default\" unless named), making it if it's missing. --rotate\n" +
			"replaces it, so whoever had the old one is shut out. `token add NAME` and `token remove\n" +
			"NAME` give and take a separate token (one per machine or VM, say).",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := "default"
			if len(args) == 1 {
				name = args[0]
			}
			if !config.ValidTokenName(name) {
				return fmt.Errorf("a token name is letters, digits, - and _, not %q", name)
			}
			tok, _, err := a.ensureToken(name, rotate)
			if err != nil {
				return err
			}
			rep, err := a.httpReport()
			if err != nil {
				return err
			}
			rep.Token = tok
			if rotate {
				rep.Message = "Replaced the " + name + " token"
			}
			return a.printHTTP(rep)
		},
	}
	token.Flags().BoolVar(&rotate, "rotate", false, "replace it with a new one")
	token.AddCommand(&cobra.Command{
		Use: "add NAME", Short: "Make a new named token", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !config.ValidTokenName(name) {
				return fmt.Errorf("a token name is letters, digits, - and _, not %q", name)
			}
			tok, made, err := a.ensureToken(name, false)
			if err != nil {
				return err
			}
			if !made {
				return fmt.Errorf("there's already a token named %s (rotate it with `token %s --rotate`)", name, name)
			}
			rep, err := a.httpReport()
			if err != nil {
				return err
			}
			rep.Token, rep.Message = tok, "Made the "+name+" token"
			return a.printHTTP(rep)
		},
	}, &cobra.Command{
		Use: "remove NAME", Short: "Remove a token (its sessions can't send more)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tok, err := config.LoadTokens(a.tokensFile())
			if err != nil {
				return err
			}
			if _, ok := tok[args[0]]; !ok {
				return errors.New("there's no token named " + args[0])
			}
			delete(tok, args[0])
			if err := config.SaveTokens(a.tokensFile(), tok); err != nil {
				return err
			}
			rep, err := a.httpReport()
			if err != nil {
				return err
			}
			rep.Message = "Removed the " + args[0] + " token"
			return a.printHTTP(rep)
		},
	})
	cmd.AddCommand(status, enable, disable, token)
	return cmd
}
