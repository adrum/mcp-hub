// An app embedding mcp-hub, as Butler does, for the end-to-end tests: it
// ships the skill folders named in EMBED_SKILL_FOLDERS (colon-separated).
package main

import (
	"os"
	"strings"

	"github.com/adrum/mcp-hub/cli"
)

func main() {
	var folders []string
	if v := os.Getenv("EMBED_SKILL_FOLDERS"); v != "" {
		folders = strings.Split(v, ":")
	}
	cli.Main(cli.Options{Version: "embedded", BuiltinSkillFolders: folders})
}
