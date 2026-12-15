package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/spf13/cobra"
)

// linkReport is what `link` prints.
type linkReport struct {
	Path    string `json:"path"`
	Target  string `json:"target,omitempty"`
	Linked  bool   `json:"linked"`
	OnPath  bool   `json:"onPath"`
	Message string `json:"message,omitempty"`
}

// linkPath is where the short command goes: ~/.local/bin/hub.
func linkPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin", "hub")
}

func linkState() linkReport {
	r := linkReport{Path: linkPath()}
	if t, err := os.Readlink(r.Path); err == nil {
		r.Target, r.Linked = t, t == executable()
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(dir) == filepath.Dir(r.Path) {
			r.OnPath = true
		}
	}
	return r
}

func (a *app) linkCmd() *cobra.Command {
	remove := false
	cmd := &cobra.Command{
		Use:   "link [--remove]",
		Short: "Add a short `hub` command (~/.local/bin/hub), for `hub claude`, `hub codex`, `hub opencode`",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if runtime.GOOS == "windows" {
				return errors.New("on Windows, put the folder with mcp-hub.exe on PATH and copy it as hub.exe")
			}
			r := linkState()
			switch {
			case remove:
				if r.Target == "" {
					r.Message = "There's no hub link"
					break
				}
				if err := os.Remove(r.Path); err != nil {
					return err
				}
				r = linkState()
				r.Message = "Removed " + r.Path
			case r.Linked:
				r.Message = r.Path + " is already linked"
			default:
				if _, err := os.Lstat(r.Path); err == nil && r.Target == "" {
					return fmt.Errorf("%s exists and isn't a link; move it first", r.Path)
				}
				if err := os.MkdirAll(filepath.Dir(r.Path), 0o755); err != nil {
					return err
				}
				os.Remove(r.Path)
				if err := os.Symlink(executable(), r.Path); err != nil {
					return err
				}
				r = linkState()
				r.Message = "Linked " + r.Path + " to " + r.Target
			}
			return a.print(r, func(w io.Writer) {
				fmt.Fprintln(w, r.Message)
				if r.Linked && !r.OnPath {
					fmt.Fprintf(w, "%s isn't on your PATH; add it to use hub\n", filepath.Dir(r.Path))
				}
			})
		},
	}
	cmd.Flags().BoolVar(&remove, "remove", false, "remove the link")
	return cmd
}
