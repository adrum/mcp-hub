package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/austindrummond/mcp-hub/protocol"
)

// NotShareable are servers that misbehave when one process serves every
// session, so import leaves them in the agent until per-session and
// per-project modes exist. ImportRequest.Include brings one in anyway.
var NotShareable = map[string]string{
	"porthole": "it keeps per-session state; it stays in your agent until per-session mode exists",
	"glab":     "it depends on each session's working folder; it stays in your agent until per-project mode exists",
}

// IsHub reports whether an agent's server entry is mcp-hub itself.
func IsHub(name, command string, hubNames []string) bool {
	base := filepath.Base(command)
	for _, n := range hubNames {
		if name == n || base == n {
			return true
		}
	}
	return false
}

// ImportOptions configure an import.
type ImportOptions struct {
	protocol.ImportRequest
	// ConfigFile is the hub's config.
	ConfigFile string
	// HubNames are names the hub goes by (its server name in agents, its
	// binary's name), so it never imports itself.
	HubNames []string
	// AddCommand is the shim's command line for `claude mcp add`.
	AddCommand []string
	// ServerName is what the agent calls the hub.
	ServerName string
}

// DefaultImportSource is Claude Code's user config.
func DefaultImportSource() string { return filepath.Join(Home(), ".claude.json") }

// Import copies an agent config's user-scope stdio servers into the hub's
// config (unless DryRun). The agent's config is only read.
func Import(o ImportOptions) (*protocol.ImportPlan, error) {
	from := o.From
	if from == "" {
		from = DefaultImportSource()
	}
	text, err := os.ReadFile(from)
	if err != nil {
		return nil, fmt.Errorf("can't read %s: %w", from, err)
	}
	agent, err := protocol.Decode(text)
	if err != nil {
		return nil, fmt.Errorf("%s isn't JSON: %w", Tilde(from), err)
	}
	existingText, err := ReadText(o.ConfigFile)
	if err != nil {
		return nil, err
	}
	var existing []any
	if strings.TrimSpace(string(existingText)) != "" {
		doc, err := protocol.Decode(existingText)
		if err != nil {
			return nil, fmt.Errorf("%s isn't valid JSON: %w", Tilde(o.ConfigFile), err)
		}
		if existing, err = Entries(doc); err != nil {
			return nil, err
		}
	}
	plan, adds := planImport(agent, existing, o)
	plan.From = from
	plan.Config = o.ConfigFile
	plan.DryRun = o.DryRun
	if !o.DryRun && len(adds) > 0 {
		err := Edit(o.ConfigFile, func(d *Doc) error {
			list := d.servers()
			for _, a := range adds {
				replaced := false
				for i, e := range list {
					if entryName(e) == a.Name {
						// Keep settings import doesn't know (idle timeout...).
						m, _ := e.(map[string]any)
						nv := ServerValue(a)
						for _, k := range []string{"command", "args", "env", "cwd"} {
							if v, ok := nv[k]; ok {
								m[k] = v
							} else {
								delete(m, k)
							}
						}
						list[i] = m
						replaced = true
					}
				}
				if !replaced {
					list = append(list, ServerValue(a))
				}
			}
			d.m["servers"] = list
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func planImport(agent any, existing []any, o ImportOptions) (*protocol.ImportPlan, []Server) {
	plan := &protocol.ImportPlan{Items: []protocol.ImportItem{}, Commands: []string{}}
	var adds []Server
	root, _ := agent.(map[string]any)
	servers, _ := root["mcpServers"].(map[string]any)
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	sort.Strings(names)
	include := map[string]bool{}
	for _, n := range o.Include {
		include[n] = true
	}
	var switched []string
	for _, name := range names {
		cfg, _ := servers[name].(map[string]any)
		kind, hasKind := cfg["type"].(string)
		_, hasURL := cfg["url"]
		stdio := (!hasKind && !hasURL) || kind == "stdio"
		if !stdio {
			if !hasKind {
				kind = "url"
			}
			plan.Items = append(plan.Items, protocol.ImportItem{Name: name, Action: "remote", Reason: kind})
			continue
		}
		command, _ := cfg["command"].(string)
		skip := func(why string) {
			plan.Items = append(plan.Items, protocol.ImportItem{Name: name, Action: "skipped", Reason: why})
		}
		if command == "" {
			skip("no command")
			continue
		}
		if IsHub(name, command, o.HubNames) {
			skip("this is mcp-hub itself")
			continue
		}
		if why, ok := NotShareable[name]; ok && !include[name] {
			skip(why)
			continue
		}
		if !ValidName(name) {
			skip("the name has characters the hub doesn't allow")
			continue
		}
		entry := map[string]any{"name": name, "command": command, "args": cfg["args"], "env": cfg["env"], "enabled": true, "mode": ModeShared}
		if cwd, ok := cfg["cwd"].(string); ok {
			entry["cwd"] = cwd
		}
		spec, err := ParseServer(entry)
		if err != nil {
			skip(err.Error())
			continue
		}
		item := protocol.ImportItem{Name: name, Command: CommandLine(spec), EnvKeys: SortedKeys(spec.Env)}
		var current any
		for _, e := range existing {
			if entryName(e) == name {
				current = e
			}
		}
		switch {
		case current == nil:
			item.Action = "add"
			adds = append(adds, spec)
			plan.Added++
		default:
			cur, err := ParseServer(current)
			switch {
			case err == nil && SameLaunch(cur, spec):
				item.Action = "unchanged"
			case o.Force:
				item.Action = "replace"
				adds = append(adds, spec)
			default:
				item.Action = "conflict"
				item.Reason = "registered with a different command; kept (use --force to replace)"
			}
		}
		if item.Action != "conflict" {
			switched = append(switched, name)
		}
		plan.Items = append(plan.Items, item)
	}
	if len(switched) > 0 {
		add := []string{"claude", "mcp", "add", "--scope", "user", o.ServerName, "--"}
		for _, w := range o.AddCommand {
			add = append(add, Quote(w))
		}
		plan.Commands = append(plan.Commands, strings.Join(add, " "))
		for _, n := range switched {
			plan.Commands = append(plan.Commands, "claude mcp remove --scope user "+Quote(n))
		}
	}
	return plan, adds
}
