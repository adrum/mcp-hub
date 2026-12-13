package protocol

// The standalone app's names, the defaults when an embedding app doesn't
// give its own (daemon.Options.AppName, cli.Options.AppName and Use).
const (
	// DefaultAppName names the app in messages users see.
	DefaultAppName = "MCP Hub"
	// DefaultCommand is the command users run.
	DefaultCommand = "mcp-hub"
)
