//! The registry: the real MCP servers the hub serves, from
//! `$MCP_HUB_HOME/servers.json`.
//!
//! ```json
//! {"version": 1, "servers": [
//!   {"name": "blender", "command": "uv",
//!    "args": ["run", "--directory", "/path", "blender-mcp"],
//!    "env": {}, "cwd": null, "enabled": true, "mode": "shared",
//!    "idleTimeoutSecs": 600}
//! ]}
//! ```
//!
//! An optional `"skills"` list names folders of skill folders (each with a
//! `SKILL.md`) that the hub serves as its own skills: strings, or objects
//! with a `"path"`. `~/` means the home folder; relative paths are relative
//! to the registry's folder.
//!
//! A bare array of entries is accepted too. Only `mode: "shared"` (one
//! process for every session) runs in this version; entries with another
//! mode are parsed and skipped, with the reason logged.

use std::collections::{BTreeMap, HashSet};
use std::fs;
use std::io::Write;
use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
use std::path::Path;
use std::time::Duration;

use serde_json::{Map, Value, json};

pub const DEFAULT_IDLE_SECS: u64 = 600;
pub const SHARED: &str = "shared";
/// Modes the registry format reserves for later versions.
pub const FUTURE_MODES: &[&str] = &["per-session", "per-project"];

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ServerSpec {
    pub name: String,
    pub command: String,
    pub args: Vec<String>,
    pub env: BTreeMap<String, String>,
    pub cwd: Option<String>,
    pub enabled: bool,
    pub mode: String,
    pub idle_timeout_secs: u64,
}

impl ServerSpec {
    pub fn idle_timeout(&self) -> Duration {
        Duration::from_secs(self.idle_timeout_secs)
    }

    /// The command line, for people to read.
    pub fn command_line(&self) -> String {
        let mut parts = vec![quote(&self.command)];
        parts.extend(self.args.iter().map(|a| quote(a)));
        parts.join(" ")
    }

    pub fn to_value(&self) -> Value {
        let mut v = json!({
            "name": self.name,
            "command": self.command,
            "args": self.args,
            "env": self.env,
            "enabled": self.enabled,
            "mode": self.mode,
        });
        if let Some(cwd) = &self.cwd {
            v["cwd"] = json!(cwd);
        }
        if self.idle_timeout_secs != DEFAULT_IDLE_SECS {
            v["idleTimeoutSecs"] = json!(self.idle_timeout_secs);
        }
        v
    }

    /// Parse one entry. Errors name what's wrong with it.
    pub fn from_value(v: &Value) -> Result<ServerSpec, String> {
        let obj = v.as_object().ok_or("an entry is not an object")?;
        let name = obj
            .get("name")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .ok_or("an entry has no name")?
            .to_string();
        if !valid_name(&name) {
            return Err(format!(
                "{name:?}: names may use only letters, digits, '_', '-' and '.'"
            ));
        }
        let command = obj
            .get("command")
            .and_then(Value::as_str)
            .filter(|s| !s.trim().is_empty())
            .ok_or_else(|| format!("{name}: no command"))?
            .to_string();
        let args = match obj.get("args") {
            None | Some(Value::Null) => Vec::new(),
            Some(Value::Array(a)) => a.iter().map(scalar_string).collect(),
            Some(_) => return Err(format!("{name}: args must be a list of strings")),
        };
        let env = match obj.get("env") {
            None | Some(Value::Null) => BTreeMap::new(),
            Some(Value::Object(m)) => m
                .iter()
                .map(|(k, v)| (k.clone(), scalar_string(v)))
                .collect(),
            Some(_) => return Err(format!("{name}: env must be an object of strings")),
        };
        let cwd = obj
            .get("cwd")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(str::to_string);
        let enabled = obj.get("enabled").and_then(Value::as_bool).unwrap_or(true);
        let mode = obj
            .get("mode")
            .and_then(Value::as_str)
            .unwrap_or(SHARED)
            .to_string();
        let idle_timeout_secs = obj
            .get("idleTimeoutSecs")
            .and_then(Value::as_u64)
            .unwrap_or(DEFAULT_IDLE_SECS);
        Ok(ServerSpec {
            name,
            command,
            args,
            env,
            cwd,
            enabled,
            mode,
            idle_timeout_secs,
        })
    }
}

fn scalar_string(v: &Value) -> String {
    match v {
        Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

fn quote(s: &str) -> String {
    if !s.is_empty()
        && s.chars()
            .all(|c| c.is_ascii_alphanumeric() || "-_./:=@+,%".contains(c))
    {
        s.to_string()
    } else {
        format!("'{}'", s.replace('\'', "'\\''"))
    }
}

pub fn valid_name(name: &str) -> bool {
    !name.is_empty()
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.'))
}

/// An entry the hub won't run, and why.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Skipped {
    pub name: String,
    pub reason: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Registry {
    /// Shared-mode entries, enabled or not, in file order.
    pub servers: Vec<ServerSpec>,
    pub skipped: Vec<Skipped>,
    /// Skill folders as written (see `resolve_skill_dir`).
    pub skill_dirs: Vec<String>,
}

/// Where a `skills` entry points: `~/` expands to the home folder, and a
/// relative path is taken from `base` (the registry's folder).
pub fn resolve_skill_dir(entry: &str, base: &Path) -> std::path::PathBuf {
    if entry == "~" {
        return crate::paths::user_home();
    }
    if let Some(rest) = entry.strip_prefix("~/") {
        return crate::paths::user_home().join(rest);
    }
    let p = Path::new(entry);
    if p.is_absolute() {
        p.to_path_buf()
    } else {
        base.join(p)
    }
}

fn skill_dirs(doc: &Value, skipped: &mut Vec<Skipped>) -> Vec<String> {
    let Some(list) = doc.get("skills") else {
        return Vec::new();
    };
    let Some(list) = list.as_array() else {
        skipped.push(Skipped {
            name: "skills".into(),
            reason: "\"skills\" must be a list of folders".into(),
        });
        return Vec::new();
    };
    let mut out = Vec::new();
    for item in list {
        let path = item
            .as_str()
            .or_else(|| item.get("path").and_then(Value::as_str))
            .map(str::trim)
            .filter(|p| !p.is_empty());
        match path {
            Some(p) if !out.iter().any(|o: &String| o == p) => out.push(p.to_string()),
            Some(_) => {}
            None => skipped.push(Skipped {
                name: "skills".into(),
                reason: format!("{item} is not a folder path"),
            }),
        }
    }
    out
}

/// The entries of a registry document (`{"servers": [...]}` or `[...]`).
pub fn entries(doc: &Value) -> Result<Vec<Value>, String> {
    match doc {
        Value::Array(a) => Ok(a.clone()),
        Value::Object(o) => match o.get("servers") {
            Some(Value::Array(a)) => Ok(a.clone()),
            None | Some(Value::Null) => Ok(Vec::new()),
            Some(_) => Err("\"servers\" must be a list".into()),
        },
        _ => Err("the registry must be an object with a \"servers\" list".into()),
    }
}

pub fn parse(text: &str) -> Result<Registry, String> {
    if text.trim().is_empty() {
        return Ok(Registry::default());
    }
    let doc: Value = serde_json::from_str(text).map_err(|e| format!("invalid JSON: {e}"))?;
    let mut reg = Registry::default();
    if doc.is_object() {
        reg.skill_dirs = skill_dirs(&doc, &mut reg.skipped);
    }
    let mut seen = HashSet::new();
    for (i, entry) in entries(&doc)?.iter().enumerate() {
        let label = entry
            .get("name")
            .and_then(Value::as_str)
            .map(str::to_string)
            .unwrap_or_else(|| format!("entry {}", i + 1));
        let spec = match ServerSpec::from_value(entry) {
            Ok(s) => s,
            Err(reason) => {
                reg.skipped.push(Skipped {
                    name: label,
                    reason,
                });
                continue;
            }
        };
        if !seen.insert(spec.name.clone()) {
            reg.skipped.push(Skipped {
                name: spec.name,
                reason: "a server with this name is listed earlier".into(),
            });
            continue;
        }
        if spec.mode != SHARED {
            let reason = if FUTURE_MODES.contains(&spec.mode.as_str()) {
                format!(
                    "mode {:?} is not supported yet; only \"shared\" runs in this version",
                    spec.mode
                )
            } else {
                format!("unknown mode {:?}; only \"shared\" runs in this version", spec.mode)
            };
            reg.skipped.push(Skipped {
                name: spec.name,
                reason,
            });
            continue;
        }
        reg.servers.push(spec);
    }
    Ok(reg)
}

/// Read the registry; a missing file is an empty registry.
pub fn read_text(path: &Path) -> Result<String, String> {
    match fs::read_to_string(path) {
        Ok(t) => Ok(t),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(String::new()),
        Err(e) => Err(format!("can't read {}: {e}", path.display())),
    }
}

pub fn load(path: &Path) -> Result<Registry, String> {
    parse(&read_text(path)?)
}

/// Write a registry document atomically, readable only by the user (it
/// can hold API keys in `env`).
pub fn write_doc(path: &Path, doc: &Value) -> Result<(), String> {
    if let Some(dir) = path.parent()
        && !dir.exists()
    {
        fs::create_dir_all(dir).map_err(|e| format!("can't create {}: {e}", dir.display()))?;
        let _ = fs::set_permissions(dir, fs::Permissions::from_mode(0o700));
    }
    let tmp = path.with_extension(format!("json.tmp{}", std::process::id()));
    let text = serde_json::to_string_pretty(doc).map_err(|e| e.to_string())? + "\n";
    let write = || -> std::io::Result<()> {
        let mut f = fs::OpenOptions::new()
            .write(true)
            .create(true)
            .truncate(true)
            .mode(0o600)
            .open(&tmp)?;
        f.write_all(text.as_bytes())?;
        f.sync_all()?;
        fs::rename(&tmp, path)
    };
    write().map_err(|e| {
        let _ = fs::remove_file(&tmp);
        format!("can't write {}: {e}", path.display())
    })
}

/// A registry document holding `entries`.
pub fn doc(entries: Vec<Value>) -> Value {
    let mut m = Map::new();
    m.insert("version".into(), json!(1));
    m.insert("servers".into(), Value::Array(entries));
    Value::Object(m)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_entries_with_defaults() {
        let reg = parse(
            r#"{"servers": [
                {"name": "a", "command": "a-mcp"},
                {"name": "b", "command": "b", "args": ["x", 1], "env": {"K": "v"},
                 "cwd": "/tmp", "enabled": false, "idleTimeoutSecs": 5}
            ]}"#,
        )
        .unwrap();
        assert!(reg.skipped.is_empty());
        let a = &reg.servers[0];
        assert_eq!(a.args, Vec::<String>::new());
        assert!(a.enabled);
        assert_eq!(a.mode, "shared");
        assert_eq!(a.idle_timeout_secs, DEFAULT_IDLE_SECS);
        let b = &reg.servers[1];
        assert_eq!(b.args, vec!["x", "1"]);
        assert_eq!(b.env.get("K").map(String::as_str), Some("v"));
        assert_eq!(b.cwd.as_deref(), Some("/tmp"));
        assert!(!b.enabled);
        assert_eq!(b.idle_timeout(), Duration::from_secs(5));
    }

    #[test]
    fn skips_other_modes_and_bad_entries() {
        let reg = parse(
            r#"[
                {"name": "a", "command": "a", "mode": "per-session"},
                {"name": "b", "command": "b", "mode": "weird"},
                {"name": "c"},
                {"name": "bad name", "command": "x"},
                {"name": "d", "command": "d"},
                {"name": "d", "command": "d2"}
            ]"#,
        )
        .unwrap();
        assert_eq!(reg.servers.len(), 1);
        assert_eq!(reg.servers[0].command, "d");
        let names: Vec<&str> = reg.skipped.iter().map(|s| s.name.as_str()).collect();
        assert_eq!(names, ["a", "b", "c", "bad name", "d"]);
        assert!(reg.skipped[0].reason.contains("not supported yet"));
        assert!(reg.skipped[1].reason.contains("unknown mode"));
    }

    #[test]
    fn round_trips_through_values() {
        let reg = parse(r#"{"servers":[{"name":"a","command":"a b","args":["it's"],"cwd":"/x","idleTimeoutSecs":3}]}"#).unwrap();
        let spec = &reg.servers[0];
        let back = ServerSpec::from_value(&spec.to_value()).unwrap();
        assert_eq!(&back, spec);
        assert_eq!(spec.command_line(), "'a b' 'it'\\''s'");
    }

    #[test]
    fn reads_skill_folders() {
        let reg = parse(r#"{"servers": [], "skills": ["~/skills", {"path": "rel"}, "~/skills", 3]}"#).unwrap();
        assert_eq!(reg.skill_dirs, ["~/skills", "rel"]);
        assert_eq!(reg.skipped.len(), 1);
        let base = Path::new("/base");
        assert_eq!(resolve_skill_dir("rel", base), Path::new("/base/rel"));
        assert_eq!(resolve_skill_dir("/abs", base), Path::new("/abs"));
        assert!(resolve_skill_dir("~/s", base).ends_with("s"));
        assert!(parse("[]").unwrap().skill_dirs.is_empty());
    }

    #[test]
    fn empty_text_is_an_empty_registry() {
        assert_eq!(parse("  ").unwrap(), Registry::default());
        assert!(parse("{").is_err());
    }
}
