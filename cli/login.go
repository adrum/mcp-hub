package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/oauth"
	"github.com/adrum/mcp-hub/protocol"
)

// tokens is where remote servers' sign-ins are kept.
func (a *app) tokens() oauth.Store {
	if a.Tokens != nil {
		return a.Tokens
	}
	return oauth.DefaultStore(filepath.Join(filepath.Dir(a.layout().CacheDir), "oauth"))
}

// remoteServer is a configured remote server, by name.
func (a *app) remoteServer(name string) (config.Server, error) {
	cfg, err := config.Load(a.layout().ConfigFile)
	if err != nil {
		return config.Server{}, err
	}
	s, ok := cfg.Server(name)
	if !ok {
		return config.Server{}, fmt.Errorf("the hub has no server named %s", name)
	}
	if s.URL == "" {
		return config.Server{}, fmt.Errorf("%s runs a command; only remote servers sign in", name)
	}
	return s, nil
}

// restartIfRunning restarts a server in a running hub, so it picks up a
// new sign-in.
func (a *app) restartIfRunning(name string) {
	if c, err := a.dial(); err == nil {
		c.Edit(protocol.MethodServerRestart, map[string]any{"name": name})
		c.Close()
	}
}

// opener shows the sign-in page: MCP_HUB_OPEN names a command to run with
// the URL instead of the browser (for tests and headless use).
func opener(w io.Writer) func(string) error {
	if cmd := strings.Fields(os.Getenv("MCP_HUB_OPEN")); len(cmd) > 0 {
		return func(u string) error { return exec.Command(cmd[0], append(cmd[1:], u)...).Run() }
	}
	return func(u string) error {
		fmt.Fprintf(w, "Opening your browser to sign in. If it doesn't open, go to:\n%s\n", u)
		return oauth.OpenBrowser(u)
	}
}

func (a *app) serverLoginCmd() *cobra.Command {
	var clientID, clientSecret string
	cmd := &cobra.Command{
		Use:   "login NAME",
		Short: "Sign the hub in to a remote server that needs OAuth",
		Long: "Open the server's sign-in page in the browser and keep the tokens in the Keychain.\n" +
			"Every agent then uses the server through the hub with that sign-in, renewed as needed.\n" +
			"For a server that doesn't let MCP Hub register itself, create an OAuth app there and\n" +
			"give its --client-id (and --client-secret).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			s, err := a.remoteServer(name)
			if err != nil {
				return err
			}
			store := a.tokens()
			prev, _ := store.Get(s.URL)
			o := oauth.LoginOptions{
				Headers: s.Headers, ClientID: clientID, ClientSecret: clientSecret, Previous: prev, Open: opener(os.Stderr),
			}
			if a.OAuthRedirect != nil {
				o.Redirect = a.OAuthRedirect()
			}
			o.Client = a.OAuthClient
			t, err := oauth.Login(context.Background(), s.URL, o)
			if errors.Is(err, oauth.ErrNotNeeded) {
				msg := name + " doesn't ask for a sign-in"
				return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
			}
			if err != nil {
				return err
			}
			if err := store.Put(s.URL, t); err != nil {
				return err
			}
			a.restartIfRunning(name)
			msg := "Signed in to " + name
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
	cmd.Flags().StringVar(&clientID, "client-id", "", "an OAuth client id, when the server doesn't allow registration")
	cmd.Flags().StringVar(&clientSecret, "client-secret", "", "that client's secret, if it has one")
	return cmd
}

func (a *app) serverLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout NAME",
		Short: "Forget the hub's sign-in to a remote server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			s, err := a.remoteServer(name)
			if err != nil {
				return err
			}
			if err := a.tokens().Delete(s.URL); err != nil {
				return err
			}
			a.restartIfRunning(name)
			msg := "Signed out of " + name
			return a.print(protocol.Edited{Message: msg}, func(w io.Writer) { fmt.Fprintln(w, msg) })
		},
	}
}
