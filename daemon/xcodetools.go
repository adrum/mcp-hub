package daemon

import (
	"os"
	"strings"

	"github.com/adrum/mcp-hub/protocol"
)

// offerXcodeTools says whether to suggest adding `xcrun mcpbridge`, Xcode's
// tools as an MCP server: the selected Xcode has it, and no server runs it or
// has taken the name "xcode".
//
// The path goes through the link `xcode-select` keeps: running xcrun on a Mac
// without developer tools asks to install them. MCP_HUB_XCODE_MCPBRIDGE names
// another file to look for (tests).
func offerXcodeTools(servers []protocol.ServerState) bool {
	bridge := os.Getenv("MCP_HUB_XCODE_MCPBRIDGE")
	if bridge == "" {
		bridge = "/var/db/xcode_select_link/usr/bin/mcpbridge"
	}
	if _, err := os.Stat(bridge); err != nil {
		return false
	}
	for _, s := range servers {
		if s.Name == "xcode" || strings.Contains(s.Command, "mcpbridge") {
			return false
		}
	}
	return true
}
