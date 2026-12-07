//! Where mcp-hub keeps things. Every location can be moved with an
//! environment variable, so tests (and experiments) never touch the real
//! registry, cache or hub socket.
//!
//! - `MCP_HUB_HOME`: registry and cache; default
//!   `~/Library/Application Support/mcp-hub`.
//! - `MCP_HUB_SOCKET_DIR`: the hub socket's directory; default
//!   `/tmp/mcp-hub-<uid>`.
//! - `MCP_HUB_LOG_DIR`: the hub log; default `$MCP_HUB_HOME/logs` when
//!   `MCP_HUB_HOME` is set, else `~/Library/Logs/mcp-hub`.

use std::path::{Path, PathBuf};

use crate::sys;

fn env_dir(key: &str) -> Option<PathBuf> {
    std::env::var_os(key)
        .filter(|v| !v.is_empty())
        .map(PathBuf::from)
}

pub fn user_home() -> PathBuf {
    env_dir("HOME").unwrap_or_else(|| PathBuf::from("/"))
}

#[derive(Clone, Debug)]
pub struct Paths {
    /// Registry and cache.
    pub home: PathBuf,
    /// Holds hub.sock.
    pub socket_dir: PathBuf,
    /// Holds hub.log.
    pub logs: PathBuf,
}

impl Paths {
    pub fn from_env() -> Paths {
        let custom_home = env_dir("MCP_HUB_HOME");
        let home = custom_home
            .clone()
            .unwrap_or_else(|| user_home().join("Library/Application Support/mcp-hub"));
        let socket_dir = env_dir("MCP_HUB_SOCKET_DIR")
            .unwrap_or_else(|| PathBuf::from(format!("/tmp/mcp-hub-{}", sys::uid())));
        let logs = env_dir("MCP_HUB_LOG_DIR").unwrap_or_else(|| match &custom_home {
            Some(h) => h.join("logs"),
            None => user_home().join("Library/Logs/mcp-hub"),
        });
        Paths {
            home,
            socket_dir,
            logs,
        }
    }

    /// True when nothing is overridden: the real, per-user hub.
    pub fn is_default() -> bool {
        env_dir("MCP_HUB_HOME").is_none() && env_dir("MCP_HUB_SOCKET_DIR").is_none()
    }

    pub fn registry(&self) -> PathBuf {
        self.home.join("servers.json")
    }

    pub fn cache_dir(&self) -> PathBuf {
        self.home.join("cache")
    }

    pub fn socket(&self) -> PathBuf {
        self.socket_dir.join("hub.sock")
    }

    pub fn log_file(&self) -> PathBuf {
        self.logs.join("hub.log")
    }
}

/// `path` relative to the user's home as `~/...`, for messages.
pub fn tilde(path: &Path) -> String {
    let home = user_home();
    match path.strip_prefix(&home) {
        Ok(rest) if home != Path::new("/") => format!("~/{}", rest.display()),
        _ => path.display().to_string(),
    }
}
