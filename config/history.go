package config

import (
	"path/filepath"
	"strings"
)

// HistoryConfig is the "history" section: whether the hub keeps a
// searchable copy of agent sessions (Claude Code, Codex and OpenCode sessions),
// off unless enabled, and project folders (or globs) to leave out.
type HistoryConfig struct {
	Enabled bool     `json:"enabled"`
	Exclude []string `json:"exclude,omitempty"`
}

func readHistory(m map[string]any) HistoryConfig {
	var h HistoryConfig
	h.Enabled, _ = m["enabled"].(bool)
	if list, ok := m["exclude"].([]any); ok {
		for _, x := range list {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				h.Exclude = append(h.Exclude, strings.TrimSpace(s))
			}
		}
	}
	return h
}

// SetHistory changes the "history" section.
func SetHistory(path string, change func(h *HistoryConfig)) error {
	return Edit(path, func(d *Doc) error {
		var h HistoryConfig
		if m, ok := d.m["history"].(map[string]any); ok {
			h = readHistory(m)
		}
		change(&h)
		v := map[string]any{"enabled": h.Enabled}
		if len(h.Exclude) > 0 {
			list := make([]any, len(h.Exclude))
			for i, s := range h.Exclude {
				list[i] = s
			}
			v["exclude"] = list
		}
		d.m["history"] = v
		return nil
	})
}

// HistoryFile is the session history database, beside the cache folder.
func (l Layout) HistoryFile() string {
	return filepath.Join(filepath.Dir(l.CacheDir), "history.db")
}
