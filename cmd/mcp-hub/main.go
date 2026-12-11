// mcp-hub: one shared MCP server for every agent session on this Mac.
package main

import "github.com/adrum/mcp-hub/cli"

// version and launchAgentLabel are set at build time (gui/scripts/bundle.sh
// passes the label from BUNDLE_ID in .env): -ldflags "-X main.version=1.2.3
// -X main.launchAgentLabel=com.example.mcp-hub.daemon".
var (
	version          = "0.3.2"
	launchAgentLabel = "local.mcp-hub.daemon"
)

func main() {
	cli.Main(cli.Options{
		Version:          version,
		LaunchAgentLabel: launchAgentLabel,
	})
}
