//! mcp-hub: one MCP server for every agent session on the machine.
//!
//! Each agent session starts `mcp-hub` over stdio (the shim, `proxy`). The
//! shim relays to one long-running hub daemon (`hub`) over a Unix socket.
//! The daemon keeps a registry of real MCP servers (`registry`), starts each
//! one once, lazily, and shares it across sessions (`server`), and presents
//! all their tools as a single MCP server with server-prefixed tool names
//! (`catalog`, `session`).

/// The released version: what a release build passes in as MCP_HUB_VERSION,
/// else this crate's version.
pub const VERSION: &str = match option_env!("MCP_HUB_VERSION") {
    Some(v) => v,
    None => env!("CARGO_PKG_VERSION"),
};

pub mod b64;
pub mod cache;
pub mod catalog;
pub mod cli;
pub mod frontmatter;
pub mod hub;
pub mod import;
pub mod jsonrpc;
pub mod local_skills;
pub mod log;
pub mod names;
pub mod paths;
pub mod proxy;
pub mod registry;
pub mod server;
pub mod session;
pub mod sha256;
pub mod skill_methods;
pub mod skills;
pub mod sys;
pub mod ws;
