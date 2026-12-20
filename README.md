# mcp-hub

One MCP server per user instead of one copy of every MCP server per agent session, and one place to manage your MCP servers and Agent Skills.

Every Claude Code session normally starts its own copy of every user-level stdio MCP server. With dozens of sessions open, that's hundreds of processes and many gigabytes. With mcp-hub, agents register one server, `mcp-hub`. Each session runs a small shim that connects to a single long-running hub. The hub starts each real server once, when it's first needed, and shares it across all sessions.

## How it works

```
session ──stdio──▶ mcp-hub (shim) ─┐
session ──stdio──▶ mcp-hub (shim) ─┼──▶ Run/hub.sock ◀── mcp-hub daemon ──stdio──▶ real servers
mcp-hub CLI, the Mac app, Butler ──┘                                     (one process each, shared)
```

- **Shim** (`mcp-hub` with no arguments): relays stdio to the hub over a Unix socket (newline-delimited JSON-RPC). If no hub answers, it starts one (through launchd when installed, otherwise in the background, exiting after 15 idle minutes). If the hub restarts, the shim reconnects, replays `initialize`, and fails calls that were in flight.
- **Supervisor**: each server runs as a child over stdio. The hub runs the MCP handshake once per start, restarts crashed servers with exponential backoff (0.5 s doubling to 30 s; after 6 crashes in a row a server waits for the next call), and stops a server after its idle timeout (default 10 min). Each child leads its own process group, so stopping it also stops what `npx` or `uv run` started.
- **Tool cache**: each server's tools, skills, serverInfo and instructions are cached, keyed by a fingerprint of command, args, env, cwd and the binary's path and mtime. `tools/list` is answered from the cache without starting anything.
- **Aggregation**: tools are exposed as `<server>_<tool>`, sanitized to `^[a-zA-Z0-9_-]{1,64}$` (long or colliding names get a hashed suffix); prompts are named the same way, and resource URIs keep their servers' names (a read goes to the server that listed the URI, or whose template or scheme matches). Call ids and progress tokens are rewritten per server, so concurrent calls from many sessions never collide. Requests from a server (sampling, elicitation, roots) go to the session whose call is running on it. Server instructions are merged into the hub's `initialize` result.
- **Modes**: a server runs `shared` (one process for every session, the default), `per-session` (one per agent session) or `per-project` (one per working folder, answering `roots/list` with it). Shared servers get `_meta["io.mcp-hub/session"]` = `{id, cwd}` on every request, so a server that reads it can keep per-session state and still run once.
- **Remote servers**: Streamable HTTP servers run through the hub too, with API-key headers or an OAuth sign-in (`servers login`), kept in the Keychain and renewed as needed.

## Over HTTP

Off by default. `http enable` serves the hub to MCP clients over Streamable HTTP on a unix socket beside the hub's (`Run/http.sock`, or the embedding app's `daemon.Options.HTTPSocket`), a TCP port (`--port N` for 127.0.0.1:N, or `--addr`, which must be loopback unless `--public`; `daemon.Options.HTTPAddr` when embedded), or both; `--socket=false` serves over TCP only. Every request needs a bearer token: `http token` prints the default one (`--rotate` replaces it), and `http token add|remove NAME` gives a separate one to, say, a VM; the log records which token opened each session. Tokens are in `Config/http-tokens.json` (0600). Each HTTP session is a hub session, with its project folder from the `Mcp-Project-Dir` header or `?cwd=`. Anyone with a token can use every tool the hub serves.

## Session history

Off by default. `history enable` keeps a searchable copy of Claude Code (`~/.claude/projects`), Codex (`~/.codex/sessions`) and OpenCode (`~/.local/share/opencode/opencode.db`, read only) sessions in `Data/history.db` (SQLite with full-text search, 0600). The hub imports new and changed sessions when history is turned on, when it starts, and every 5 minutes. While history is on, every agent gets tools from the hub itself: `history_search` (full-text, by agent, project or folder), `history_list`, `history_resume` (a session condensed to continue it in this conversation) and `history_get` (a session's messages, a page at a time). Messages are kept as typed; tool calls and their results are shortened, and thinking isn't kept. `history exclude FOLDER` leaves a project out and drops what was kept of it; `history disable --delete` turns it off and deletes the database. The agents' own transcripts are never changed.

### `/hub-resume` in every agent

Turning history on also installs a `hub-resume` skill (linked into `~/.claude/skills` and `~/.agents/skills`) and an OpenCode command. In any agent, `/hub-resume` (`$hub-resume` in Codex) lists this folder's sessions from Claude Code, Codex and OpenCode, each marked with its agent; pick one and it's loaded into the current conversation with `history_resume`. `/hub-resume sitemap` searches instead. Nothing is written into the agents' own session stores: the session you continue in is recorded as usual, so it can be loaded back the other way later. Turning history off removes the skill and the command.

### Switching agents: `hub claude`, `hub codex`, `hub opencode`

`mcp-hub link` adds a short `hub` command (`~/.local/bin/hub`). `hub claude`, `hub codex` and `hub opencode` start that agent, passing on any other arguments, and resume a session from any of the three:

```
hub codex -c              the latest session in this folder, whichever agent it was in
hub claude -r             pick from this folder's sessions (--all for every folder)
hub opencode -r sitemap   search them; one match resumes it
hub claude -r ID          a session by id
```

A session from the same agent resumes the agent's own way (`claude --resume`, `codex resume`, `opencode --session`), in the session's folder. A session from another agent starts a new session with the conversation so far as its first prompt: the first request (or the latest summary of earlier parts), then as much of the end as fits in about 60,000 characters, with tool calls shortened. The agent can read the rest with `history_get`. `--print-prompt` prints that prompt instead.

## Protocol

The hub speaks MCP 2025-11-25 and earlier with an `initialize` handshake, and 2026-07-28 (stateless, `server/discover`, `subscriptions/listen`, multi round-trip requests) to agents and servers alike, bridging between them: a server on either version works for an agent on either. It passes through resources (with subscriptions), prompts, completions, MCP Apps (`ui://` resources, app-only tools hidden from clients that don't render apps), Tasks (2025-11-25, and the 2026 `io.modelcontextprotocol/tasks` extension between parties that both speak it) and Skills over MCP.

## Skills

mcp-hub installs Agent Skills the way [npx skills](https://skills.sh) does and records them in the same lock file, `~/.agents/.skill-lock.json`. By default it keeps the skills it manages in its own store and links each one into `~/.agents/skills` (Codex reads it there) and `~/.claude/skills` (Claude Code), so each agent can be turned on or off per skill. `skills store npx` keeps them in `~/.agents/skills` itself, linked from `~/.claude/skills`, as npx skills does, so the two tools share the same copies.

```sh
mcp-hub skills add owner/repo --list                    # what's in a source
mcp-hub skills add owner/repo --skill some-skill
mcp-hub skills update                                   # refresh everything installed from a source
mcp-hub skills set some-skill --claude-code off --hub on
mcp-hub skills show some-skill                          # its SKILL.md and files
mcp-hub skills store npx                                # or hub: where installed skills live
mcp-hub skills remove some-skill
mcp-hub skills export some-skill -o ~/Downloads          # some-skill.skill, to share
```

The skills Apple ships with Xcode 27 are listed too, as `app` skills. They're off until you turn them on with `skills set` (Claude Code, agents, hub). mcp-hub keeps a copy and refreshes it when Xcode changes, so the links survive updates.

The hub also serves skills to every agent over MCP (Skills over MCP, SEP-2640, matching Reusser's ai-hub): installed skills, any other skill folders you add (`skills folders add`), and the skills your servers offer, passed through under `skill://<server>.connector/`. Turn any of them off with `skills disable <name>` or `skills disable <server>/<name>`.

## The Mac app

MCP Hub (`mcp-hub-gui`, bundled as `MCP Hub.app` by `gui/scripts/bundle.sh`) is a window with a menu bar icon:

- **Servers**: add (local or remote), edit, choose how each runs (shared, per session, per project), sign in, turn on or off, restart, move to an agent, remove.
- **Skills**: browse skills.sh, install from a source, update, read a skill's SKILL.md, remove, choose Claude Code, agents and the hub per skill.
- **Settings**: Dock and menu bar, where installed skills live, start at login, keep the hub running; and each agent's own MCP servers (Claude Code, Codex, Claude Desktop, Grok Build, VS Code, OpenCode, Grok Build CLI): add, edit, remove, move to the hub.

It's a thin wrapper over the CLI: it reads `mcp-hub status --watch --json` and runs `mcp-hub --json …` for every action.

## CLI

```
mcp-hub                    the MCP server an agent runs (the shim)
mcp-hub status             hub, servers, sessions (--watch streams snapshots)
mcp-hub servers            list; add, set (--mode, --url, --header), remove, enable, disable, restart, show
mcp-hub servers move NAME --to AGENT [--keep]   run a hub server in an agent instead
mcp-hub servers login|logout NAME               sign the hub in to (or out of) a remote server
mcp-hub skills             list; add, update, check, remove, set, show, export, store, manage, folders add|remove
mcp-hub sessions           connected agent sessions
mcp-hub import             copy Claude Code's user-scope stdio servers into the hub (--dry-run, --force)
mcp-hub agents             how to connect agents; agents add|remove AGENT
mcp-hub agents servers     each agent's own servers; add, set, remove, move (to the hub)
mcp-hub start | stop       run the hub in the background, or stop it
mcp-hub install | uninstall  run the hub as a LaunchAgent (<BUNDLE_ID>.daemon)
mcp-hub config             where things live; config client-metadata URL prints the OAuth client document
mcp-hub daemon             run the hub in the foreground (--take-over replaces a running hub)
mcp-hub http               serve the hub over Streamable HTTP too: http enable [--port N] [--socket=false] [--public], disable, token
mcp-hub history            searchable session history: history enable|disable [--delete], exclude, import, search, list, show
mcp-hub claude|codex|opencode   start an agent, or resume any agent's session in it (-r [ID|WORDS], -c, --all)
mcp-hub link               add the short `hub` command (~/.local/bin/hub); --remove takes it away
```

`AGENT` is `claude-code`, `codex`, `claude-desktop`, `cursor`, `vscode`, `opencode` or `grok`. `cursor` is the Grok Build app, Cursor's new name (`grok-app` works too); `grok` is the Grok Build terminal tool (`grok-build` works too), whose servers are in `~/.grok/config.toml`. Grok Build also loads Claude Code's and Cursor's servers, so `agents --json` lists them in `inheritsFrom` and, when one has the hub, in `hubVia`: Grok already has it, and adding it again only makes a second entry of the same name. Claude Code, Codex and Grok Build's terminal tool are changed through their own CLIs; Claude Desktop, Grok Build, VS Code and OpenCode (`~/.config/opencode/opencode.json`, under `mcp`) through their JSON config files (only the servers, keeping everything else; a VS Code file with comments isn't rewritten). Each agent's config is backed up first, in `Data/backups/`.

Every command takes `--json`. While the hub runs, edits go through it and apply at once; otherwise they go straight to the config file. `import` never edits `~/.claude.json`: it prints the `claude mcp add`/`remove` commands that switch Claude Code over; porthole comes in per session and glab per project.

## Config

mcp-hub follows Butler's layout:

| | |
| --- | --- |
| Config | `~/Library/Application Support/mcp-hub/Config/servers.json` |
| Tool cache | `~/Library/Application Support/mcp-hub/Data/cache/` |
| Session history | `~/Library/Application Support/mcp-hub/Data/history.db` (when on) |
| Socket | `~/Library/Application Support/mcp-hub/Run/hub.sock` |
| Log | `~/Library/Logs/mcp-hub/hub.log` |

```json
{"version": 1,
 "servers": [
   {"name": "blender", "command": "uv",
    "args": ["run", "--directory", "/Users/me/blender-mcp", "blender-mcp"],
    "env": {}, "enabled": true, "mode": "shared", "idleTimeoutSecs": 600},
   {"name": "linear", "url": "https://mcp.linear.app/mcp", "headers": {}}],
 "skills": {"folders": ["~/.agents/skills"], "disabled": ["github/review"],
            "served": ["review-pr"], "store": "npx"},
 "history": {"enabled": true, "exclude": ["~/clients/secret"]}}
```

`cwd` is optional and defaults to your home folder (for per-project servers, the project folder). `mode` is `shared`, `per-session` or `per-project`. An older `servers.json` at the top of the folder is moved into `Config/`. OAuth sign-ins are in the Keychain (service "MCP Hub OAuth"), not in this file.

Environment overrides (for tests and experiments): `MCP_HUB_HOME` (the whole folder), `MCP_HUB_SOCKET_DIR`, `MCP_HUB_LOG_DIR`, `MCP_HUB_CONFIG`, `MCP_HUB_PRIME_WAIT_SECS` (how long `initialize` waits for uncached servers, default 20), `MCP_HUB_TOKEN_STORE=file` (sign-ins in files, not the Keychain), `MCP_HUB_OAUTH_CLIENT_URL` (where MCP Hub's OAuth client ID metadata document is served; without it MCP Hub registers itself with each authorization server).

## Embedding (Butler)

The CLI is a cobra command and the hub a Go package:

```go
import (
	"github.com/adrum/mcp-hub/cli"
	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/daemon"
)

layout := config.Layout{
	ConfigFile: filepath.Join(appRoot, "Config", "mcp-servers.json"),
	CacheDir:   filepath.Join(appRoot, "Data", "mcp-hub", "cache"),
	SkillsDir:  filepath.Join(appRoot, "Data", "mcp-hub", "skills"),
	Socket:     filepath.Join(appRoot, "Run", "mcp-hub.sock"),
	LogFile:    filepath.Join(logsDir, "mcp-hub.log"),
}
rootCmd.AddCommand(cli.NewCommand(cli.Options{
	Use:         "mcp",
	AppName:     "My App",
	Layout:      func() config.Layout { return layout },
	ShimCommand: []string{appBin, "mcp"},
	StartHub:    startAppDaemon, // the app runs daemon.Run inside its own daemon
}))
go daemon.Run(ctx, daemon.Options{Layout: layout, Version: version, AppName: "My App", Command: "myapp mcp"})
```

`client` talks to a running hub, `protocol` holds the report types, `skills` is the skills manager, `agents` reads and changes agents' MCP servers, and `oauth` signs in to remote servers. `cli.Options` and `daemon.Options` take `Tokens` (where sign-ins are kept) and `OAuthClientURL`.

## Build and test

Build and release settings (bundle ID, signing identity, notarization, update feed and hosting) come from a `.env` file at the top of the repository, which git ignores; copy `.env.example` and fill it in. CI sets the same names as secret variables. Without one, builds use the bundle ID `local.mcp-hub` and the first Developer ID in the keychain.

```sh
go build -o target/release/mcp-hub ./cmd/mcp-hub
go test ./...                                   # end-to-end, against a fake MCP server
cargo build --release -p mcp-hub-gui            # the Mac app (finds mcp-hub beside it)
gui/scripts/bundle.sh --install                 # MCP Hub.app, signed, into /Applications
gui/scripts/make-dmg.sh                         # the branded DMG
```

## Roadmap

- A notarized release with updates (Sparkle), like Porthole's.
