package config

import "github.com/adrum/mcp-hub/protocol"

// AppName names the app in messages ("MCP Hub"; an embedding app sets its
// own through cli.Options.AppName or daemon.Options.AppName).
var AppName = protocol.DefaultAppName
