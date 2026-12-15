package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/adrum/mcp-hub/protocol"
)

// The config file:
//
//	{"version": 1,
//	 "servers": [
//	   {"name": "blender", "command": "uv",
//	    "args": ["run", "--directory", "/path", "blender-mcp"],
//	    "env": {}, "cwd": null, "enabled": true, "mode": "shared",
//	    "idleTimeoutSecs": 600}],
//	 "skills": {"folders": ["~/skills"], "served": ["review-pr"],
//	            "disabled": ["old-skill", "github/review"]}}
//
// "served" names the managed skills (in Layout.SkillsDir) the hub serves
// over MCP; the rest reach agents only through their skills folders.
//
// "skills" may also be a bare list of folders (the older form). Only mode
// "mode" is "shared" (one process for every session), "per-session" (one
// for each agent session) or "per-project" (one for each working folder,
// shared by the sessions in it).

const (
	DefaultIdleSecs = 600
	ModeShared      = "shared"
	ModePerSession  = "per-session"
	ModePerProject  = "per-project"
)

// Modes are the modes a server can run in.
var Modes = []string{ModeShared, ModePerSession, ModePerProject}

// Server is one server entry. (The wire form is protocol.ServerConfig.)
type Server = protocol.ServerConfig

// Config is what the file holds, checked.
type Config struct {
	// Servers are the entries that run (mode shared), enabled or not, in
	// file order.
	Servers []Server
	Skipped []protocol.Skipped
	// SkillFolders as written (see Expand).
	SkillFolders []string
	// HTTP: serving the hub over MCP Streamable HTTP (off unless enabled).
	HTTP HTTPConfig
	// History: keeping a searchable copy of agent sessions (off unless
	// enabled).
	History HistoryConfig
	// BuiltinSkillFolders are folders of skills the embedding app ships
	// (Butler's): served like SkillFolders, but never in the file.
	BuiltinSkillFolders []string
	// DisabledSkills are skill ids (a local skill's name, or server/name)
	// the hub doesn't serve.
	DisabledSkills []string
	// ServedSkills are the managed skills the hub serves over MCP.
	ServedSkills []string
	// SkillsStore is where managed skills live: "npx" (~/.agents/skills,
	// the npx skills layout) or "" / "hub" (MCP Hub's own store).
	SkillsStore string
}

// SkillServed says whether the hub serves a managed skill.
func (c *Config) SkillServed(name string) bool {
	for _, s := range c.ServedSkills {
		if s == name {
			return true
		}
	}
	return false
}

// Server returns the entry named name.
func (c *Config) Server(name string) (Server, bool) {
	for _, s := range c.Servers {
		if s.Name == name {
			return s, true
		}
	}
	return Server{}, false
}

// SkillDisabled says whether the skill with this id is turned off.
func (c *Config) SkillDisabled(id string) bool {
	for _, d := range c.DisabledSkills {
		if d == id {
			return true
		}
	}
	return false
}

// ValidName is true for a server name: letters, digits, '_', '-' and '.'.
func ValidName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if !(c < 128 && (isAlnum(byte(c)) || c == '_' || c == '-' || c == '.')) {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func scalarString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return "null"
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// ParseServer checks one entry. Errors name what's wrong with it.
func ParseServer(v any) (Server, error) {
	obj, ok := v.(map[string]any)
	if !ok {
		return Server{}, errors.New("an entry is not an object")
	}
	name, _ := obj["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return Server{}, errors.New("an entry has no name")
	}
	if !ValidName(name) {
		return Server{}, fmt.Errorf("%q: names may use only letters, digits, '_', '-' and '.'", name)
	}
	command, _ := obj["command"].(string)
	url, _ := obj["url"].(string)
	url = strings.TrimSpace(url)
	switch {
	case url != "" && strings.TrimSpace(command) != "":
		return Server{}, fmt.Errorf("%s: give a command or a url, not both", name)
	case url != "":
		if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
			return Server{}, fmt.Errorf("%s: the url must start with https:// or http://", name)
		}
	case strings.TrimSpace(command) == "":
		return Server{}, fmt.Errorf("%s: no command or url", name)
	}
	s := Server{Name: name, URL: url, Command: command, Args: []string{}, Env: map[string]string{}, Enabled: true, Mode: ModeShared, IdleTimeoutSecs: DefaultIdleSecs}
	if h, ok := obj["headers"].(map[string]any); ok {
		s.Headers = map[string]string{}
		for k, x := range h {
			s.Headers[k] = scalarString(x)
		}
	}
	switch a := obj["args"].(type) {
	case nil:
	case []any:
		for _, x := range a {
			s.Args = append(s.Args, scalarString(x))
		}
	default:
		return Server{}, fmt.Errorf("%s: args must be a list of strings", name)
	}
	switch e := obj["env"].(type) {
	case nil:
	case map[string]any:
		for k, x := range e {
			s.Env[k] = scalarString(x)
		}
	default:
		return Server{}, fmt.Errorf("%s: env must be an object of strings", name)
	}
	if cwd, ok := obj["cwd"].(string); ok {
		s.Cwd = cwd
	}
	if en, ok := obj["enabled"].(bool); ok {
		s.Enabled = en
	}
	if m, ok := obj["mode"].(string); ok {
		s.Mode = m
	}
	if n, ok := number(obj["idleTimeoutSecs"]); ok && n >= 0 {
		s.IdleTimeoutSecs = int(n)
	}
	return s, nil
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case int:
		return float64(n), true
	}
	return 0, false
}

// ServerValue is an entry as the file holds it.
func ServerValue(s Server) map[string]any {
	args := make([]any, len(s.Args))
	for i, a := range s.Args {
		args[i] = a
	}
	env := map[string]any{}
	for k, v := range s.Env {
		env[k] = v
	}
	mode := s.Mode
	if mode == "" {
		mode = ModeShared
	}
	v := map[string]any{
		"name": s.Name, "command": s.Command, "args": args, "env": env,
		"enabled": s.Enabled, "mode": mode,
	}
	if s.URL != "" {
		v = map[string]any{"name": s.Name, "url": s.URL, "enabled": s.Enabled, "mode": mode}
		if len(s.Headers) > 0 {
			h := map[string]any{}
			for k, x := range s.Headers {
				h[k] = x
			}
			v["headers"] = h
		}
	}
	if s.Cwd != "" {
		v["cwd"] = s.Cwd
	}
	if s.IdleTimeoutSecs != 0 && s.IdleTimeoutSecs != DefaultIdleSecs {
		v["idleTimeoutSecs"] = s.IdleTimeoutSecs
	}
	return v
}

// CommandLine is a server's command for people to read.
func CommandLine(s Server) string {
	if s.URL != "" {
		return s.URL
	}
	parts := []string{Quote(s.Command)}
	for _, a := range s.Args {
		parts = append(parts, Quote(a))
	}
	return strings.Join(parts, " ")
}

// Quote a word for a POSIX shell, only when it needs it.
func Quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(c rune) bool {
		return !(c < 128 && (isAlnum(byte(c)) || strings.ContainsRune("-_./:=@+,%", c)))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SameLaunch is true when two entries start the same process.
func SameLaunch(a, b Server) bool {
	if a.URL != b.URL || len(a.Headers) != len(b.Headers) {
		return false
	}
	for k, v := range a.Headers {
		if b.Headers[k] != v {
			return false
		}
	}
	if a.Command != b.Command || a.Cwd != b.Cwd || len(a.Args) != len(b.Args) || len(a.Env) != len(b.Env) {
		return false
	}
	for i := range a.Args {
		if a.Args[i] != b.Args[i] {
			return false
		}
	}
	for k, v := range a.Env {
		if bv, ok := b.Env[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// Entries are a document's server entries, raw.
func Entries(doc any) ([]any, error) {
	switch d := doc.(type) {
	case nil:
		return nil, nil
	case []any:
		return d, nil
	case map[string]any:
		switch s := d["servers"].(type) {
		case nil:
			return nil, nil
		case []any:
			return s, nil
		default:
			return nil, errors.New(`"servers" must be a list`)
		}
	default:
		return nil, errors.New(`the config must be an object with a "servers" list`)
	}
}

func folderOf(item any) string {
	switch t := item.(type) {
	case string:
		return strings.TrimSpace(t)
	case map[string]any:
		p, _ := t["path"].(string)
		return strings.TrimSpace(p)
	}
	return ""
}

// skillsSection reads "skills": a list of folders, or {folders, disabled}.
func skillsSection(doc map[string]any, skipped *[]protocol.Skipped) (folders, disabled []string) {
	raw, ok := doc["skills"]
	if !ok || raw == nil {
		return nil, nil
	}
	var list []any
	switch s := raw.(type) {
	case []any:
		list = s
	case map[string]any:
		switch f := s["folders"].(type) {
		case nil:
		case []any:
			list = f
		default:
			*skipped = append(*skipped, protocol.Skipped{Name: "skills", Reason: `"skills.folders" must be a list of folders`})
		}
		if d, ok := s["disabled"].([]any); ok {
			for _, x := range d {
				if id, ok := x.(string); ok && strings.TrimSpace(id) != "" {
					disabled = append(disabled, strings.TrimSpace(id))
				}
			}
		}
	default:
		*skipped = append(*skipped, protocol.Skipped{Name: "skills", Reason: `"skills" must be a list of folders or an object with "folders"`})
		return nil, nil
	}
	seen := map[string]bool{}
	for _, item := range list {
		p := folderOf(item)
		switch {
		case p == "":
			*skipped = append(*skipped, protocol.Skipped{Name: "skills", Reason: fmt.Sprintf("%v is not a folder path", item)})
		case !seen[p]:
			seen[p] = true
			folders = append(folders, p)
		}
	}
	return folders, disabled
}

// Parse checks a config file's text.
func Parse(text []byte) (*Config, error) {
	c := &Config{}
	if strings.TrimSpace(string(text)) == "" {
		return c, nil
	}
	doc, err := protocol.Decode(text)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if m, ok := doc.(map[string]any); ok {
		c.SkillFolders, c.DisabledSkills = skillsSection(m, &c.Skipped)
		if hc, ok := m["http"].(map[string]any); ok {
			c.HTTP = readHTTP(hc)
		}
		if hc, ok := m["history"].(map[string]any); ok {
			c.History = readHistory(hc)
		}
		if sk, ok := m["skills"].(map[string]any); ok {
			c.SkillsStore, _ = sk["store"].(string)
			if list, ok := sk["served"].([]any); ok {
				for _, x := range list {
					if n, ok := x.(string); ok && strings.TrimSpace(n) != "" {
						c.ServedSkills = append(c.ServedSkills, strings.TrimSpace(n))
					}
				}
			}
		}
	}
	entries, err := Entries(doc)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i, e := range entries {
		label := "entry " + strconv.Itoa(i+1)
		if m, ok := e.(map[string]any); ok {
			if n, ok := m["name"].(string); ok && n != "" {
				label = n
			}
		}
		s, err := ParseServer(e)
		if err != nil {
			c.Skipped = append(c.Skipped, protocol.Skipped{Name: label, Reason: err.Error()})
			continue
		}
		if seen[s.Name] {
			c.Skipped = append(c.Skipped, protocol.Skipped{Name: s.Name, Reason: "a server with this name is listed earlier"})
			continue
		}
		seen[s.Name] = true
		if !slices.Contains(Modes, s.Mode) {
			c.Skipped = append(c.Skipped, protocol.Skipped{Name: s.Name, Reason: fmt.Sprintf("unknown mode %q (shared, per-session or per-project)", s.Mode)})
			continue
		}
		c.Servers = append(c.Servers, s)
	}
	return c, nil
}

// ReadText reads the config file; a missing file reads as empty.
func ReadText(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("can't read %s: %w", path, err)
	}
	return b, nil
}

// Load reads and checks the config file.
func Load(path string) (*Config, error) {
	text, err := ReadText(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Tilde(path), err)
	}
	return c, nil
}

// SortedKeys of a string map.
func SortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// AllSkillFolders are the configured skill folders, then the built-in ones
// not already listed.
func (c *Config) AllSkillFolders() []string {
	out := append([]string{}, c.SkillFolders...)
	for _, b := range c.BuiltinSkillFolders {
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}

// IsBuiltinSkillFolder reports whether dir (expanded) is a built-in one.
func (c *Config) IsBuiltinSkillFolder(dir, base string) bool {
	for _, b := range c.BuiltinSkillFolders {
		if Expand(b, base) == dir {
			return true
		}
	}
	return false
}
