// A stand-in for the `claude` and `codex` CLIs' `mcp` subcommands, for the
// end-to-end tests. Run as claude it keeps ~/.claude.json's mcpServers; run
// as codex it keeps ~/.codex/servers.json and answers `mcp list --json` the
// way codex does.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func load(path string) map[string]any {
	doc := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &doc)
	}
	return doc
}

func save(path string, doc map[string]any) {
	os.MkdirAll(filepath.Dir(path), 0o755)
	b, _ := json.MarshalIndent(doc, "", "  ")
	os.WriteFile(path, b, 0o644)
}

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(1)
}

func main() {
	home := os.Getenv("HOME")
	args := os.Args[1:]
	if len(args) < 2 || args[0] != "mcp" {
		fail("only mcp is faked")
	}
	switch filepath.Base(os.Args[0]) {
	case "claude":
		path := filepath.Join(home, ".claude.json")
		doc := load(path)
		servers, _ := doc["mcpServers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		switch args[1] {
		case "add-json": // add-json --scope user NAME JSON
			name, def := args[4], map[string]any{}
			if _, ok := servers[name]; ok {
				fail("MCP server %s already exists in user config", name)
			}
			json.Unmarshal([]byte(args[5]), &def)
			servers[name] = def
		case "remove": // remove --scope user NAME
			if _, ok := servers[args[4]]; !ok {
				fail("No user-scoped MCP server found with name: %s", args[4])
			}
			delete(servers, args[4])
		case "get":
			if _, ok := servers[args[2]]; !ok {
				os.Exit(1)
			}
			return
		default:
			fail("unfaked: %v", args)
		}
		doc["mcpServers"] = servers
		save(path, doc)
	case "codex":
		path := filepath.Join(home, ".codex", "servers.json")
		servers := load(path)
		switch args[1] {
		case "list":
			names := make([]string, 0, len(servers))
			for n := range servers {
				names = append(names, n)
			}
			sort.Strings(names)
			out := []any{}
			for _, n := range names {
				out = append(out, map[string]any{"name": n, "enabled": true, "transport": servers[n]})
			}
			json.NewEncoder(os.Stdout).Encode(out)
		case "add": // add NAME [--env K=V]... (--url U | -- CMD ARGS...)
			name := args[2]
			t := map[string]any{"type": "stdio"}
			env := map[string]any{}
			for i := 3; i < len(args); i++ {
				switch args[i] {
				case "--env":
					k, v, _ := strings.Cut(args[i+1], "=")
					env[k] = v
					i++
				case "--url":
					t = map[string]any{"type": "streamable_http", "url": args[i+1]}
					i++
				case "--":
					t["command"] = args[i+1]
					t["args"] = args[i+2:]
					i = len(args)
				}
			}
			if len(env) > 0 {
				t["env"] = env
			}
			servers[name] = t
			save(path, servers)
		case "remove":
			if _, ok := servers[args[2]]; !ok {
				fail("No MCP server named '%s' found.", args[2])
			}
			delete(servers, args[2])
			save(path, servers)
		default:
			fail("unfaked: %v", args)
		}
	default:
		fail("run me as claude or codex")
	}
}
