// An app embedding mcp-hub, as Butler does, for the end-to-end tests: it
// ships the skill folders named in EMBED_SKILL_FOLDERS (colon-separated)
// and calls itself EMBED_APP_NAME. Its built-in servers are the JSON list
// in EMBED_BUILTINS_FILE, read again each time the hub asks (as Butler's
// installed components change).
package main

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/adrum/mcp-hub/cli"
	"github.com/adrum/mcp-hub/config"
)

func main() {
	var folders []string
	if v := os.Getenv("EMBED_SKILL_FOLDERS"); v != "" {
		folders = strings.Split(v, ":")
	}
	o := cli.Options{Version: "embedded", BuiltinSkillFolders: folders, AppName: os.Getenv("EMBED_APP_NAME")}
	if path := os.Getenv("EMBED_BUILTINS_FILE"); path != "" {
		o.BuiltinsFunc = func() []config.Server {
			var list []config.Server
			if b, err := os.ReadFile(path); err == nil {
				json.Unmarshal(b, &list)
			}
			return list
		}
	}
	// Mounted under another command, as `butler ai` is.
	if parent := os.Getenv("EMBED_PARENT"); parent != "" {
		o.Use = "ai"
		root := &cobra.Command{Use: parent, SilenceUsage: true}
		root.AddCommand(cli.NewCommand(o))
		if root.Execute() != nil {
			os.Exit(1)
		}
		return
	}
	cli.Main(o)
}
