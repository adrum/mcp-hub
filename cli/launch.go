package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/history"
)

// launcher is how to start an agent, resume one of its sessions, and give
// it a first prompt.
type launcher struct {
	command, agent string
	resume         func(id string) []string
	prompt         func(text string) []string
}

var launchers = []launcher{
	{"claude", history.ClaudeCode, func(id string) []string { return []string{"--resume", id} }, func(p string) []string { return []string{p} }},
	{"codex", history.Codex, func(id string) []string { return []string{"resume", id} }, func(p string) []string { return []string{p} }},
	{"opencode", history.OpenCode, func(id string) []string { return []string{"--session", id} }, func(p string) []string { return []string{"--prompt", p} }},
}

// handoffBudget is how much of an earlier session a handoff prompt carries.
const handoffBudget = 60_000

// launchFlags are the launcher's own flags; everything else goes to the agent.
type launchFlags struct {
	resume    bool
	query     string
	continue_ bool
	all       bool
	print     bool
	rest      []string
}

func parseLaunch(args []string) (launchFlags, error) {
	var f launchFlags
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			f.rest = append(f.rest, args[i+1:]...)
			return f, nil
		case a == "-r" || a == "--resume":
			f.resume = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				f.query = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--resume="):
			f.resume, f.query = true, strings.TrimPrefix(a, "--resume=")
		case a == "-c" || a == "--continue":
			f.continue_ = true
		case a == "--all":
			f.all = true
		case a == "--print-prompt":
			f.print = true
		default:
			f.rest = append(f.rest, a)
		}
	}
	if f.resume && f.continue_ {
		return f, errors.New("give --resume or --continue, not both")
	}
	return f, nil
}

func (a *app) launchCmds() []*cobra.Command {
	var out []*cobra.Command
	for _, l := range launchers {
		title := history.AgentTitles[l.agent]
		out = append(out, &cobra.Command{
			Use:   l.command + " [-r [ID|WORDS]] [-c] [--all] [AGENT ARGS...]",
			Short: "Start " + title + ", or resume any agent's session in it",
			Long: "Start " + title + " (" + l.command + "), passing on any other arguments.\n\n" +
				"  -r, --resume [ID|WORDS]  pick a session from this folder, from Claude Code, Codex or\n" +
				"                           OpenCode (WORDS search them; --all looks in every folder)\n" +
				"  -c, --continue           the latest session in this folder, from any agent\n" +
				"  --print-prompt           print the handoff prompt instead of starting the agent\n\n" +
				"A session from " + title + " resumes as " + title + " does it. A session from another agent\n" +
				"starts a new " + title + " session with the earlier conversation as its first prompt.\n" +
				"Resuming needs session history (`history enable`).",
			DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				for _, x := range args {
					if x == "-h" || x == "--help" {
						return cmd.Help()
					}
				}
				f, err := parseLaunch(args)
				if err != nil {
					return err
				}
				return a.launch(l, f)
			},
		})
	}
	return out
}

func (a *app) launch(l launcher, f launchFlags) error {
	argv := f.rest
	dir := ""
	if f.resume || f.continue_ {
		t, err := a.pickSession(f)
		if err != nil {
			return err
		}
		if t == nil {
			return nil
		}
		if _, err := os.Stat(t.Project); err == nil {
			dir = t.Project
		}
		if t.Agent == l.agent {
			fmt.Fprintf(os.Stderr, "Resuming %q in %s\n", t.Title, history.AgentTitles[l.agent])
			argv = append(l.resume(t.Session.Session), argv...)
		} else {
			prompt := history.Handoff(t, handoffBudget, a.hubServesHistory())
			if f.print {
				fmt.Fprint(a.out, prompt)
				return nil
			}
			fmt.Fprintf(os.Stderr, "Handing %s's %q to %s\n", history.AgentTitles[t.Agent], t.Title, history.AgentTitles[l.agent])
			argv = append(argv, l.prompt(prompt)...)
		}
	}
	bin, err := exec.LookPath(l.command)
	if err != nil {
		return fmt.Errorf("%s isn't installed (no %s on PATH)", history.AgentTitles[l.agent], l.command)
	}
	if dir != "" {
		if err := os.Chdir(dir); err != nil {
			return err
		}
	}
	return execAgent(bin, append([]string{l.command}, argv...))
}

// hubServesHistory says whether agents get the history tools (history is on).
func (a *app) hubServesHistory() bool {
	cfg, err := config.Load(a.layout().ConfigFile)
	return err == nil && cfg.History.Enabled
}

// pickSession finds the session to resume: by id, the latest here, or one
// picked from a list. nil means the person backed out.
func (a *app) pickSession(f launchFlags) (*history.Transcript, error) {
	cfg, err := config.Load(a.layout().ConfigFile)
	if err != nil {
		return nil, err
	}
	if !cfg.History.Enabled {
		return nil, fmt.Errorf("resuming across agents uses session history, which is off; turn it on with `%s history enable`", a.command())
	}
	// Bring in what happened since the hub's last import.
	if _, err := a.importHistory(cfg.History); err != nil {
		fmt.Fprintf(os.Stderr, "can't import new sessions: %v\n", err)
	}
	d, err := a.historyDB()
	if err != nil {
		return nil, err
	}
	defer d.Close()
	get := func(id string) (*history.Transcript, error) { return d.Get(id, 0, 1<<30) }
	filter := history.Filter{Limit: 30}
	if !f.all {
		if wd, err := os.Getwd(); err == nil {
			filter.Under = wd
		}
	}
	if f.query != "" {
		if t, err := get(f.query); err == nil {
			return t, nil
		}
	}
	var choices []history.Session
	switch {
	case f.query != "":
		hits, err := d.Search(f.query, filter)
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			choices = append(choices, h.Session)
		}
	default:
		if f.continue_ {
			filter.Limit = 1
		}
		if choices, err = d.List(filter); err != nil {
			return nil, err
		}
	}
	if len(choices) == 0 {
		where := "in this folder"
		if f.all {
			where = "anywhere"
		}
		if f.query != "" {
			return nil, fmt.Errorf("no session %s matches %q (--all looks in every folder)", where, f.query)
		}
		return nil, fmt.Errorf("no sessions %s yet (--all looks in every folder)", where)
	}
	if f.continue_ || len(choices) == 1 && f.query != "" {
		return get(choices[0].ID)
	}
	n, err := choose(choices, f.all)
	if err != nil || n < 0 {
		return nil, err
	}
	return get(choices[n].ID)
}

// choose lists sessions on stderr and reads a number (Enter for the first).
func choose(list []history.Session, showDir bool) (int, error) {
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return -1, errors.New("pick a session with --resume ID (there's no terminal to ask in)")
	}
	w := os.Stderr
	for i, s := range list {
		title := s.Title
		if len([]rune(title)) > 70 {
			title = string([]rune(title)[:69]) + "…"
		}
		fmt.Fprintf(w, "%3d  %-11s  %-12s  %s\n", i+1, sessionAge(s.Ended), history.AgentTitles[s.Agent], title)
		if showDir {
			fmt.Fprintf(w, "     %s\n", s.Project)
		}
	}
	fmt.Fprint(w, "Resume which? [1] ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return -1, nil
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(line)
	if err != nil || n < 1 || n > len(list) {
		return -1, fmt.Errorf("%q isn't one of 1–%d", line, len(list))
	}
	return n - 1, nil
}

func sessionAge(unix int64) string {
	d := time.Since(time.Unix(unix, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
	return time.Unix(unix, 0).Format("2006-01-02")
}
