// Package agents reads and changes the MCP servers agents are configured
// with. Claude Code and Codex are changed through their own CLIs (`claude
// mcp`, `codex mcp`), so their config files are only ever written by them;
// Claude Desktop, Grok Build (the app), VS Code and OpenCode have no such CLI, so their JSON files
// are edited (see files.go); Grok Build's terminal tool is changed through `grok mcp`. A copy of the config is kept before each
// change.
package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// IDs of the agents MCP Hub manages.
const (
	ClaudeCode    = "claude-code"
	Codex         = "codex"
	ClaudeDesktop = "claude-desktop"
	Cursor        = "cursor"
	VSCode        = "vscode"
	OpenCode      = "opencode"
	Grok          = "grok"
)

// AppName names the app in messages ("MCP Hub"; an embedding app sets its
// own through cli.Options.AppName).
var AppName = protocol.DefaultAppName

// IDs lists the agent ids, for help text.
const IDs = "claude-code|codex|claude-desktop|cursor|vscode|opencode|grok"

// Server is one MCP server in an agent's config.
type Server = protocol.AgentServer

// Agent is an agent whose MCP servers MCP Hub can manage.
type Agent interface {
	ID() string
	Name() string
	// CLI is the agent's command-line tool (or, for an agent configured by
	// file, its app), or "" when it isn't installed.
	CLI() string
	// ConfigFile is the config the agent's CLI writes (backed up first).
	ConfigFile() string
	List() ([]Server, error)
	Add(Server) error
	Remove(name string) error
}

// Get is the agent with this id.
func Get(id string) (Agent, error) {
	switch id {
	case ClaudeCode, "claude":
		return claudeCode{}, nil
	case Codex:
		return codex{}, nil
	case ClaudeDesktop:
		return claudeDesktop, nil
	case Cursor, "grok-app":
		return cursor, nil
	case VSCode, "code":
		return vscode, nil
	case OpenCode:
		return openCode, nil
	case Grok, "grok-build":
		return grok{}, nil
	}
	return nil, fmt.Errorf("unknown agent %q (%s)", id, strings.ReplaceAll(IDs, "|", ", "))
}

// All agents MCP Hub knows.
func All() []Agent {
	return []Agent{claudeCode{}, codex{}, claudeDesktop, cursor, vscode, openCode, grok{}}
}

func find(name string, candidates ...string) string {
	home := config.Home()
	paths := append([]string{}, candidates...)
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		paths = append(paths, filepath.Join(d, name))
	}
	paths = append(paths, filepath.Join(home, ".local/bin", name), "/opt/homebrew/bin/"+name, "/usr/local/bin/"+name)
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func run(cli string, args ...string) (string, error) {
	cmd := exec.Command(cli, args...)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			text = err.Error()
		}
		return text, fmt.Errorf("%s %s failed: %s", filepath.Base(cli), strings.Join(args[:min(2, len(args))], " "), text)
	}
	return text, nil
}

// Backup copies an agent's config into dir (timestamped) before a change.
func Backup(a Agent, dir string) (string, error) {
	src := a.ConfigFile()
	b, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Never overwrite an earlier copy: two changes in the same instant each
	// keep the config as it was before them.
	stamp := time.Now().Format("20060102-150405.000")
	for n := 0; ; n++ {
		name := fmt.Sprintf("%s-%s%s", a.ID(), stamp, filepath.Ext(src))
		if n > 0 {
			name = fmt.Sprintf("%s-%s-%d%s", a.ID(), stamp, n, filepath.Ext(src))
		}
		dest := filepath.Join(dir, name)
		f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, werr := f.Write(b)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return dest, werr
	}
}

// Replace swaps a server's definition, putting the old one back if the new
// one is refused.
func Replace(a Agent, old, s Server) error {
	if err := a.Remove(old.Name); err != nil {
		return err
	}
	if err := a.Add(s); err != nil {
		if rerr := a.Add(old); rerr != nil {
			return fmt.Errorf("%v (and putting %s back failed: %v)", err, old.Name, rerr)
		}
		return err
	}
	return nil
}

func sortServers(list []Server) []Server {
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list
}

// MARK: Claude Code

type claudeCode struct{}

func (claudeCode) ID() string   { return ClaudeCode }
func (claudeCode) Name() string { return "Claude Code" }
func (claudeCode) CLI() string {
	home := config.Home()
	return find("claude", filepath.Join(home, ".local/bin/claude"), filepath.Join(home, ".claude/local/claude"))
}
func (claudeCode) ConfigFile() string { return filepath.Join(config.Home(), ".claude.json") }

// List reads the user-scope servers from ~/.claude.json (fast: `claude mcp
// list` health-checks every server).
func (c claudeCode) List() ([]Server, error) {
	b, err := os.ReadFile(c.ConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return []Server{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s isn't JSON: %v", config.Tilde(c.ConfigFile()), err)
	}
	out := []Server{}
	for name, cfg := range doc.MCPServers {
		s := Server{Name: name, Enabled: true, Scope: "user"}
		s.Transport, _ = cfg["type"].(string)
		if s.Transport == "" {
			if _, ok := cfg["url"]; ok {
				s.Transport = "http"
			} else {
				s.Transport = "stdio"
			}
		}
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

func strMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, x := range m {
		out[k] = fmt.Sprint(x)
	}
	return out
}

func (c claudeCode) Add(s Server) error {
	cli := c.CLI()
	if cli == "" {
		return errors.New("Claude Code isn't installed")
	}
	def := map[string]any{"type": s.Transport}
	switch s.Transport {
	case "", "stdio":
		def["type"] = "stdio"
		def["command"] = s.Command
		def["args"] = append([]string{}, s.Args...)
		if len(s.Env) > 0 {
			def["env"] = s.Env
		}
	default:
		def["url"] = s.URL
		if len(s.Headers) > 0 {
			def["headers"] = s.Headers
		}
	}
	b, _ := json.Marshal(def)
	_, err := run(cli, "mcp", "add-json", "--scope", "user", s.Name, string(b))
	return err
}

func (c claudeCode) Remove(name string) error {
	cli := c.CLI()
	if cli == "" {
		return errors.New("Claude Code isn't installed")
	}
	_, err := run(cli, "mcp", "remove", "--scope", "user", name)
	return err
}

// MARK: Codex

type codex struct{}

func (codex) ID() string         { return Codex }
func (codex) Name() string       { return "Codex" }
func (codex) CLI() string        { return find("codex") }
func (codex) ConfigFile() string { return filepath.Join(config.Home(), ".codex", "config.toml") }

func (c codex) List() ([]Server, error) {
	cli := c.CLI()
	if cli == "" {
		return []Server{}, nil
	}
	out, err := exec.Command(cli, "mcp", "list", "--json").Output()
	if err != nil {
		return nil, fmt.Errorf("codex mcp list failed: %v", err)
	}
	var list []struct {
		Name      string `json:"name"`
		Enabled   bool   `json:"enabled"`
		Transport struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			URL     string            `json:"url"`
			Cwd     string            `json:"cwd"`
		} `json:"transport"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("codex mcp list sent something unexpected: %v", err)
	}
	servers := []Server{}
	for _, x := range list {
		t := x.Transport.Type
		if t == "streamable_http" {
			t = "http"
		}
		servers = append(servers, Server{
			Name: x.Name, Enabled: x.Enabled, Transport: t, Command: x.Transport.Command,
			Args: x.Transport.Args, Env: x.Transport.Env, URL: x.Transport.URL, Cwd: x.Transport.Cwd, Scope: "user",
		})
	}
	return sortServers(servers), nil
}

func (c codex) Add(s Server) error {
	cli := c.CLI()
	if cli == "" {
		return errors.New("Codex isn't installed")
	}
	args := []string{"mcp", "add", s.Name}
	if s.Transport == "http" || s.Transport == "sse" {
		args = append(args, "--url", s.URL)
	} else {
		for _, k := range config.SortedKeys(s.Env) {
			args = append(args, "--env", k+"="+s.Env[k])
		}
		args = append(args, "--", s.Command)
		args = append(args, s.Args...)
	}
	_, err := run(cli, args...)
	return err
}

func (c codex) Remove(name string) error {
	cli := c.CLI()
	if cli == "" {
		return errors.New("Codex isn't installed")
	}
	_, err := run(cli, "mcp", "remove", name)
	return err
}
