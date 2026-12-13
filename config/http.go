package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// HTTPConfig is the "http" section: whether the hub also serves MCP over
// Streamable HTTP, and where: a unix socket (the layout's, or the embedding
// app's), a TCP address (a loopback one unless Public says otherwise), or
// both. NoSocket leaves the socket out, so TCP is the only way in.
type HTTPConfig struct {
	Enabled  bool   `json:"enabled"`
	Addr     string `json:"addr,omitempty"`
	Public   bool   `json:"public,omitempty"`
	NoSocket bool   `json:"noSocket,omitempty"`
}

// readHTTP reads the "http" section of a config document.
func readHTTP(m map[string]any) HTTPConfig {
	var h HTTPConfig
	h.Enabled, _ = m["enabled"].(bool)
	h.Addr, _ = m["addr"].(string)
	h.Public, _ = m["public"].(bool)
	if s, ok := m["socket"].(bool); ok {
		h.NoSocket = !s
	}
	return h
}

// CheckHTTPAddr refuses an address that isn't loopback, unless public.
func CheckHTTPAddr(addr string, public bool) error {
	if addr == "" || public {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("the address %q isn't host:port", addr)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("%s isn't a loopback address; anyone who reaches it with a token can run every tool on this Mac, so say --public to allow it", addr)
}

// SetHTTP changes the "http" section.
func SetHTTP(path string, change func(h *HTTPConfig)) error {
	return Edit(path, func(d *Doc) error {
		var h HTTPConfig
		if m, ok := d.m["http"].(map[string]any); ok {
			h = readHTTP(m)
		}
		change(&h)
		if err := CheckHTTPAddr(h.Addr, h.Public); err != nil {
			return err
		}
		if h.NoSocket && h.Addr == "" && h.Enabled {
			return errors.New("without the socket it needs a TCP address or port to listen on")
		}
		v := map[string]any{"enabled": h.Enabled}
		if h.Addr != "" {
			v["addr"] = h.Addr
		}
		if h.Public {
			v["public"] = true
		}
		if h.NoSocket {
			v["socket"] = false
		}
		d.m["http"] = v
		return nil
	})
}

// MARK: tokens

// TokensFile holds the HTTP tokens, beside the config (0600).
func TokensFile(configFile string) string {
	return filepath.Join(filepath.Dir(configFile), "http-tokens.json")
}

// Tokens are the HTTP tokens by name.
type Tokens map[string]string

// LoadTokens reads the tokens; none when there's no file.
func LoadTokens(path string) (Tokens, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Tokens{}, nil
	}
	if err != nil {
		return nil, err
	}
	var t Tokens
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s isn't valid: %v", Tilde(path), err)
	}
	if t == nil {
		t = Tokens{}
	}
	return t, nil
}

// SaveTokens writes the tokens, private to the user.
func SaveTokens(path string, t Tokens) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(t, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// NewToken is a fresh random token.
func NewToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "mcph_" + base64.RawURLEncoding.EncodeToString(b)
}

// Names are the tokens' names, sorted.
func (t Tokens) Names() []string {
	out := make([]string, 0, len(t))
	for n := range t {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ValidTokenName: letters, digits, - and _.
func ValidTokenName(name string) bool {
	return name != "" && strings.IndexFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) < 0
}
