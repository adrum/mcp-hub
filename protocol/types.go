package protocol

// The control channel's methods. Each takes an object of params and answers
// with the type named beside it.
const (
	MethodStatus   = "status"   // -> Status
	MethodServers  = "servers"  // -> ServersReport
	MethodSessions = "sessions" // -> SessionsReport
	MethodSkills   = "skills"   // -> SkillsReport
	MethodReload   = "reload"   // -> {}
	// MethodSubscribe makes the connection receive NotifyChanged whenever
	// the hub's state changes (sessions, servers, the catalog, the config).
	MethodSubscribe = "subscribe" // -> {}

	// Config edits. The daemon applies them to the config file and reloads
	// it at once; each answers with Edited.
	MethodServerAdd      = "servers/add"           // {server: ServerConfig}
	MethodServerUpdate   = "servers/update"        // {name, patch: ServerPatch}
	MethodServerRemove   = "servers/remove"        // {name}
	MethodServerEnable   = "servers/enable"        // {name, enabled}
	MethodServerRestart  = "servers/restart"       // {name}
	MethodSkillFolderAdd = "skills/folders/add"    // {path}
	MethodSkillFolderDel = "skills/folders/remove" // {path}
	MethodSkillEnable    = "skills/enable"         // {skill, enabled}
	MethodSkillServe     = "skills/serve"          // {skill, enabled}: serve a managed skill
	MethodImport         = "import"                // ImportRequest -> ImportPlan
	MethodServerTools    = "servers/tools"         // {name, refresh} -> ServerTools
	MethodSkillRead      = "skills/read"           // {uri} or {server, name} -> SkillFile
	MethodServerRefresh  = "servers/refresh"       // {names, all} -> ServersRefreshed
	MethodHistoryImport  = "history/import"        // -> HistoryStatus, once an import is done

	NotifyChanged = "notifications/hub/changed"
)

// ToolInfo is one of a server's tools as agents see it.
type ToolInfo struct {
	// Name as agents call it (prefixed unless the server is unprefixed).
	Name string `json:"name"`
	// Tool is the server's own name for it.
	Tool        string `json:"tool"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// ServerTools is one server's tools.
type ServerTools struct {
	Server string     `json:"server"`
	Tools  []ToolInfo `json:"tools"`
	// Cached: from the tool cache (the server wasn't asked).
	Cached bool `json:"cached"`
}

// ServerRefreshed is one server's refresh.
type ServerRefreshed struct {
	Name   string `json:"name"`
	Status string `json:"status"` // refreshed or failed
	Tools  int    `json:"tools"`
	Error  string `json:"error,omitempty"`
}

// ServersRefreshed is a refresh's results.
type ServersRefreshed struct {
	Results []ServerRefreshed `json:"results"`
}

// HTTPStatus is the hub serving MCP over HTTP.
type HTTPStatus struct {
	Serving  bool   `json:"serving"`
	Socket   string `json:"socket,omitempty"`
	Addr     string `json:"addr,omitempty"`
	Public   bool   `json:"public,omitempty"`
	Sessions int    `json:"sessions"`
}

// Status is the hub at a glance.
type Status struct {
	Running   bool   `json:"running"`
	Version   string `json:"version,omitempty"`
	Protocol  int    `json:"protocol,omitempty"`
	PID       int    `json:"pid,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
	Socket    string `json:"socket"`
	Config    string `json:"config"`
	Log       string `json:"log"`
	Sessions  int    `json:"sessions"`
	Servers   int    `json:"servers"`
	Up        int    `json:"up"`
	Tools     int    `json:"tools"`
	Skills    int    `json:"skills"`
	MemoryKiB int64  `json:"memoryKiB"`
	// LaunchAgent: installed, not installed, or unavailable (a test setup,
	// or an app that runs the hub itself).
	LaunchAgent string `json:"launchAgent,omitempty"`
	// HTTP is the hub's MCP over HTTP, when it's serving it.
	HTTP *HTTPStatus `json:"http,omitempty"`
	// History is the session history, when it's on.
	History *HistoryStatus `json:"history,omitempty"`
	// Custom is true when environment overrides point mcp-hub somewhere
	// other than the real, per-user setup (a test or sandbox).
	Custom bool `json:"custom,omitempty"`
}

// HistoryStatus is the hub's session history import.
type HistoryStatus struct {
	Enabled   bool `json:"enabled"`
	Importing bool `json:"importing"`
	// LastImport is when the last import finished (Unix seconds), and
	// Imported how many sessions it brought in or updated.
	LastImport int64  `json:"lastImport,omitempty"`
	Imported   int    `json:"imported"`
	Error      string `json:"error,omitempty"`
}

// ServerConfig is one server as the config file holds it.
type ServerConfig struct {
	Name string `json:"name"`
	// Command starts a local (stdio) server; URL names a remote
	// (Streamable HTTP) one instead, with Headers sent on every request.
	URL             string            `json:"url,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Command         string            `json:"command"`
	Args            []string          `json:"args"`
	Env             map[string]string `json:"env"`
	Cwd             string            `json:"cwd,omitempty"`
	Enabled         bool              `json:"enabled"`
	Mode            string            `json:"mode"`
	IdleTimeoutSecs int               `json:"idleTimeoutSecs,omitempty"`
	// Unprefixed exposes the server's tools and prompts under their own
	// names instead of <server>_<name>. Meant for the app embedding the hub
	// (Butler's own tools); its names win a collision with a prefixed one.
	Unprefixed bool `json:"unprefixed,omitempty"`
	// Builtin marks a server the embedding app supplies (Options.Builtin):
	// it isn't in the config file and can't be edited or removed there.
	Builtin bool `json:"builtin,omitempty"`
	// Bundle names the app a built-in server comes with ("Butler"), so a
	// UI can group them.
	Bundle string `json:"bundle,omitempty"`
}

// ServerPatch changes some of a server's settings; nil fields stay.
type ServerPatch struct {
	URL             *string            `json:"url,omitempty"`
	SetHeader       map[string]string  `json:"setHeader,omitempty"`
	UnsetHeader     []string           `json:"unsetHeader,omitempty"`
	Command         *string            `json:"command,omitempty"`
	Args            *[]string          `json:"args,omitempty"`
	Env             *map[string]string `json:"env,omitempty"`
	SetEnv          map[string]string  `json:"setEnv,omitempty"`
	UnsetEnv        []string           `json:"unsetEnv,omitempty"`
	Cwd             *string            `json:"cwd,omitempty"`
	Enabled         *bool              `json:"enabled,omitempty"`
	IdleTimeoutSecs *int               `json:"idleTimeoutSecs,omitempty"`
	Mode            *string            `json:"mode,omitempty"`
}

// InstanceState is one process of a per-session or per-project server.
type InstanceState struct {
	// Key is "session N" or the project folder.
	Key       string `json:"key"`
	State     string `json:"state"`
	PID       int    `json:"pid,omitempty"`
	MemoryKiB int64  `json:"memoryKiB,omitempty"`
	Sessions  int    `json:"sessions"`
	LastCall  int64  `json:"lastCall,omitempty"`
	LastError string `json:"lastError,omitempty"`
}

// ServerState is one registered server, live.
type ServerState struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	// State: disabled, stopped, starting, running, backoff or failed.
	State string `json:"state"`
	// Remote: a Streamable HTTP server the hub connects to.
	Remote    bool   `json:"remote,omitempty"`
	PID       int    `json:"pid,omitempty"`
	BackoffMs int64  `json:"backoffMs,omitempty"`
	MemoryKiB int64  `json:"memoryKiB,omitempty"`
	Sessions  int    `json:"sessions"`
	InFlight  int    `json:"inFlight"`
	LastCall  int64  `json:"lastCall,omitempty"`
	Restarts  int    `json:"restarts"`
	LastError string `json:"lastError,omitempty"`
	// Tools is nil until the hub has learned the server's tools.
	Tools *int `json:"tools"`
	// Auth, for a remote server that uses OAuth: signed-in or
	// needs-sign-in.
	Auth string `json:"auth,omitempty"`
	// Instances of a per-session or per-project server.
	Instances       []InstanceState `json:"instances,omitempty"`
	Skills          *int            `json:"skills,omitempty"`
	Cached          bool            `json:"cached"`
	IdleTimeoutSecs int             `json:"idleTimeoutSecs"`
	// Builtin: supplied by the app embedding the hub, not the config file.
	Builtin bool `json:"builtin,omitempty"`
	// Unprefixed: its tools keep their own names.
	Unprefixed bool `json:"unprefixed,omitempty"`
	// Bundle: the app a built-in server comes with.
	Bundle string `json:"bundle,omitempty"`
}

// Skipped is a config entry the hub won't run, and why.
type Skipped struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ServersReport lists every registered server.
type ServersReport struct {
	HubRunning bool          `json:"hubRunning"`
	Servers    []ServerState `json:"servers"`
	Skipped    []Skipped     `json:"skipped"`
	// OfferXcodeTools: suggest `servers add xcode -- xcrun mcpbridge`.
	OfferXcodeTools bool `json:"offerXcodeTools,omitempty"`
}

// SessionInfo is one connected agent session.
type SessionInfo struct {
	ID          int64  `json:"id"`
	ConnectedAt int64  `json:"connectedAt"`
	Cwd         string `json:"cwd,omitempty"`
	PID         int    `json:"pid,omitempty"`
	PPID        int    `json:"ppid,omitempty"`
	Client      string `json:"client,omitempty"`
}

// SessionsReport lists the connected sessions.
type SessionsReport struct {
	Sessions []SessionInfo `json:"sessions"`
}

// SkillInfo is one skill the hub serves or knows about.
type SkillInfo struct {
	// URI as agents see it (skill://name/SKILL.md, or
	// skill://slug.connector/... for a server's).
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Source: "folder" or "server".
	Source string `json:"source"`
	// Folder holds a local skill's folder; Server the server serving it.
	Folder  string `json:"folder,omitempty"`
	Server  string `json:"server,omitempty"`
	Files   int    `json:"files,omitempty"`
	Enabled bool   `json:"enabled"`
	// Builtin: from a skill folder the embedding app ships (kind "app").
	Builtin bool   `json:"builtin,omitempty"`
	Kind    string `json:"kind,omitempty"`
	// ID is what `skills enable/disable` takes: the name for a local skill,
	// server/name for a server's.
	ID string `json:"id"`
}

// SkillFolder is one configured folder of skills.
type SkillFolder struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Skills int    `json:"skills"`
	// Builtin: the embedding app ships it; it can't be removed.
	Builtin bool `json:"builtin,omitempty"`
}

// SkillsReport lists skill folders and every skill.
type SkillsReport struct {
	Folders []SkillFolder `json:"folders"`
	Skills  []SkillInfo   `json:"skills"`
	// Installed are the skills in the agents' skill folders.
	Installed []InstalledSkill `json:"installed"`
	// Store is where MCP Hub keeps the skills it manages.
	Store string `json:"store,omitempty"`
	// StoreKind is "hub" (MCP Hub's store) or "npx" (~/.agents/skills).
	StoreKind string `json:"storeKind,omitempty"`
}

// Edited is a config edit's result.
type Edited struct {
	Message string `json:"message"`
}

// ImportRequest asks to copy an agent config's stdio servers into the hub.
type ImportRequest struct {
	// From is the agent config (default ~/.claude.json).
	From   string `json:"from,omitempty"`
	DryRun bool   `json:"dryRun,omitempty"`
	Force  bool   `json:"force,omitempty"`
	// Include is ignored: no server is left out any more.
	Include []string `json:"include,omitempty"`
}

// ImportItem is one server an import considered.
type ImportItem struct {
	Name string `json:"name"`
	// Action: add, unchanged, replace, conflict, remote or skipped.
	Action  string   `json:"action"`
	Command string   `json:"command,omitempty"`
	EnvKeys []string `json:"envKeys,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

// ImportPlan is what an import did (or would do), and the commands that
// switch the agent over to the hub.
type ImportPlan struct {
	From     string       `json:"from"`
	Config   string       `json:"config"`
	DryRun   bool         `json:"dryRun"`
	Items    []ImportItem `json:"items"`
	Commands []string     `json:"commands"`
	Added    int          `json:"added"`
}

// Snapshot is everything a UI shows, in one value: what `status --watch
// --json` prints a line of whenever something changes.
type Snapshot struct {
	Status  Status        `json:"status"`
	Servers ServersReport `json:"servers"`
	Skills  SkillsReport  `json:"skills"`
}

// AgentInfo is one agent mcp-hub can be added to.
type AgentInfo struct {
	Name string `json:"name"`
	// Installed: the agent's CLI was found.
	Installed bool `json:"installed"`
	// Configured: the agent has the hub as a server (nil when unknown).
	Configured *bool  `json:"configured,omitempty"`
	Path       string `json:"path,omitempty"`
	// InheritsFrom are other agents whose servers this one loads as well as
	// its own (Grok Build loads Claude Code's and Cursor's), and HubVia
	// those among them that have the hub: it's already here through them,
	// so adding it again only makes a second entry of the same name.
	InheritsFrom []string `json:"inheritsFrom,omitempty"`
	HubVia       []string `json:"hubVia,omitempty"`
}

// AgentsReport says how to connect agents to the hub.
type AgentsReport struct {
	// Command is the shim's command line, for any stdio MCP client.
	Command []string    `json:"command"`
	Agents  []AgentInfo `json:"agents"`
}

// InstalledSkill is a skill installed in the agents' skill folders (the
// layout npx skills uses), as `skills installed` reports it.
// SkillFile is one skill's SKILL.md and the files beside it.
type SkillFile struct {
	Name string `json:"name"`
	// Path is the skill's folder (for one on this machine).
	Path string `json:"path,omitempty"`
	// Server serves it, and URI is how agents read it, for a skill the hub
	// serves.
	Server  string `json:"server,omitempty"`
	URI     string `json:"uri,omitempty"`
	Content string `json:"content"`
	// Files are the other files in the folder, relative to it.
	Files     []string `json:"files"`
	Truncated bool     `json:"truncated,omitempty"`
}

type InstalledSkill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Agents that get it: claude-code (in ~/.claude/skills), agents (in
	// ~/.agents/skills, for Codex and npx skills) and hub (served over MCP).
	Agents []string `json:"agents"`
	// Managed: its files live in this hub's store and agents get symlinks,
	// which `skills set` turns on and off per agent.
	Managed bool `json:"managed"`
	// Linkable: an app's skill (Xcode's) that isn't managed, yet `skills
	// set` links and serves it the same way.
	Linkable bool `json:"linkable,omitempty"`
	// Store is "this" for a managed skill, "other" for one whose links lead
	// into another MCP Hub's store (Path is where): `skills manage` moves
	// it into this one and relinks.
	Store string `json:"store,omitempty"`
	// Claude and AgentsLink say what's in ~/.claude/skills and
	// ~/.agents/skills for it: "link", "folder" or "".
	Claude     string `json:"claude"`
	AgentsLink string `json:"agentsFolder"`
	// ClaudeTarget and AgentsTarget are where a link points (with ~), when
	// it's a link.
	ClaudeTarget string `json:"claudeTarget,omitempty"`
	AgentsTarget string `json:"agentsTarget,omitempty"`
	// Hub: the hub serves it over MCP.
	Hub bool `json:"hub"`
	// Copies is set when ~/.claude/skills and ~/.agents/skills each hold
	// their own, different copy: someone has to choose one before MCP Hub
	// can manage it.
	Copies *SkillCopies `json:"copies,omitempty"`
	// Kind: "source" (installed from a source, updatable), "app" (a link to
	// an app's bundled skill, or one Xcode ships) or "local" (put there by
	// hand).
	Kind       string `json:"kind"`
	Source     string `json:"source,omitempty"`
	SourceType string `json:"sourceType,omitempty"`
	Commit     string `json:"commit,omitempty"`
	// Version is what the skill's SKILL.md declares (version or
	// metadata.version), if anything; most skills have none.
	Version   string `json:"version,omitempty"`
	Path      string `json:"path"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// SkillCopies describes a skill's two copies.
type SkillCopies struct {
	// ClaudeModified and AgentsModified are when each copy last changed
	// (RFC 3339).
	ClaudeModified string `json:"claudeModified"`
	AgentsModified string `json:"agentsModified"`
	// Newer is "claude" or "agents".
	Newer string `json:"newer"`
}

// FoundSkill is a skill in a source, before it's installed.
type FoundSkill struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Path        string   `json:"path"`
	Scripts     []string `json:"scripts,omitempty"`
	Installed   bool     `json:"installed"`
}

// SkillResult is what happened to one skill in an add, update, check or
// remove.
type SkillResult struct {
	Name string `json:"name"`
	// Status: installed, updated, unchanged, available (check found an
	// update), removed or failed.
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// From and To are the installed commit and the source's (for a git
	// source), when a check or update compared them.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// SkillsAdded is an add's (or a preview's) outcome.
type SkillsAdded struct {
	Source  string        `json:"source"`
	Found   []FoundSkill  `json:"found"`
	Results []SkillResult `json:"results"`
	Agents  []string      `json:"agents,omitempty"`
}

// RegistrySkill is a skill found on skills.sh.
type RegistrySkill struct {
	// ID is skills.sh's id: {source}/{skill}.
	ID      string `json:"id"`
	Name    string `json:"name"`
	SkillID string `json:"skillId"`
	// Source is what `skills add` takes: owner/repo or a domain.
	Source   string `json:"source"`
	Installs int64  `json:"installs"`
	URL      string `json:"url"`
	// Match: exact (every word matched) or partial.
	Match     string `json:"match"`
	Installed bool   `json:"installed"`
}

// SkillsFound is a skills.sh search's results.
type SkillsFound struct {
	Query  string          `json:"query"`
	Skills []RegistrySkill `json:"skills"`
}

// SkillAudit is one partner's security audit of a skill on skills.sh.
type SkillAudit struct {
	Provider   string   `json:"provider"`
	Status     string   `json:"status"` // pass, warn or fail
	RiskLevel  string   `json:"riskLevel,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	AuditedAt  string   `json:"auditedAt,omitempty"`
	Categories []string `json:"categories,omitempty"`
}

// SkillAudits is every audit of one skill (none yet when it's new).
type SkillAudits struct {
	ID     string       `json:"id"`
	Audits []SkillAudit `json:"audits"`
}

// AgentServer is one MCP server in an agent's own config (Claude Code's,
// Codex's).
type AgentServer struct {
	Name string `json:"name"`
	// Transport: stdio, http or sse.
	Transport string            `json:"transport"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Enabled   bool              `json:"enabled"`
	Scope     string            `json:"scope,omitempty"`
	// IsHub: this entry is MCP Hub itself.
	IsHub bool `json:"isHub,omitempty"`
	// InHub: the hub has a server by this name; SameAsHub: one that starts
	// the same process (so the agent's copy is redundant).
	InHub     bool `json:"inHub,omitempty"`
	SameAsHub bool `json:"sameAsHub,omitempty"`
	// Shareable is false for servers that can't be moved to the hub yet
	// (remote ones, or ones with per-session state like porthole); Why says
	// why.
	Shareable bool   `json:"shareable"`
	Why       string `json:"why,omitempty"`
	// Caution is worth knowing before moving it (a remote server that
	// needs an OAuth login won't work through the hub yet).
	Caution string `json:"caution,omitempty"`
	// Mode is how the hub would run it: per-session or per-project for a
	// server that can't serve every session from one process.
	Mode string `json:"mode,omitempty"`
}

// AgentServers is one agent's MCP servers.
type AgentServers struct {
	Agent     string        `json:"agent"`
	Name      string        `json:"name"`
	Installed bool          `json:"installed"`
	Config    string        `json:"config"`
	Servers   []AgentServer `json:"servers"`
	// HubAdded: the agent has MCP Hub as a server.
	HubAdded bool `json:"hubAdded"`
	// Error says why its servers couldn't be read (the others still are).
	Error string `json:"error,omitempty"`
}
