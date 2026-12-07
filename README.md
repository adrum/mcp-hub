# mcp-hub

One MCP server per user instead of one copy of every MCP server per agent session.

Every Claude Code session normally starts its own copy of every user-level stdio MCP server. With dozens of sessions open, that's hundreds of processes and many gigabytes. With mcp-hub, Claude Code registers one server, `mcp-hub`. Each session runs a small shim that connects to a single long-running hub daemon. The daemon starts each real server once, when it's first needed, and shares it across all sessions.

## How it works

```
session ──stdio──▶ mcp-hub (shim) ─┐
session ──stdio──▶ mcp-hub (shim) ─┼──▶ /tmp/mcp-hub-<uid>/hub.sock ◀── mcp-hub daemon ──stdio──▶ real servers
mcp-hub servers / status ──────────┘                                   (one process each, shared)
```

- **Shim** (`mcp-hub` with no arguments): relays stdio to the daemon over a Unix socket (WebSocket on `/v1/mcp`). If the daemon isn't running, the shim starts it (through launchd when installed, otherwise detached, exiting after 15 idle minutes). If the daemon restarts, the shim reconnects, replays `initialize`, and fails calls that were in flight. On connect it sends its cwd and pids (`mcp-hub/context`). The daemon stores these per session but doesn't use them yet.
- **Registry**: `~/Library/Application Support/mcp-hub/servers.json`. The daemon re-reads it every 250 ms and applies changes live.
- **Supervisor**: each server runs as a child over newline-delimited JSON-RPC. The daemon runs the MCP handshake once per start and restarts crashed servers with exponential backoff (0.5 s doubling to 30 s; after 6 crashes in a row a server waits for the next call). It stops a server after its idle timeout (default 10 min). Each child leads its own process group, so stopping it also stops what `npx` or `uv run` started. Child stderr goes to the hub log, prefixed with the server name.
- **Tool cache**: each server's `tools/list`, serverInfo and instructions are saved to `cache/<name>.json`, keyed by a fingerprint of command, args, env, cwd and the binary's path and mtime. `tools/list` is answered from the cache without starting anything. A server starts on its first `tools/call`, or when it has no valid cache entry. The cache is refreshed whenever a server sends `notifications/tools/list_changed`.
- **Aggregation**: tools are exposed as `<server>_<tool>`, sanitized to `^[a-zA-Z0-9_-]{1,64}$`. Names that are too long, or that collide, get a hashed suffix assigned in a fixed order. Call ids are rewritten per server, so concurrent calls from many sessions never collide. Progress notifications go back to the session that asked, and cancellations are forwarded under the rewritten id. If a server sends a request (sampling, elicitation, roots), it goes to the session whose call is running on that server. If more or fewer than one session has a call there, the server gets an error. Server instructions are merged into the hub's `initialize` result, one section per server. Registry edits and tool changes send `notifications/tools/list_changed` to every session.

## Skills (SEP-2640)

The hub serves Skills over MCP the way Reusser's ai-hub gateway does. It answers `skills/list`, `skills/get`, `resources/read` and `resources/directory/read` with the same results, cursors, cache hints and error codes. Its `initialize` declares the `io.modelcontextprotocol/skills` extension, with `directoryRead`, only when there's a skill source.

- **Servers' skills**: when a registered server declares the extension, its `skills/list` is cached with its tools, so listing doesn't start it. A server's skills move under its own authority: `skill://acme-docs/SKILL.md` on server `acme` is served as `skill://acme.connector/acme-docs/SKILL.md`, and other schemes ride as a `~scheme` segment. Only the prefix changes, so relative links, names and digests still hold. Reads start the server lazily and pass its bytes through. `notifications/skills/list_changed` from the server refreshes the list.
- **Local skill folders**: a `"skills"` list in `servers.json` names folders of skill folders, each with a `SKILL.md` whose frontmatter `name` matches its folder. They're served as `skill://{name}/...` with `sha256:<hex>` digests. Only files inside the skill's folder are served; symlinks that resolve elsewhere and hidden files are skipped. The daemon rescans when the folders change.

```json
{"servers": [...], "skills": ["~/skills"]}
```

## Build and test

```sh
cargo build --release
cargo test
cargo clippy --all-targets -- -D warnings
```

The integration tests (`hub/tests/hub.rs`) run a real daemon and real shims against a scripted fake server (`hub/tests/support/fake_server.rs`). Each test uses its own `/tmp` socket directory and `MCP_HUB_HOME`.

## Usage

```
mcp-hub                   stdio MCP server for an agent session (the shim)
mcp-hub daemon            run the hub (--idle-exit <secs>)
mcp-hub status            hub pid, socket, registry, sessions
mcp-hub servers           registered servers: state, pid, memory, sessions, last call, tools (--json)
mcp-hub import            copy ~/.claude.json's user-scope stdio servers into the registry
                          (--dry-run, --force, --from <path>); never edits ~/.claude.json
mcp-hub install           run the daemon as a LaunchAgent (com.austindrummond.mcp-hub.daemon)
mcp-hub uninstall         remove the LaunchAgent
```

Registry entry:

```json
{"servers": [
  {"name": "blender", "command": "uv",
   "args": ["run", "--directory", "/Users/me/.local/share/blender-mcp", "blender-mcp"],
   "env": {}, "enabled": true, "mode": "shared", "idleTimeoutSecs": 600}
]}
```

`cwd` is optional and defaults to your home directory. Only `mode: "shared"` runs in this version. Entries with other modes are skipped, and the reason is logged.

To switch Claude Code over, run `mcp-hub import --dry-run`, then `mcp-hub import`, then the `claude mcp add`/`remove` commands it prints.

Environment overrides (used by the tests, and handy for trying it out):

| variable | default |
| --- | --- |
| `MCP_HUB_HOME` | `~/Library/Application Support/mcp-hub` |
| `MCP_HUB_SOCKET_DIR` | `/tmp/mcp-hub-<uid>` (created 0700; the hub refuses a group/world-readable one) |
| `MCP_HUB_LOG_DIR` | `$MCP_HUB_HOME/logs` if set, else `~/Library/Logs/mcp-hub` |
| `MCP_HUB_PRIME_WAIT_SECS` | `20`: how long `initialize`/`tools/list` wait for uncached servers |

## Status

Milestone 1 (this): shim, daemon, registry, shared-mode supervisor, tool cache, aggregation and routing, `import`, `servers`.

Future work:

- Menu bar GUI (`gui/` crate) to edit the registry and watch servers.
- `per-session` and `per-project` modes, and per-project tool filtering using the session context the shim already sends.
- Resources and prompts beyond skills. `resources/list` and `prompts/list` answer empty.
- Roots: servers are initialized without the roots capability, because a shared server has no single project.
- http/sse servers through the hub. These stay in Claude Code for now.
