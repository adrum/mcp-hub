// mcp-hub: one shared MCP server for every agent session on this Mac.
package main

import "github.com/austindrummond/mcp-hub/cli"

// version is set at release time: -ldflags "-X main.version=1.2.3".
var version = "0.2.0-dev"

func main() {
	cli.Main(cli.Options{
		Version:          version,
		LaunchAgentLabel: "com.austindrummond.mcp-hub.daemon",
	})
}
