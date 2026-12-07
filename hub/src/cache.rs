//! The tool cache: each server's `tools/list` result, serverInfo,
//! instructions and (when it offers the skills extension) `skills/list`,
//! saved to `$MCP_HUB_HOME/cache/<name>.json` so the hub can answer
//! `tools/list` and `skills/list` without starting anything. An entry is
//! valid only while its fingerprint (command, args, env, cwd, and the
//! resolved binary's path and mtime) still matches the registry entry.

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::time::UNIX_EPOCH;

use serde_json::{Value, json};

use crate::names::fnv64;
use crate::registry::ServerSpec;
use crate::skills;

/// Bumped when the entry format changes; older entries are refetched.
pub const CACHE_VERSION: u64 = 2;

#[derive(Clone, Debug, PartialEq)]
pub struct Entry {
    pub fingerprint: String,
    pub protocol_version: Option<String>,
    pub server_info: Value,
    pub capabilities: Value,
    pub instructions: Option<String>,
    pub tools: Vec<Value>,
    /// The server's skill entries (as kept, in its own URIs) when it
    /// declares the skills extension; None when it doesn't.
    pub skills: Option<Vec<Value>>,
    pub saved_at: u64,
}

impl Entry {
    /// An entry from a server's `initialize` result and its tools.
    pub fn from_initialize(
        fingerprint: String,
        init: &Value,
        tools: Vec<Value>,
        skills: Option<Vec<Value>>,
    ) -> Entry {
        Entry {
            fingerprint,
            protocol_version: init
                .get("protocolVersion")
                .and_then(Value::as_str)
                .map(str::to_string),
            server_info: init.get("serverInfo").cloned().unwrap_or(Value::Null),
            capabilities: init.get("capabilities").cloned().unwrap_or(json!({})),
            instructions: init
                .get("instructions")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_string),
            tools,
            skills,
            saved_at: crate::log::now_secs(),
        }
    }

    /// True when the server declared the skills extension.
    pub fn offers_skills(&self) -> bool {
        skills::extension(&self.capabilities).is_some()
    }

    /// True when the server answers `resources/directory/read`.
    pub fn directory_read(&self) -> bool {
        skills::directory_read(&self.capabilities)
    }

    pub fn to_value(&self) -> Value {
        json!({
            "cacheVersion": CACHE_VERSION,
            "fingerprint": self.fingerprint,
            "savedAt": self.saved_at,
            "protocolVersion": self.protocol_version,
            "serverInfo": self.server_info,
            "capabilities": self.capabilities,
            "instructions": self.instructions,
            "tools": self.tools,
            "skills": self.skills,
        })
    }

    pub fn from_value(v: &Value) -> Option<Entry> {
        if v.get("cacheVersion").and_then(Value::as_u64) != Some(CACHE_VERSION) {
            return None;
        }
        Some(Entry {
            fingerprint: v.get("fingerprint")?.as_str()?.to_string(),
            protocol_version: v
                .get("protocolVersion")
                .and_then(Value::as_str)
                .map(str::to_string),
            server_info: v.get("serverInfo").cloned().unwrap_or(Value::Null),
            capabilities: v.get("capabilities").cloned().unwrap_or(json!({})),
            instructions: v
                .get("instructions")
                .and_then(Value::as_str)
                .map(str::to_string),
            tools: v.get("tools")?.as_array()?.clone(),
            skills: v.get("skills").and_then(Value::as_array).cloned(),
            saved_at: v.get("savedAt").and_then(Value::as_u64).unwrap_or(0),
        })
    }
}

/// Find `command` the way a shell would: as a path when it has a `/`
/// (relative to `cwd`), else on `path_env`.
pub fn resolve_command(command: &str, cwd: &Path, path_env: &str) -> Option<PathBuf> {
    if command.contains('/') {
        let p = cwd.join(command);
        return p.is_file().then_some(p);
    }
    path_env
        .split(':')
        .filter(|d| !d.is_empty())
        .map(|d| Path::new(d).join(command))
        .find(|p| {
            fs::metadata(p)
                .map(|m| m.is_file() && m.permissions().mode() & 0o111 != 0)
                .unwrap_or(false)
        })
}

/// Fingerprint of what decides a server's tools: its command line,
/// environment and working directory, and the binary it resolves to (path
/// and modification time, so an upgrade invalidates the cache).
pub fn fingerprint(spec: &ServerSpec, cwd: &Path, path_env: &str) -> String {
    let mut s = String::from("v1\0");
    s.push_str(&spec.command);
    for a in &spec.args {
        s.push('\0');
        s.push_str(a);
    }
    s.push_str("\0env");
    for (k, v) in &spec.env {
        s.push('\0');
        s.push_str(k);
        s.push('=');
        s.push_str(v);
    }
    s.push_str("\0cwd\0");
    s.push_str(&cwd.display().to_string());
    s.push_str("\0bin\0");
    match resolve_command(&spec.command, cwd, path_env) {
        Some(bin) => {
            let mtime = fs::metadata(&bin)
                .and_then(|m| m.modified())
                .ok()
                .and_then(|t| t.duration_since(UNIX_EPOCH).ok())
                .map(|d| format!("{}.{:09}", d.as_secs(), d.subsec_nanos()))
                .unwrap_or_default();
            s.push_str(&bin.display().to_string());
            s.push('\0');
            s.push_str(&mtime);
        }
        None => s.push_str("unresolved"),
    }
    format!("{:016x}", fnv64(s.as_bytes()))
}

pub fn file(dir: &Path, name: &str) -> PathBuf {
    let safe: String = name
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.') {
                c
            } else {
                '_'
            }
        })
        .collect();
    dir.join(format!("{safe}.json"))
}

/// The cached entry for `name`, if there is one and it parses.
pub fn load(dir: &Path, name: &str) -> Option<Entry> {
    let text = fs::read_to_string(file(dir, name)).ok()?;
    Entry::from_value(&serde_json::from_str(&text).ok()?)
}

/// The cached entry for `name` when it matches `fingerprint`.
pub fn load_valid(dir: &Path, name: &str, fingerprint: &str) -> Option<Entry> {
    load(dir, name).filter(|e| e.fingerprint == fingerprint)
}

pub fn save(dir: &Path, name: &str, entry: &Entry) -> Result<(), String> {
    if !dir.exists() {
        fs::create_dir_all(dir).map_err(|e| format!("can't create {}: {e}", dir.display()))?;
        let _ = fs::set_permissions(dir, fs::Permissions::from_mode(0o700));
    }
    let path = file(dir, name);
    let tmp = path.with_extension(format!("json.tmp{}", std::process::id()));
    let text = serde_json::to_string_pretty(&entry.to_value()).map_err(|e| e.to_string())?;
    fs::write(&tmp, text)
        .and_then(|_| fs::rename(&tmp, &path))
        .map_err(|e| {
            let _ = fs::remove_file(&tmp);
            format!("can't write {}: {e}", path.display())
        })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::registry::ServerSpec;
    use std::collections::BTreeMap;

    fn spec(command: &str, args: &[&str]) -> ServerSpec {
        ServerSpec {
            name: "t".into(),
            command: command.into(),
            args: args.iter().map(|s| s.to_string()).collect(),
            env: BTreeMap::new(),
            cwd: None,
            enabled: true,
            mode: "shared".into(),
            idle_timeout_secs: 600,
        }
    }

    #[test]
    fn fingerprint_tracks_the_command_line_and_env() {
        let cwd = Path::new("/");
        let a = fingerprint(&spec("sh", &["-c", "x"]), cwd, "/bin:/usr/bin");
        assert_eq!(a, fingerprint(&spec("sh", &["-c", "x"]), cwd, "/bin:/usr/bin"));
        assert_ne!(a, fingerprint(&spec("sh", &["-c", "y"]), cwd, "/bin:/usr/bin"));
        let mut with_env = spec("sh", &["-c", "x"]);
        with_env.env.insert("K".into(), "v".into());
        assert_ne!(a, fingerprint(&with_env, cwd, "/bin:/usr/bin"));
    }

    #[test]
    fn resolves_commands_on_path() {
        let found = resolve_command("sh", Path::new("/"), "/nonexistent:/bin").unwrap();
        assert_eq!(found, Path::new("/bin/sh"));
        assert!(resolve_command("no-such-command-xyz", Path::new("/"), "/bin").is_none());
        assert_eq!(
            resolve_command("/bin/sh", Path::new("/tmp"), "").unwrap(),
            Path::new("/bin/sh")
        );
    }

    #[test]
    fn saves_and_loads() {
        let dir = std::env::temp_dir().join(format!("mcp-hub-cache-test-{}", std::process::id()));
        let init = json!({"protocolVersion": "2025-06-18", "serverInfo": {"name": "x"}, "instructions": " hi "});
        let entry = Entry::from_initialize(
            "abc".into(),
            &init,
            vec![json!({"name": "t"})],
            Some(vec![json!({"uri": "skill://s/SKILL.md"})]),
        );
        assert_eq!(entry.instructions.as_deref(), Some("hi"));
        save(&dir, "a/b", &entry).unwrap();
        assert!(file(&dir, "a/b").ends_with("a_b.json"));
        assert_eq!(load_valid(&dir, "a/b", "abc"), Some(entry));
        assert_eq!(load_valid(&dir, "a/b", "other"), None);
        let _ = fs::remove_dir_all(&dir);
    }
}
