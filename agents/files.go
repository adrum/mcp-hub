package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/adrum/mcp-hub/config"
)

// Agents with no CLI for their MCP servers (Claude Desktop, Cursor, VS
// Code) keep them in a JSON file. MCP Hub changes only the servers object
// in it, keeping the other settings and the order of what's there; the
// caller backs the file up first. A file with comments (VS Code allows
// them) is read but not written, since rewriting it would drop them.

// fileFormat says how one agent's file holds its servers.
type fileFormat struct {
	id, name string
	// apps are where the agent is installed; the first one found counts.
	apps []string
	file func() string
	// key holds the servers: "mcpServers" or "servers".
	key string
	// typed: entries carry "type" (stdio, http), as VS Code's do.
	typed bool
	// remote: the file can hold remote (url) servers.
	remote bool
	// remoteHint says where the agent adds remote servers instead.
	remoteHint string
	// opencode: entries are OpenCode's ({"type": "local", "command":
	// [cmd, args...], "environment": {}} or {"type": "remote", "url"}).
	opencode bool
}

type fileAgent struct{ f fileFormat }

func (a fileAgent) ID() string         { return a.f.id }
func (a fileAgent) Name() string       { return a.f.name }
func (a fileAgent) ConfigFile() string { return a.f.file() }

// CLI is where the app is installed (these agents have no CLI for this).
func (a fileAgent) CLI() string {
	for _, p := range a.f.apps {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func (a fileAgent) List() ([]Server, error) {
	doc, err := readDoc(a.f.file())
	if err != nil {
		return nil, err
	}
	out := []Server{}
	servers, ok := doc.get(a.f.key)
	if !ok || string(bytes.TrimSpace(servers)) == "null" {
		return out, nil
	}
	obj, err := parseObject(servers)
	if err != nil {
		return nil, fmt.Errorf("%s: %s isn't an object", config.Tilde(a.f.file()), a.f.key)
	}
	for _, name := range obj.keys {
		var cfg map[string]any
		if json.Unmarshal(obj.values[name], &cfg) != nil {
			continue
		}
		s := Server{Name: name, Enabled: true, Scope: "user"}
		if a.f.opencode {
			out = append(out, openCodeServer(s, cfg))
			continue
		}
		s.Transport, _ = cfg["type"].(string)
		s.Command, _ = cfg["command"].(string)
		s.URL, _ = cfg["url"].(string)
		s.Cwd, _ = cfg["cwd"].(string)
		if s.Transport == "" {
			s.Transport = "stdio"
			if s.URL != "" {
				s.Transport = "http"
			}
		}
		if s.Transport == "streamable_http" || s.Transport == "streamableHttp" {
			s.Transport = "http"
		}
		if args, ok := cfg["args"].([]any); ok {
			for _, x := range args {
				s.Args = append(s.Args, fmt.Sprint(x))
			}
		}
		s.Env = strMap(cfg["env"])
		s.Headers = strMap(cfg["headers"])
		if d, ok := cfg["disabled"].(bool); ok && d {
			s.Enabled = false
		}
		out = append(out, s)
	}
	return sortServers(out), nil
}

func (a fileAgent) Add(s Server) error {
	def := map[string]any{}
	remote := s.Transport != "" && s.Transport != "stdio"
	switch {
	case remote && !a.f.remote:
		return fmt.Errorf("%s keeps only local servers in its config file; %s", a.f.name, a.f.remoteHint)
	case remote:
		if a.f.typed {
			def["type"] = s.Transport
		}
		def["url"] = s.URL
		if len(s.Headers) > 0 {
			def["headers"] = s.Headers
		}
	default:
		if a.f.typed {
			def["type"] = "stdio"
		}
		def["command"] = s.Command
		def["args"] = append([]string{}, s.Args...)
		if len(s.Env) > 0 {
			def["env"] = s.Env
		}
		if s.Cwd != "" {
			def["cwd"] = s.Cwd
		}
	}
	if a.f.opencode {
		def = openCodeEntry(s)
	}
	b, err := json.Marshal(def)
	if err != nil {
		return err
	}
	return a.edit(func(obj *object) error {
		if _, ok := obj.values[s.Name]; ok {
			return fmt.Errorf("%s already has a server named %s", a.f.name, s.Name)
		}
		obj.set(s.Name, b)
		return nil
	})
}

func (a fileAgent) Remove(name string) error {
	return a.edit(func(obj *object) error {
		if _, ok := obj.values[name]; !ok {
			return fmt.Errorf("%s has no server named %s", a.f.name, name)
		}
		obj.remove(name)
		return nil
	})
}

func (a fileAgent) edit(change func(*object) error) error {
	path := a.f.file()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(raw)) == 0) {
		raw = []byte("{}")
	} else if err != nil {
		return err
	}
	if hasComments(raw) {
		return fmt.Errorf("%s has comments, which %s would lose by rewriting it; make this change in %s", config.Tilde(path), AppName, a.f.name)
	}
	doc, err := parseObject(raw)
	if err != nil {
		return fmt.Errorf("%s isn't a JSON object: %v", config.Tilde(path), err)
	}
	servers, ok := doc.get(a.f.key)
	if !ok {
		servers = []byte("{}")
	}
	obj, err := parseObject(servers)
	if err != nil {
		return fmt.Errorf("%s: %s isn't an object", config.Tilde(path), a.f.key)
	}
	if err := change(obj); err != nil {
		return err
	}
	doc.set(a.f.key, obj.encode())
	var out bytes.Buffer
	if err := json.Indent(&out, doc.encode(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	return writeFile(path, out.Bytes())
}

// openCodeServer reads one of OpenCode's entries.
func openCodeServer(s Server, cfg map[string]any) Server {
	s.Transport = "stdio"
	if t, _ := cfg["type"].(string); t == "remote" {
		s.Transport = "http"
	}
	s.URL, _ = cfg["url"].(string)
	if cmd, ok := cfg["command"].([]any); ok && len(cmd) > 0 {
		s.Command = fmt.Sprint(cmd[0])
		for _, x := range cmd[1:] {
			s.Args = append(s.Args, fmt.Sprint(x))
		}
	}
	s.Env = strMap(cfg["environment"])
	s.Headers = strMap(cfg["headers"])
	if e, ok := cfg["enabled"].(bool); ok && !e {
		s.Enabled = false
	}
	return s
}

// openCodeEntry is a server as OpenCode's config holds it.
func openCodeEntry(s Server) map[string]any {
	if s.Transport != "" && s.Transport != "stdio" {
		def := map[string]any{"type": "remote", "url": s.URL, "enabled": true}
		if len(s.Headers) > 0 {
			def["headers"] = s.Headers
		}
		return def
	}
	def := map[string]any{"type": "local", "command": append([]string{s.Command}, s.Args...), "enabled": true}
	if len(s.Env) > 0 {
		def["environment"] = s.Env
	}
	return def
}

// openCodeConfig is OpenCode's global config file (opencode.jsonc when
// that's the one there).
func openCodeConfig() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		dir = filepath.Join(config.Home(), ".config")
	}
	dir = filepath.Join(dir, "opencode")
	if _, err := os.Stat(filepath.Join(dir, "opencode.jsonc")); err == nil {
		return filepath.Join(dir, "opencode.jsonc")
	}
	return filepath.Join(dir, "opencode.json")
}

// writeFile replaces path atomically, keeping its permissions.
func writeFile(path string, b []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".mcp-hub-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// MARK: JSON that keeps its key order

type object struct {
	keys   []string
	values map[string]json.RawMessage
}

func parseObject(b []byte) (*object, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not an object")
	}
	o := &object{values: map[string]json.RawMessage{}}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o.set(k, v)
	}
	return o, nil
}

func (o *object) get(k string) (json.RawMessage, bool) {
	v, ok := o.values[k]
	return v, ok
}

func (o *object) set(k string, v json.RawMessage) {
	if _, ok := o.values[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.values[k] = v
}

func (o *object) remove(k string) {
	delete(o.values, k)
	for i, x := range o.keys {
		if x == k {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

func (o *object) encode() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.Write(o.values[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}

// readDoc reads a JSON (or JSONC) object file; a missing file is empty.
func readDoc(path string) (*object, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &object{values: map[string]json.RawMessage{}}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return &object{values: map[string]json.RawMessage{}}, nil
	}
	o, err := parseObject(stripJSONC(raw))
	if err != nil {
		return nil, fmt.Errorf("%s isn't a JSON object: %v", config.Tilde(path), err)
	}
	return o, nil
}

// stripJSONC removes comments and trailing commas outside strings.
func stripJSONC(b []byte) []byte {
	var out []byte
	inStr := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			if c == '\\' && i+1 < len(b) {
				i++
				out = append(out, b[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			for i < len(b) && b[i] != '\n' {
				i++
			}
			i--
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			i += 2
			for i+1 < len(b) && !(b[i] == '*' && b[i+1] == '/') {
				i++
			}
			i++
		case c == ',':
			j := i + 1
			for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
				j++
			}
			if j < len(b) && (b[j] == '}' || b[j] == ']') {
				continue
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

// hasComments: the file has // or /* */ comments outside strings.
func hasComments(b []byte) bool {
	inStr := false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case inStr && c == '\\':
			i++
		case c == '"':
			inStr = !inStr
		case !inStr && c == '/' && i+1 < len(b) && (b[i+1] == '/' || b[i+1] == '*'):
			return true
		}
	}
	return false
}

// MARK: the agents

func appSupport(parts ...string) string {
	return filepath.Join(append([]string{config.Home(), "Library", "Application Support"}, parts...)...)
}

var (
	claudeDesktop = fileAgent{fileFormat{
		id: ClaudeDesktop, name: "Claude Desktop",
		apps:       []string{"/Applications/Claude.app", filepath.Join(config.Home(), "Applications", "Claude.app")},
		file:       func() string { return appSupport("Claude", "claude_desktop_config.json") },
		key:        "mcpServers",
		remoteHint: "add remote servers in Claude Desktop under Settings › Connectors, or move them to the hub",
	}}
	cursor = fileAgent{fileFormat{
		id: Cursor, name: "Cursor",
		apps:   []string{"/Applications/Cursor.app", filepath.Join(config.Home(), "Applications", "Cursor.app")},
		file:   func() string { return filepath.Join(config.Home(), ".cursor", "mcp.json") },
		key:    "mcpServers",
		remote: true,
	}}
	vscode = fileAgent{fileFormat{
		id: VSCode, name: "VS Code",
		apps:   []string{"/Applications/Visual Studio Code.app", filepath.Join(config.Home(), "Applications", "Visual Studio Code.app")},
		file:   func() string { return appSupport("Code", "User", "mcp.json") },
		key:    "servers",
		typed:  true,
		remote: true,
	}}
	openCode = fileAgent{fileFormat{
		id: OpenCode, name: "OpenCode",
		apps: []string{filepath.Join(config.Home(), ".opencode", "bin", "opencode"), filepath.Join(config.Home(), ".local", "bin", "opencode"),
			"/opt/homebrew/bin/opencode", "/usr/local/bin/opencode"},
		file:     openCodeConfig,
		key:      "mcp",
		remote:   true,
		opencode: true,
	}}
)
