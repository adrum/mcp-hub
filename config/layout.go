// Package config is where mcp-hub keeps things and what its config file
// holds: the servers it runs and the skills it serves.
//
// It follows Butler's conventions: one JSON config file in a Config
// folder, data (the tool cache) in Data, the socket in Run, and logs in
// ~/Library/Logs. While the daemon runs it applies every edit (clients ask
// it over the control channel); when it doesn't, the CLI edits the file
// itself. Either way edits go through Edit, which locks the file.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Layout says where everything lives. Embedders (Butler) build their own;
// DefaultLayout is the standalone one.
type Layout struct {
	// ConfigFile is the JSON config (servers, skills).
	ConfigFile string `json:"configFile"`
	// CacheDir holds each server's cached tools and skills.
	CacheDir string `json:"cacheDir"`
	// SkillsDir holds the skills the hub manages; agents get them through
	// symlinks in their own skills folders.
	SkillsDir string `json:"skillsDir"`
	// Socket is the hub's Unix socket. Its folder must be private (0700).
	Socket string `json:"socket"`
	// LogFile is where a daemon started in the background writes.
	LogFile string `json:"logFile"`
	// Legacy is an older config file to move to ConfigFile when ConfigFile
	// doesn't exist yet ("" for none).
	Legacy string `json:"-"`
}

// Home is the user's home folder.
func Home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "/"
}

func envDir(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}

// DefaultLayout is mcp-hub's own:
//
//	~/Library/Application Support/mcp-hub/Config/servers.json
//	~/Library/Application Support/mcp-hub/Data/cache/
//	~/Library/Application Support/mcp-hub/Run/hub.sock
//	~/Library/Logs/mcp-hub/hub.log
//
// MCP_HUB_HOME moves the whole Application Support folder (and logs into
// it), MCP_HUB_SOCKET_DIR the socket's folder, MCP_HUB_LOG_DIR the logs,
// and MCP_HUB_CONFIG the config file alone.
func DefaultLayout() Layout {
	custom := envDir("MCP_HUB_HOME")
	root := custom
	if root == "" {
		root = filepath.Join(Home(), "Library", "Application Support", "mcp-hub")
	}
	l := Layout{
		ConfigFile: filepath.Join(root, "Config", "servers.json"),
		CacheDir:   filepath.Join(root, "Data", "cache"),
		SkillsDir:  filepath.Join(root, "Data", "skills"),
		Socket:     filepath.Join(root, "Run", "hub.sock"),
		LogFile:    filepath.Join(Home(), "Library", "Logs", "mcp-hub", "hub.log"),
		Legacy:     filepath.Join(root, "servers.json"),
	}
	if custom != "" {
		l.LogFile = filepath.Join(root, "Logs", "hub.log")
	}
	if d := envDir("MCP_HUB_SOCKET_DIR"); d != "" {
		l.Socket = filepath.Join(d, "hub.sock")
	}
	if d := envDir("MCP_HUB_LOG_DIR"); d != "" {
		l.LogFile = filepath.Join(d, "hub.log")
	}
	if f := envDir("MCP_HUB_CONFIG"); f != "" {
		l.ConfigFile = f
		l.Legacy = ""
	}
	return l
}

// ButlerLayout is the layout for mcp-hub inside Butler, given Butler's
// Application Support folder (~/Library/Application Support/Butler):
//
//	Config/mcp-servers.json, Data/mcp-hub/cache, Run/mcp-hub.sock,
//	~/Library/Logs/Butler/mcp-hub.log
func ButlerLayout(butlerRoot string) Layout {
	return Layout{
		ConfigFile: filepath.Join(butlerRoot, "Config", "mcp-servers.json"),
		CacheDir:   filepath.Join(butlerRoot, "Data", "mcp-hub", "cache"),
		SkillsDir:  filepath.Join(butlerRoot, "Data", "mcp-hub", "skills"),
		Socket:     filepath.Join(butlerRoot, "Run", "mcp-hub.sock"),
		LogFile:    filepath.Join(Home(), "Library", "Logs", "Butler", "mcp-hub.log"),
	}
}

// IsDefault is true when no environment override is set: the real,
// per-user hub (the only one the LaunchAgent may run).
func IsDefault() bool {
	for _, k := range []string{"MCP_HUB_HOME", "MCP_HUB_SOCKET_DIR", "MCP_HUB_CONFIG"} {
		if envDir(k) != "" {
			return false
		}
	}
	return true
}

// BaseDir is the folder relative skill folders are taken from: the config
// file's.
func (l Layout) BaseDir() string { return filepath.Dir(l.ConfigFile) }

// Migrate moves a legacy config file into place when there's no config
// yet. It's safe to call every time.
func (l Layout) Migrate() error {
	if l.Legacy == "" {
		return nil
	}
	if _, err := os.Stat(l.ConfigFile); err == nil {
		return nil
	}
	if _, err := os.Stat(l.Legacy); err != nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(l.ConfigFile), 0o700); err != nil {
		return err
	}
	if err := os.Rename(l.Legacy, l.ConfigFile); err != nil {
		return fmt.Errorf("can't move %s to %s: %w", l.Legacy, l.ConfigFile, err)
	}
	return nil
}

// Tilde shows a path under the home folder as ~/...
func Tilde(p string) string {
	home := Home()
	if home != "/" && (p == home || strings.HasPrefix(p, home+"/")) {
		return "~" + p[len(home):]
	}
	return p
}

// Expand turns ~/x into the home folder's x; relative paths are taken from
// base.
func Expand(p, base string) string {
	switch {
	case p == "~":
		return Home()
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(Home(), p[2:])
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	default:
		return filepath.Join(base, p)
	}
}

// ChildPath is PATH for the servers the hub starts: the hub's own PATH plus
// the usual install locations. Under launchd the PATH is only
// /usr/bin:/bin:/usr/sbin:/sbin, where npx, uv and friends aren't.
func ChildPath() string {
	home := Home()
	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		if d != "" && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	for _, d := range strings.Split(os.Getenv("PATH"), ":") {
		add(d)
	}
	for _, d := range []string{
		"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin",
		filepath.Join(home, ".local/bin"), filepath.Join(home, ".cargo/bin"),
		"/usr/bin", "/bin", "/usr/sbin", "/sbin",
	} {
		add(d)
	}
	return strings.Join(dirs, ":")
}
