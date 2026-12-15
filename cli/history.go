package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/history"
	"github.com/adrum/mcp-hub/protocol"
)

// historyReport is what `history` (status) prints.
type historyReport struct {
	Enabled bool     `json:"enabled"`
	Exclude []string `json:"exclude"`
	// Database is the file, and Stats what it holds (when it exists).
	Database string         `json:"database"`
	Stats    *history.Stats `json:"stats,omitempty"`
	// Hub is the running hub's import, when it's running and history is on.
	Hub     *protocol.HistoryStatus `json:"hub,omitempty"`
	Import  *history.ImportResult   `json:"import,omitempty"`
	Message string                  `json:"message,omitempty"`
}

func (a *app) historyReport() (historyReport, error) {
	cfg, err := config.Load(a.layout().ConfigFile)
	if err != nil {
		return historyReport{}, err
	}
	path := a.layout().HistoryFile()
	rep := historyReport{Enabled: cfg.History.Enabled, Exclude: cfg.History.Exclude, Database: path}
	if rep.Exclude == nil {
		rep.Exclude = []string{}
	}
	if _, err := os.Stat(path); err == nil {
		if d, err := history.Open(path); err == nil {
			if st, err := d.Stats(path); err == nil {
				rep.Stats = &st
			}
			d.Close()
		}
	}
	if c, err := a.dial(); err == nil {
		if st, err := c.Status(); err == nil {
			rep.Hub = st.History
		}
		c.Close()
	}
	return rep, nil
}

func (a *app) printHistory(rep historyReport) error {
	return a.print(rep, func(w io.Writer) {
		if rep.Message != "" {
			fmt.Fprintln(w, rep.Message)
		}
		state := "off"
		if rep.Enabled {
			state = "on"
			if rep.Hub != nil && rep.Hub.Importing {
				state = "on, importing"
			}
		}
		fmt.Fprintf(w, "Session history: %s\n", state)
		fmt.Fprintf(w, "database: %s\n", rep.Database)
		if s := rep.Stats; s != nil {
			fmt.Fprintf(w, "sessions: %d (%s), %d messages, %s\n", s.Sessions, byAgent(s.ByAgent), s.Messages, humanBytes(s.Bytes))
		}
		if h := rep.Hub; h != nil && h.LastImport > 0 {
			fmt.Fprintf(w, "last import: %s\n", time.Unix(h.LastImport, 0).Format("2006-01-02 15:04:05"))
		}
		if h := rep.Hub; h != nil && h.Error != "" {
			fmt.Fprintf(w, "error: %s\n", h.Error)
		}
		if len(rep.Exclude) > 0 {
			fmt.Fprintf(w, "excluded: %s\n", strings.Join(rep.Exclude, ", "))
		}
		if r := rep.Import; r != nil {
			fmt.Fprintf(w, "imported %d, unchanged %d, skipped %d\n", r.Imported, r.Unchanged, r.Skipped)
			for _, e := range r.Errors {
				fmt.Fprintf(w, "error: %s\n", e)
			}
		}
	})
}

func byAgent(m map[string]int) string {
	var parts []string
	for _, a := range []string{history.ClaudeCode, history.Codex, history.OpenCode} {
		if m[a] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", a, m[a]))
		}
	}
	return strings.Join(parts, ", ")
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KB", n>>10)
	}
}

// historyDB opens the database for reading, if there is one.
func (a *app) historyDB() (*history.DB, error) {
	path := a.layout().HistoryFile()
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("there's no session history yet; turn it on with `%s history enable`", a.command())
	}
	return history.Open(path)
}

// importHistory imports through the hub when it runs (so only one import
// runs at a time), else here.
func (a *app) importHistory(cfg config.HistoryConfig) (historyReport, error) {
	if c, err := a.dial(); err == nil {
		var st protocol.HistoryStatus
		err := c.Call(protocol.MethodHistoryImport, nil, &st)
		c.Close()
		if err != nil {
			return historyReport{}, err
		}
		rep, err := a.historyReport()
		rep.Message = fmt.Sprintf("Imported %d session(s)", st.Imported)
		return rep, err
	}
	d, err := history.Open(a.layout().HistoryFile())
	if err != nil {
		return historyReport{}, err
	}
	home, _ := os.UserHomeDir()
	r, err := history.Import(d, history.ImportOptions{Home: home, Exclude: cfg.Exclude})
	d.Close()
	if err != nil {
		return historyReport{}, err
	}
	rep, err := a.historyReport()
	rep.Import = &r
	return rep, err
}

func (a *app) historyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "history",
		Short: "Keep a searchable copy of agent sessions (off unless enabled)",
		Long: "Keep a searchable copy of Claude Code, Codex and OpenCode sessions in a local database, so any\n" +
			"agent can find earlier work through the hub's history_search, history_list and\n" +
			"history_get tools, and you can with the commands below. Off unless enabled; the\n" +
			"hub imports new sessions every few minutes while it's on. Tool calls and their\n" +
			"results are kept shortened; thinking isn't kept.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rep, err := a.historyReport()
			if err != nil {
				return err
			}
			return a.printHistory(rep)
		},
	}
	status := &cobra.Command{Use: "status", Short: "Show whether it's on and what it holds", Args: cobra.NoArgs, RunE: cmd.RunE}

	var exclude []string
	enable := &cobra.Command{
		Use:   "enable [--exclude FOLDER]...",
		Short: "Turn session history on (the hub then imports every session)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := config.SetHistory(a.layout().ConfigFile, func(h *config.HistoryConfig) {
				h.Enabled = true
				for _, e := range exclude {
					e = historyFolder(e)
					if !slices.Contains(h.Exclude, e) {
						h.Exclude = append(h.Exclude, e)
					}
				}
			}); err != nil {
				return err
			}
			a.reloadHub()
			skillErr := a.installResumeSkill()
			rep, err := a.historyReport()
			rep.Message = "Session history is on; /hub-resume ($hub-resume in Codex) loads a session from any agent"
			if skillErr != nil {
				rep.Message += fmt.Sprintf(" (but the hub-resume skill couldn't be installed: %v)", skillErr)
			}
			if rep.Hub == nil {
				rep.Message += fmt.Sprintf("; the hub imports sessions while it runs (or run `%s history import`)", a.command())
			}
			if err != nil {
				return err
			}
			return a.printHistory(rep)
		},
	}
	enable.Flags().StringArrayVar(&exclude, "exclude", nil, "leave out sessions in this project folder (or glob); repeatable")

	deleteDB := false
	disable := &cobra.Command{
		Use:   "disable [--delete]",
		Short: "Turn session history off (--delete removes what was kept)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := config.SetHistory(a.layout().ConfigFile, func(h *config.HistoryConfig) { h.Enabled = false }); err != nil {
				return err
			}
			a.reloadHub()
			if err := a.removeResumeSkill(); err != nil {
				fmt.Fprintf(os.Stderr, "can't remove the hub-resume skill: %v\n", err)
			}
			msg := "Session history is off; what was kept stays until you delete it (--delete)"
			if deleteDB {
				path := a.layout().HistoryFile()
				for _, p := range []string{path, path + "-wal", path + "-shm"} {
					if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
				msg = "Session history is off, and what was kept is deleted"
			}
			rep, err := a.historyReport()
			if err != nil {
				return err
			}
			rep.Message = msg
			return a.printHistory(rep)
		},
	}
	disable.Flags().BoolVar(&deleteDB, "delete", false, "delete the history database")

	remove := false
	excludeCmd := &cobra.Command{
		Use:   "exclude FOLDER... [--remove]",
		Short: "Leave out sessions in a project folder (or glob), dropping what was kept of them",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := config.SetHistory(a.layout().ConfigFile, func(h *config.HistoryConfig) {
				for _, p := range args {
					p = historyFolder(p)
					if remove {
						h.Exclude = slices.DeleteFunc(h.Exclude, func(e string) bool { return e == p })
					} else if !slices.Contains(h.Exclude, p) {
						h.Exclude = append(h.Exclude, p)
					}
				}
			}); err != nil {
				return err
			}
			a.reloadHub()
			rep, err := a.historyReport()
			if err != nil {
				return err
			}
			rep.Message = "Excluded folders changed; the next import applies them"
			return a.printHistory(rep)
		},
	}
	excludeCmd.Flags().BoolVar(&remove, "remove", false, "stop excluding these folders")

	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Import new and changed sessions now",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(a.layout().ConfigFile)
			if err != nil {
				return err
			}
			if !cfg.History.Enabled {
				return fmt.Errorf("session history is off; turn it on with `%s history enable`", a.command())
			}
			rep, err := a.importHistory(cfg.History)
			if err != nil {
				return err
			}
			return a.printHistory(rep)
		},
	}

	var f history.Filter
	filterFlags := func(c *cobra.Command, def int) {
		c.Flags().StringVar(&f.Agent, "agent", "", "only this agent's sessions ("+history.ClaudeCode+", "+history.Codex+" or "+history.OpenCode+")")
		c.Flags().StringVar(&f.Project, "project", "", "only sessions in a folder whose path contains this")
		c.Flags().IntVar(&f.Limit, "limit", def, "most sessions to show")
	}
	search := &cobra.Command{
		Use:   "search QUERY...",
		Short: "Find sessions by what was said in them",
		Long: "Find sessions by what was said in them. Words match with stemming; \"quotes\" make a\n" +
			"phrase, and OR and word* work as in SQLite full-text search.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := a.historyDB()
			if err != nil {
				return err
			}
			defer d.Close()
			hits, err := d.Search(strings.Join(args, " "), f)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"results": hits}, func(w io.Writer) {
				if len(hits) == 0 {
					fmt.Fprintln(w, "No sessions match.")
				}
				for _, h := range hits {
					printSession(w, h.Session)
					fmt.Fprintf(w, "    %s\n", strings.Join(strings.Fields(h.Snippet), " "))
				}
			})
		},
	}
	filterFlags(search, 20)
	list := &cobra.Command{
		Use:   "list",
		Short: "List the latest sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := a.historyDB()
			if err != nil {
				return err
			}
			defer d.Close()
			sessions, err := d.List(f)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"sessions": sessions}, func(w io.Writer) {
				for _, s := range sessions {
					printSession(w, s)
				}
			})
		},
	}
	filterFlags(list, 50)
	from, limit := 0, 0
	show := &cobra.Command{
		Use:   "show ID [--from N] [--limit N]",
		Short: "Print a session's messages",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := a.historyDB()
			if err != nil {
				return err
			}
			defer d.Close()
			t, err := d.Get(args[0], from, limit)
			if err != nil {
				return err
			}
			return a.print(t, func(w io.Writer) {
				printSession(w, t.Session)
				for _, m := range t.Messages {
					who := m.Role
					if m.Name != "" {
						who += " " + m.Name
					}
					if m.Kind != "text" {
						who += " (" + strings.ReplaceAll(m.Kind, "_", " ") + ")"
					}
					fmt.Fprintf(w, "\n#%d %s:\n%s\n", m.Seq, who, m.Text)
				}
				if t.Next > 0 {
					fmt.Fprintf(w, "\n(more: --from %d)\n", t.Next)
				}
			})
		},
	}
	show.Flags().IntVar(&from, "from", 0, "the message number to start at")
	show.Flags().IntVar(&limit, "limit", 0, "most messages to print (default 200; 0 for the default)")

	cmd.AddCommand(status, enable, disable, excludeCmd, importCmd, search, list, show)
	return cmd
}

// historyFolder is a folder to exclude as written in the config: absolute,
// unless it's a glob or starts with ~/.
func historyFolder(p string) string {
	if p != "/" {
		p = strings.TrimRight(p, "/")
	}
	if strings.HasPrefix(p, "~/") || strings.ContainsAny(p, "*?[") {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func printSession(w io.Writer, s history.Session) {
	fmt.Fprintf(w, "%s  %s  %s\n  %s  (%d messages)\n", time.Unix(s.Ended, 0).Format("2006-01-02 15:04"), s.ID, s.Title, s.Project, s.Count)
}
