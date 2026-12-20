package config

import (
	"fmt"

	"github.com/BurntSushi/toml"
)

// GrokServers reads the MCP servers a Grok Build config.toml holds
// ([mcp_servers.NAME]) in the shape Claude Code's config has, so the same
// code can read either: type, command, args, env, url, headers, and
// enabled (false for one turned off in its table or listed in
// disabled_mcp_servers).
func GrokServers(text []byte) (map[string]any, error) {
	var doc struct {
		Servers  map[string]map[string]any `toml:"mcp_servers"`
		Disabled []string                  `toml:"disabled_mcp_servers"`
	}
	if _, err := toml.Decode(string(text), &doc); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for name, in := range doc.Servers {
		cfg := map[string]any{"type": "stdio"}
		if url, ok := in["url"].(string); ok && url != "" {
			cfg["type"], cfg["url"] = "http", url
		}
		for _, k := range []string{"command", "args", "env", "headers"} {
			if v, ok := in[k]; ok {
				cfg[k] = v
			}
		}
		if on, ok := in["enabled"].(bool); ok && !on {
			cfg["enabled"] = false
		}
		out[name] = cfg
	}
	for _, n := range doc.Disabled {
		if cfg, ok := out[n].(map[string]any); ok {
			cfg["enabled"] = false
		}
	}
	return out, nil
}

// GrokCompat says which other agents' MCP servers Grok Build also loads
// ([compat.claude] and [compat.cursor] mcps; on unless turned off).
func GrokCompat(text []byte) (claude, cursor bool, err error) {
	var doc struct {
		Compat map[string]struct {
			MCPs *bool `toml:"mcps"`
		} `toml:"compat"`
	}
	if _, err := toml.Decode(string(text), &doc); err != nil {
		return false, false, fmt.Errorf("config.toml: %w", err)
	}
	on := func(k string) bool { c := doc.Compat[k]; return c.MCPs == nil || *c.MCPs }
	return on("claude"), on("cursor"), nil
}
