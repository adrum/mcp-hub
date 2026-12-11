package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// The tool cache: each server's tools/list result, serverInfo,
// instructions and (when it offers the skills extension) skills/list, saved
// to <cache>/<name>.json so the hub can answer tools/list and skills/list
// without starting anything. An entry is valid only while its fingerprint
// (command, args, env, cwd, and the resolved binary's path and mtime) still
// matches the config entry.

// cacheVersion is bumped when the entry format changes; older entries are
// refetched.
const cacheVersion = 5

// Entry is what a server told the hub about itself.
type Entry struct {
	CacheVersion    int            `json:"cacheVersion"`
	Fingerprint     string         `json:"fingerprint"`
	SavedAt         int64          `json:"savedAt"`
	ProtocolVersion string         `json:"protocolVersion,omitempty"`
	ServerInfo      any            `json:"serverInfo"`
	Capabilities    map[string]any `json:"capabilities"`
	Instructions    string         `json:"instructions,omitempty"`
	Tools           []any          `json:"tools"`
	// Skills are the server's skill entries (as kept, in its own URIs) when
	// it declares the skills extension; nil when it doesn't.
	Skills []any `json:"skills"`
	// Resources, ResourceTemplates and Prompts are the server's lists when
	// it declares the capability; nil when it doesn't.
	Resources         []any `json:"resources"`
	ResourceTemplates []any `json:"resourceTemplates"`
	Prompts           []any `json:"prompts"`
}

func newEntry(fp string, init map[string]any, tools, skills []any) *Entry {
	e := &Entry{CacheVersion: cacheVersion, Fingerprint: fp, SavedAt: nowSecs(), Tools: tools, Skills: skills, ServerInfo: init["serverInfo"]}
	e.ProtocolVersion, _ = init["protocolVersion"].(string)
	e.Capabilities, _ = init["capabilities"].(map[string]any)
	if e.Capabilities == nil {
		e.Capabilities = map[string]any{}
	}
	if s, ok := init["instructions"].(string); ok {
		e.Instructions = strings.TrimSpace(s)
	}
	if e.Tools == nil {
		e.Tools = []any{}
	}
	return e
}

// OffersSkills is true when the server declared the skills extension.
func (e *Entry) OffersSkills() bool { return skillsExtension(e.Capabilities) != nil }

// DirectoryRead is true when the server answers resources/directory/read.
func (e *Entry) DirectoryRead() bool { return directoryRead(e.Capabilities) }

func (e *Entry) clone() *Entry {
	c := *e
	c.Tools = append([]any(nil), e.Tools...)
	if e.Skills != nil {
		c.Skills = append([]any{}, e.Skills...)
	}
	c.Resources = cloneList(e.Resources)
	c.ResourceTemplates = cloneList(e.ResourceTemplates)
	c.Prompts = cloneList(e.Prompts)
	return &c
}

func cloneList(l []any) []any {
	if l == nil {
		return nil
	}
	return append([]any{}, l...)
}

// capability is the server's capability object (resources, prompts,
// completions), or nil when it didn't declare it.
func (e *Entry) capability(name string) map[string]any {
	c, _ := e.Capabilities[name].(map[string]any)
	return c
}

// resolveCommand finds command the way a shell would: as a path when it has
// a / (relative to cwd), else on pathEnv.
func resolveCommand(command, cwd, pathEnv string) string {
	if strings.Contains(command, "/") {
		p := command
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
		return ""
	}
	for _, d := range strings.Split(pathEnv, ":") {
		if d == "" {
			continue
		}
		p := filepath.Join(d, command)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// fingerprint of what decides a server's tools: its command line,
// environment and working folder, and the binary it resolves to (path and
// modification time, so an upgrade invalidates the cache).
func fingerprint(s config.Server, cwd, pathEnv string) string {
	var b strings.Builder
	b.WriteString("v1\x00" + s.Command)
	for _, a := range s.Args {
		b.WriteString("\x00" + a)
	}
	b.WriteString("\x00env")
	for _, k := range config.SortedKeys(s.Env) {
		b.WriteString("\x00" + k + "=" + s.Env[k])
	}
	if s.URL != "" {
		b.WriteString("\x00url\x00" + s.URL)
		for _, k := range config.SortedKeys(s.Headers) {
			b.WriteString("\x00" + k + "=" + s.Headers[k])
		}
	}
	b.WriteString("\x00cwd\x00" + cwd + "\x00bin\x00")
	if bin := resolveCommand(s.Command, cwd, pathEnv); bin != "" {
		mtime := ""
		if fi, err := os.Stat(bin); err == nil {
			t := fi.ModTime()
			mtime = fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
		}
		b.WriteString(bin + "\x00" + mtime)
	} else {
		b.WriteString("unresolved")
	}
	return fmt.Sprintf("%016x", fnv64([]byte(b.String())))
}

func cacheFile(dir, name string) string {
	safe := strings.Map(func(c rune) rune {
		if c < 128 && (isAlnum(byte(c)) || c == '_' || c == '-' || c == '.') {
			return c
		}
		return '_'
	}, name)
	return filepath.Join(dir, safe+".json")
}

func loadCache(dir, name string) *Entry {
	b, err := os.ReadFile(cacheFile(dir, name))
	if err != nil {
		return nil
	}
	v, err := protocol.Decode(b)
	if err != nil {
		return nil
	}
	// Round-trip through the decoder that keeps numbers exact.
	m, _ := v.(map[string]any)
	if n, ok := m["cacheVersion"].(json.Number); !ok || n.String() != fmt.Sprint(cacheVersion) {
		return nil
	}
	e := &Entry{CacheVersion: cacheVersion}
	e.Fingerprint, _ = m["fingerprint"].(string)
	if n, ok := m["savedAt"].(json.Number); ok {
		e.SavedAt, _ = n.Int64()
	}
	e.ProtocolVersion, _ = m["protocolVersion"].(string)
	e.ServerInfo = m["serverInfo"]
	e.Capabilities, _ = m["capabilities"].(map[string]any)
	if e.Capabilities == nil {
		e.Capabilities = map[string]any{}
	}
	e.Instructions, _ = m["instructions"].(string)
	tools, ok := m["tools"].([]any)
	if !ok || e.Fingerprint == "" {
		return nil
	}
	e.Tools = tools
	e.Skills, _ = m["skills"].([]any)
	e.Resources, _ = m["resources"].([]any)
	e.ResourceTemplates, _ = m["resourceTemplates"].([]any)
	e.Prompts, _ = m["prompts"].([]any)
	return e
}

func loadValidCache(dir, name, fp string) *Entry {
	if dir == "" {
		return nil
	}
	if e := loadCache(dir, name); e != nil && e.Fingerprint == fp {
		return e
	}
	return nil
}

func saveCache(dir, name string, e *Entry) error {
	if dir == "" {
		return nil // an instance: its configured server keeps the cache
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("can't create %s: %w", dir, err)
	}
	return config.WriteJSON(cacheFile(dir, name), e)
}
