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
- **Aggregation**: tools are exposed as `<server>_<tool>`, sanitized to `^[a-zA-Z0-9_-]{1,64}$` (long or colliding names get a hashed suffix). Call ids and progress tokens are rewritten per server, so concurrent calls from many sessions never collide. Requests from a server (sampling, elicitation, roots) go to the session whose call is running on it. Server instructions are merged into the hub's `initialize` result.

## Skills

mcp-hub installs Agent Skills the way [npx skills](https://skills.sh) does, in the same places, so the two interoperate: each skill in `~/.agents/skills/<name>` (Codex reads it there), a relative symlink from `~/.claude/skills/<name>` for Claude Code, and its source in `~/.agents/.skill-lock.json`.

```sh
mcp-hub skills add owner/repo --list                    # what's in a source
mcp-hub skills add owner/repo --skill some-skill
mcp-hub skills update                                   # refresh everything installed from a source
mcp-hub skills set some-skill --claude-code off --hub on
mcp-hub skills remove some-skill
```

The hub also serves skills to every agent over MCP (Skills over MCP, SEP-2640, matching Reusser's ai-hub): installed skills, any other skill folders you add (`skills folders add`), and the skills your servers offer, passed through under `skill://<server>.connector/`. Turn any of them off with `skills disable <name>` or `skills disable <server>/<name>`.

## The Mac app

MCP Hub (`mcp-hub-gui`, bundled as `MCP Hub.app` by `gui/scripts/bundle.sh`) is a window with a menu bar icon: Servers (add, edit, turn on or off, restart, remove), Skills (install from a source, update, remove, choose Claude Code and the hub per skill, server skills, skill folders) and Setup (start or stop the hub, keep it running, add it to Claude Code, import Claude Code's servers). It's a thin wrapper over the CLI: it reads `mcp-hub status --watch --json` and runs `mcp-hub --json …` for every action.

## CLI

```
mcp-hub                    the MCP server an agent runs (the shim)
mcp-hub status             hub, servers, sessions (--watch streams snapshots)
mcp-hub servers            list; add, set, remove, enable, disable, restart, show
mcp-hub skills             list; add, update, remove, set, enable, disable, folders add|remove
mcp-hub sessions           connected agent sessions
mcp-hub import             copy Claude Code's user-scope stdio servers into the hub (--dry-run, --force, --include)
mcp-hub agents             how to connect agents; agents add claude-code
mcp-hub start | stop       run the hub in the background, or stop it
mcp-hub install | uninstall  run the hub as a LaunchAgent (com.austindrummond.mcp-hub.daemon)
mcp-hub config             where things live
mcp-hub daemon             run the hub in the foreground
```

Every command takes `--json`. While the hub runs, edits go through it and apply at once; otherwise they go straight to the config file. `import` never edits `~/.claude.json`: it prints the `claude mcp add`/`remove` commands that switch Claude Code over. Servers that can't be shared yet (porthole, glab) are left out unless `--include` names them.

## Config

mcp-hub follows Butler's layout:

| | |
| --- | --- |
| Config | `~/Library/Application Support/mcp-hub/Config/servers.json` |
| Tool cache | `~/Library/Application Support/mcp-hub/Data/cache/` |
| Socket | `~/Library/Application Support/mcp-hub/Run/hub.sock` |
| Log | `~/Library/Logs/mcp-hub/hub.log` |

```json
{"version": 1,
 "servers": [
   {"name": "blender", "command": "uv",
    "args": ["run", "--directory", "/Users/me/blender-mcp", "blender-mcp"],
    "env": {}, "enabled": true, "mode": "shared", "idleTimeoutSecs": 600}],
 "skills": {"folders": ["~/.agents/skills"], "disabled": ["github/review"]}}
```

`cwd` is optional and defaults to your home folder. Only `mode: "shared"` runs in this version. An older `servers.json` at the top of the folder is moved into `Config/`.

Environment overrides (for tests and experiments): `MCP_HUB_HOME` (the whole folder), `MCP_HUB_SOCKET_DIR`, `MCP_HUB_LOG_DIR`, `MCP_HUB_CONFIG`, `MCP_HUB_PRIME_WAIT_SECS` (how long `initialize` waits for uncached servers, default 20).

## Embedding (Butler)

The CLI is a cobra command and the hub a Go package:

```go
import (
	"github.com/austindrummond/mcp-hub/cli"
	"github.com/austindrummond/mcp-hub/config"
	"github.com/austindrummond/mcp-hub/daemon"
)

rootCmd.AddCommand(cli.NewCommand(cli.Options{
	Use:         "mcp-hub",
	Layout:      func() config.Layout { return config.ButlerLayout(butlerRoot) },
	ShimCommand: []string{butlerBin, "mcp-hub"},
	StartHub:    startButlerDaemon, // Butler runs daemon.Run inside its own daemon
}))
go daemon.Run(ctx, daemon.Options{Layout: config.ButlerLayout(butlerRoot), Version: version})
```

`client` talks to a running hub, `protocol` holds the report types, and `skills` is the skills manager.

## Build and test

```sh
go build -o target/release/mcp-hub ./cmd/mcp-hub
go test ./...                                   # end-to-end, against a fake MCP server
cargo build --release -p mcp-hub-gui            # the Mac app (finds mcp-hub beside it)
```

## Roadmap

- `per-session` and `per-project` modes, and per-project tool filtering using the cwd the shim reports.
- Passing servers' resources and prompts through (only skills and tools today).
- http/sse servers through the hub.
- MCP spec 2026-07-28 (stateless requests) alongside today's handshake.
- A signed app bundle with updates.
