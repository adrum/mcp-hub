package agents

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/adrum/mcp-hub/config"
)

// MARK: Grok Build (the terminal tool, `grok`)
//
// Its servers live in ~/.grok/config.toml ([mcp_servers.NAME]), which `grok
// mcp add|remove` write, so that's how they're changed (as with Codex); the
// file is only read here. It also loads Claude Code's and Cursor's servers
// itself (see InheritsFrom).

type grok struct{}

func (grok) ID() string   { return Grok }
func (grok) Name() string { return "Grok Build CLI" }
func (grok) CLI() string {
	return find("grok", filepath.Join(config.Home(), ".grok", "bin", "grok"))
}

// ConfigFile is the user config, in GROK_HOME when that's set.
func (grok) ConfigFile() string {
	dir := os.Getenv("GROK_HOME")
	if dir == "" {
		dir = filepath.Join(config.Home(), ".grok")
	}
	return filepath.Join(dir, "config.toml")
}

func (g grok) List() ([]Server, error) {
	text, err := os.ReadFile(g.ConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return []Server{}, nil
	}
	if err != nil {
		return nil, err
	}
	found, err := config.GrokServers(text)
	if err != nil {
		return nil, fmt.Errorf("%s isn't TOML: %v", config.Tilde(g.ConfigFile()), err)
	}
	out := []Server{}
	for name, v := range found {
		cfg, _ := v.(map[string]any)
		s := Server{Name: name, Enabled: cfg["enabled"] != false, Scope: "user"}
		s.Transport, _ = cfg["type"].(string)
		s.Command, _ = cfg["command"].(string)
		s.URL, _ = cfg["url"].(string)
		if args, ok := cfg["args"].([]any); ok {
			for _, a := range args {
				s.Args = append(s.Args, fmt.Sprint(a))
			}
		}
		s.Env = strMap(cfg["env"])
		s.Headers = strMap(cfg["headers"])
		out = append(out, s)
	}
	return sortServers(out), nil
}

func (g grok) Add(s Server) error {
	cli := g.CLI()
	if cli == "" {
		return errors.New("Grok Build isn't installed")
	}
	args := []string{"mcp", "add"}
	if s.Transport != "" && s.Transport != "stdio" {
		t := "http"
		if s.Transport == "sse" {
			t = "sse"
		}
		args = append(args, "--transport", t, s.Name, s.URL)
		for _, k := range config.SortedKeys(s.Headers) {
			args = append(args, "--header", k+": "+s.Headers[k])
		}
	} else {
		if s.Cwd != "" {
			return errors.New("Grok Build can't run a server in a folder of its own")
		}
		args = append(args, s.Name)
		for _, k := range config.SortedKeys(s.Env) {
			args = append(args, "-e", k+"="+s.Env[k])
		}
		args = append(args, "--", s.Command)
		args = append(args, s.Args...)
	}
	_, err := run(cli, args...)
	return err
}

func (g grok) Remove(name string) error {
	cli := g.CLI()
	if cli == "" {
		return errors.New("Grok Build isn't installed")
	}
	_, err := run(cli, "mcp", "remove", name, "--scope", "user")
	return err
}

// InheritsFrom are the agents whose servers Grok Build also loads, unless
// its config turns that off. A server it has there, such as the hub added
// to Claude Code, is already Grok's; one of the same name in its own config
// takes over from it rather than showing twice.
func (g grok) InheritsFrom() []string {
	claude, cursor := true, true
	if text, err := os.ReadFile(g.ConfigFile()); err == nil {
		if c, u, err := config.GrokCompat(text); err == nil {
			claude, cursor = c, u
		}
	}
	// Its environment can turn them off too.
	claude = claude && os.Getenv("GROK_CLAUDE_MCPS_ENABLED") != "false" && os.Getenv("GROK_CLAUDE_MCPS_ENABLED") != "0"
	cursor = cursor && os.Getenv("GROK_CURSOR_MCPS_ENABLED") != "false" && os.Getenv("GROK_CURSOR_MCPS_ENABLED") != "0"
	var out []string
	if claude {
		out = append(out, ClaudeCode)
	}
	if cursor {
		out = append(out, Cursor)
	}
	sort.Strings(out)
	return out
}

// Inheriting is an agent that loads other agents' servers as well as its
// own.
type Inheriting interface {
	InheritsFrom() []string
}
