// mcp-hub: one shared MCP server for every agent session on this Mac.
package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/adrum/mcp-hub/cli"
)

// version and launchAgentLabel are set at build time (gui/scripts/bundle.sh
// passes the label from BUNDLE_ID in .env): -ldflags "-X main.version=1.2.3
// -X main.launchAgentLabel=com.example.mcp-hub.daemon".
var (
	version          = "0.12.0"
	launchAgentLabel = "local.mcp-hub.daemon"
)

func main() {
	// Linked as "hub" (see `mcp-hub link`), it goes by that name.
	use := ""
	if name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); name == "hub" {
		use = name
	}
	cli.Main(cli.Options{
		Use:              use,
		Version:          version,
		LaunchAgentLabel: launchAgentLabel,
	})
}
