//! `mcp-hub import`: copy the user-scope stdio servers from Claude Code's
//! `~/.claude.json` (top-level `mcpServers`) into the registry.
//!
//! It never changes `~/.claude.json`. It prints the `claude mcp` commands
//! that would switch Claude Code over to the hub, for the user to run when
//! they choose.

use std::fs;
use std::path::{Path, PathBuf};

use serde_json::{Value, json};

use crate::paths::{self, Paths};
use crate::registry::{self, ServerSpec};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Action {
    /// Not in the registry yet.
    Add,
    /// In the registry with the same command line.
    Unchanged,
    /// In the registry with a different command line; kept as it is.
    Conflict,
    /// In the registry with a different command line; replaced (--force).
    Replace,
}

#[derive(Clone, Debug)]
pub struct Planned {
    pub name: String,
    pub action: Action,
    pub entry: Value,
    pub command_line: String,
    pub env_keys: Vec<String>,
}

#[derive(Clone, Debug, Default)]
pub struct Plan {
    pub stdio: Vec<Planned>,
    /// (name, type) of servers that stay in Claude Code (http, sse, ...).
    pub remote: Vec<(String, String)>,
    /// (name, why) of entries left alone for other reasons.
    pub skipped: Vec<(String, String)>,
}

impl Plan {
    /// Servers that would run through the hub after the switch.
    pub fn switched(&self) -> Vec<&str> {
        self.stdio
            .iter()
            .filter(|p| p.action != Action::Conflict)
            .map(|p| p.name.as_str())
            .collect()
    }

    pub fn writes(&self) -> bool {
        self.stdio
            .iter()
            .any(|p| matches!(p.action, Action::Add | Action::Replace))
    }
}

fn same_launch(a: &ServerSpec, b: &ServerSpec) -> bool {
    a.command == b.command && a.args == b.args && a.env == b.env && a.cwd == b.cwd
}

fn is_hub_itself(name: &str, command: &str) -> bool {
    name == "mcp-hub" || Path::new(command).file_name().is_some_and(|f| f == "mcp-hub")
}

/// Decide what to do with each of `claude`'s user-scope servers, given the
/// registry's current entries.
pub fn plan(claude: &Value, existing: &[Value], force: bool) -> Plan {
    let mut plan = Plan::default();
    let Some(servers) = claude.get("mcpServers").and_then(Value::as_object) else {
        return plan;
    };
    let mut names: Vec<&String> = servers.keys().collect();
    names.sort();
    for name in names {
        let cfg = &servers[name];
        let kind = cfg.get("type").and_then(Value::as_str);
        let is_stdio = match kind {
            None => cfg.get("url").is_none(),
            Some(t) => t == "stdio",
        };
        if !is_stdio {
            let t = kind.unwrap_or("url").to_string();
            plan.remote.push((name.clone(), t));
            continue;
        }
        let Some(command) = cfg.get("command").and_then(Value::as_str) else {
            plan.skipped.push((name.clone(), "no command".into()));
            continue;
        };
        if is_hub_itself(name, command) {
            plan.skipped.push((name.clone(), "this is mcp-hub itself".into()));
            continue;
        }
        if !registry::valid_name(name) {
            plan.skipped.push((
                name.clone(),
                "the name has characters the registry doesn't allow".into(),
            ));
            continue;
        }
        let mut entry = json!({
            "name": name,
            "command": command,
            "args": cfg.get("args").cloned().unwrap_or(json!([])),
            "env": cfg.get("env").cloned().unwrap_or(json!({})),
            "enabled": true,
            "mode": registry::SHARED,
        });
        if let Some(cwd) = cfg.get("cwd").and_then(Value::as_str) {
            entry["cwd"] = json!(cwd);
        }
        let spec = match ServerSpec::from_value(&entry) {
            Ok(s) => s,
            Err(e) => {
                plan.skipped.push((name.clone(), e));
                continue;
            }
        };
        let current = existing
            .iter()
            .find(|e| e.get("name").and_then(Value::as_str) == Some(name.as_str()));
        let action = match current.map(ServerSpec::from_value) {
            None => Action::Add,
            Some(Ok(cur)) if same_launch(&cur, &spec) => Action::Unchanged,
            Some(_) if force => Action::Replace,
            Some(_) => Action::Conflict,
        };
        plan.stdio.push(Planned {
            name: name.clone(),
            action,
            entry: spec.to_value(),
            command_line: spec.command_line(),
            env_keys: spec.env.keys().cloned().collect(),
        });
    }
    plan
}

/// The registry entries after applying `plan`.
pub fn apply(mut existing: Vec<Value>, plan: &Plan) -> Vec<Value> {
    for p in &plan.stdio {
        match p.action {
            Action::Add => existing.push(p.entry.clone()),
            Action::Replace => {
                for e in existing.iter_mut() {
                    if e.get("name").and_then(Value::as_str) == Some(p.name.as_str()) {
                        // Keep settings the import doesn't know (idle timeout...).
                        let mut merged = e.clone();
                        for key in ["command", "args", "env", "cwd"] {
                            match p.entry.get(key) {
                                Some(v) => merged[key] = v.clone(),
                                None => {
                                    if let Some(o) = merged.as_object_mut() {
                                        o.remove(key);
                                    }
                                }
                            }
                        }
                        *e = merged;
                    }
                }
            }
            Action::Unchanged | Action::Conflict => {}
        }
    }
    existing
}

fn shell_quote(s: &str) -> String {
    if !s.is_empty()
        && s.chars()
            .all(|c| c.is_ascii_alphanumeric() || "-_./:=@+,".contains(c))
    {
        s.to_string()
    } else {
        format!("'{}'", s.replace('\'', "'\\''"))
    }
}

/// The report `import` prints.
pub fn render(plan: &Plan, from: &Path, registry: &Path, exe: &str, dry_run: bool) -> String {
    let mut out = String::new();
    out.push_str(&format!(
        "Reading user-scope mcpServers from {}\n",
        paths::tilde(from)
    ));
    if plan.stdio.is_empty() {
        out.push_str("\nNo stdio servers to import.\n");
    } else {
        out.push_str(&format!(
            "\n{} {}:\n",
            if dry_run { "Would import into" } else { "Imported into" },
            paths::tilde(registry)
        ));
        for p in &plan.stdio {
            let (mark, note) = match p.action {
                Action::Add => ("+", String::new()),
                Action::Unchanged => ("=", "  (already registered)".into()),
                Action::Replace => ("~", "  (replaces the registered command)".into()),
                Action::Conflict => (
                    "!",
                    "  (registered with a different command; kept, use --force to replace)".into(),
                ),
            };
            out.push_str(&format!("  {mark} {:<20} {}{note}\n", p.name, p.command_line));
            if !p.env_keys.is_empty() {
                out.push_str(&format!(
                    "      env: {}\n",
                    p.env_keys.join(", ")
                ));
            }
        }
    }
    if !plan.remote.is_empty() {
        out.push_str("\nLeft in Claude Code (not stdio):\n");
        for (name, t) in &plan.remote {
            out.push_str(&format!("  - {name} ({t})\n"));
        }
    }
    if !plan.skipped.is_empty() {
        out.push_str("\nSkipped:\n");
        for (name, why) in &plan.skipped {
            out.push_str(&format!("  - {name}: {why}\n"));
        }
    }
    let switched = plan.switched();
    out.push_str(&format!("\n{} was not changed.", paths::tilde(from)));
    if !switched.is_empty() {
        out.push_str(" To switch Claude Code over to the hub, run:\n\n");
        out.push_str(&format!(
            "  claude mcp add --scope user mcp-hub -- {}\n",
            shell_quote(exe)
        ));
        for name in switched {
            out.push_str(&format!(
                "  claude mcp remove --scope user {}\n",
                shell_quote(name)
            ));
        }
        out.push_str(&format!(
            "\nBack up {} first; restoring it switches back.\n",
            paths::tilde(from)
        ));
    } else {
        out.push('\n');
    }
    out
}

pub fn run(args: &[String]) -> Result<(), String> {
    let mut from: Option<PathBuf> = None;
    let mut dry_run = false;
    let mut force = false;
    let mut it = args.iter();
    while let Some(a) = it.next() {
        match a.as_str() {
            "--dry-run" | "-n" => dry_run = true,
            "--force" => force = true,
            "--from" => {
                from = Some(PathBuf::from(it.next().ok_or("--from needs a path")?));
            }
            other => return Err(format!("unknown option {other}\n{}", crate::cli::USAGE)),
        }
    }
    let from = from.unwrap_or_else(|| paths::user_home().join(".claude.json"));
    let text =
        fs::read_to_string(&from).map_err(|e| format!("can't read {}: {e}", from.display()))?;
    let claude: Value =
        serde_json::from_str(&text).map_err(|e| format!("{} isn't JSON: {e}", from.display()))?;
    let paths = Paths::from_env();
    let reg_path = paths.registry();
    let reg_text = registry::read_text(&reg_path)?;
    let existing = if reg_text.trim().is_empty() {
        Vec::new()
    } else {
        let doc: Value = serde_json::from_str(&reg_text)
            .map_err(|e| format!("{} isn't valid JSON: {e}", reg_path.display()))?;
        registry::entries(&doc)?
    };
    let plan = plan(&claude, &existing, force);
    if !dry_run && plan.writes() {
        let doc = match serde_json::from_str::<Value>(&reg_text) {
            Ok(mut d @ Value::Object(_)) => {
                d["servers"] = Value::Array(apply(existing, &plan));
                d
            }
            _ => registry::doc(apply(existing, &plan)),
        };
        registry::write_doc(&reg_path, &doc)?;
    }
    let exe = std::env::current_exe()
        .and_then(|p| p.canonicalize())
        .map(|p| p.display().to_string())
        .unwrap_or_else(|_| "mcp-hub".into());
    print!("{}", render(&plan, &from, &reg_path, &exe, dry_run));
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn claude() -> Value {
        json!({
            "numStartups": 3,
            "mcpServers": {
                "blender": {"command": "uv", "args": ["run", "blender-mcp"]},
                "glab": {"type": "stdio", "command": "/opt/homebrew/bin/glab", "args": ["mcp", "serve"], "env": {}},
                "sentry": {"command": "npx", "args": ["@sentry/mcp-server"], "env": {"SENTRY_ACCESS_TOKEN": "secret"}},
                "stitch": {"type": "http", "url": "https://example.com/mcp"},
                "events": {"type": "sse", "url": "https://example.com/sse"},
                "mcp-hub": {"type": "stdio", "command": "/usr/local/bin/mcp-hub", "args": []},
                "weird": {"type": "stdio"}
            },
            "projects": {"/x": {"mcpServers": {"project-only": {"command": "p"}}}}
        })
    }

    #[test]
    fn plans_stdio_servers_and_leaves_remote_ones() {
        let p = plan(&claude(), &[], false);
        let names: Vec<&str> = p.stdio.iter().map(|s| s.name.as_str()).collect();
        assert_eq!(names, ["blender", "glab", "sentry"]);
        assert!(p.stdio.iter().all(|s| s.action == Action::Add));
        assert_eq!(
            p.remote,
            vec![("events".to_string(), "sse".to_string()), ("stitch".to_string(), "http".to_string())]
        );
        let skipped: Vec<&str> = p.skipped.iter().map(|s| s.0.as_str()).collect();
        assert_eq!(skipped, ["mcp-hub", "weird"]);
        assert_eq!(p.stdio[2].env_keys, ["SENTRY_ACCESS_TOKEN"]);
        assert_eq!(p.stdio[2].entry["env"]["SENTRY_ACCESS_TOKEN"], "secret");
    }

    #[test]
    fn compares_with_the_registry() {
        let existing = vec![
            json!({"name": "blender", "command": "uv", "args": ["run", "blender-mcp"], "idleTimeoutSecs": 30}),
            json!({"name": "glab", "command": "glab", "args": []}),
        ];
        let p = plan(&claude(), &existing, false);
        assert_eq!(p.stdio[0].action, Action::Unchanged);
        assert_eq!(p.stdio[1].action, Action::Conflict);
        assert_eq!(p.switched(), ["blender", "sentry"]);
        let applied = apply(existing.clone(), &p);
        assert_eq!(applied.len(), 3);
        assert_eq!(applied[1]["command"], "glab");

        let forced = plan(&claude(), &existing, true);
        assert_eq!(forced.stdio[1].action, Action::Replace);
        let applied = apply(existing, &forced);
        assert_eq!(applied[1]["command"], "/opt/homebrew/bin/glab");
        assert_eq!(applied[0]["idleTimeoutSecs"], 30);
    }

    #[test]
    fn renders_switch_commands_without_secrets() {
        let p = plan(&claude(), &[], false);
        let text = render(
            &p,
            Path::new("/Users/x/.claude.json"),
            Path::new("/Users/x/reg.json"),
            "/opt/mcp hub/mcp-hub",
            true,
        );
        assert!(text.contains("Would import into"));
        assert!(text.contains("claude mcp add --scope user mcp-hub -- '/opt/mcp hub/mcp-hub'"));
        assert!(text.contains("claude mcp remove --scope user sentry"));
        assert!(!text.contains("claude mcp remove --scope user stitch"));
        assert!(text.contains("  - stitch (http)"));
        assert!(text.contains("env: SENTRY_ACCESS_TOKEN"));
        assert!(!text.contains("secret"));
    }
}
