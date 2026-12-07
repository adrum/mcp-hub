//! Commands besides the stdio shim: `daemon`, `status`, `servers`,
//! `import`, `install`, `uninstall`.

use std::fs;
use std::path::PathBuf;
use std::process::Command;
use std::time::Duration;

use serde_json::Value;

use crate::paths::{self, Paths};
use crate::{hub, import, log, proxy, registry, sys};

pub const USAGE: &str = "usage:
  mcp-hub                   MCP server for your agent (stdio); starts the hub if needed
  mcp-hub daemon            run the hub (what the LaunchAgent runs)
                            (--idle-exit <secs>: exit after that long with no sessions)
  mcp-hub status            show the hub and its sessions
  mcp-hub servers           list registered servers: state, pid, memory, sessions, last call
                            (--json: the raw report)
  mcp-hub import            copy user-scope stdio servers from ~/.claude.json into the registry
                            (--dry-run: only print the plan; --force: replace differing entries;
                             --from <path>: read another file). ~/.claude.json is never changed.
  mcp-hub install           run the hub as a LaunchAgent, so it's always up
  mcp-hub uninstall         remove the LaunchAgent
  mcp-hub --version

environment:
  MCP_HUB_HOME              registry and cache (default ~/Library/Application Support/mcp-hub)
  MCP_HUB_SOCKET_DIR        hub socket directory (default /tmp/mcp-hub-<uid>)
  MCP_HUB_LOG_DIR           hub log directory (default ~/Library/Logs/mcp-hub)";

pub fn daemon(args: &[String]) -> Result<(), String> {
    let mut idle = std::env::var("MCP_HUB_IDLE_EXIT")
        .ok()
        .and_then(|s| s.parse::<u64>().ok());
    let mut it = args.iter();
    while let Some(a) = it.next() {
        match a.as_str() {
            "--idle-exit" => {
                idle = Some(
                    it.next()
                        .and_then(|s| s.parse().ok())
                        .ok_or("--idle-exit needs a number of seconds")?,
                );
            }
            other => return Err(format!("unknown option {other}\n{USAGE}")),
        }
    }
    hub::run_daemon(idle.filter(|s| *s > 0).map(Duration::from_secs))
}

fn launch_agent_state() -> &'static str {
    if proxy::launch_agent_plist().is_some() {
        "installed"
    } else {
        "not installed"
    }
}

pub fn status() -> Result<(), String> {
    let paths = Paths::from_env();
    let socket = paths.socket();
    let v = match hub::query(&socket, "status") {
        Ok(v) => v,
        Err(_) => {
            println!("hub: not running (socket {})", socket.display());
            println!("LaunchAgent: {}", launch_agent_state());
            println!("registry: {}", paths.registry().display());
            println!("log: {}", paths.log_file().display());
            return Ok(());
        }
    };
    println!(
        "hub: {} (pid {}) on {}",
        v["hub"].as_str().unwrap_or("?"),
        v["pid"],
        socket.display()
    );
    println!("LaunchAgent: {}", launch_agent_state());
    println!("registry: {}", paths.registry().display());
    println!("log: {}", paths.log_file().display());
    println!(
        "servers: {} registered, {} running, {} tools",
        v["servers"], v["running"], v["tools"]
    );
    let sessions = hub::query(&socket, "sessions")
        .ok()
        .and_then(|s| s["sessions"].as_array().cloned())
        .unwrap_or_default();
    println!("sessions: {}", sessions.len());
    for s in sessions {
        println!(
            "  #{} {} (pid {}, {})",
            s["id"],
            s["cwd"].as_str().unwrap_or("?"),
            s["ppid"],
            s["client"].as_str().unwrap_or("unknown client"),
        );
    }
    Ok(())
}

fn ago(secs: Option<u64>) -> String {
    let Some(t) = secs else {
        return "never".into();
    };
    let d = log::now_secs().saturating_sub(t);
    match d {
        0..60 => format!("{d}s ago"),
        60..3600 => format!("{}m ago", d / 60),
        3600..86400 => format!("{}h ago", d / 3600),
        _ => format!("{}d ago", d / 86400),
    }
}

fn mib(kib: Option<u64>) -> String {
    match kib {
        Some(k) => format!("{:.0} MB", k as f64 / 1024.0),
        None => "-".into(),
    }
}

/// The `servers` table.
pub fn render_servers(report: &Value) -> String {
    let mut rows = vec![[
        "NAME".to_string(),
        "STATE".into(),
        "PID".into(),
        "MEMORY".into(),
        "SESSIONS".into(),
        "LAST CALL".into(),
        "TOOLS".into(),
    ]];
    for s in report["servers"].as_array().into_iter().flatten() {
        let mut state = s["state"].as_str().unwrap_or("?").to_string();
        if let Some(ms) = s["backoffMs"].as_u64() {
            state = format!("backoff {:.1}s", ms as f64 / 1000.0);
        }
        rows.push([
            s["name"].as_str().unwrap_or("?").to_string(),
            state,
            s["pid"].as_u64().map(|p| p.to_string()).unwrap_or("-".into()),
            mib(s["rssKiB"].as_u64()),
            s["sessions"].as_u64().unwrap_or(0).to_string(),
            ago(s["lastCall"].as_u64()),
            match s["tools"].as_u64() {
                Some(n) => n.to_string(),
                None => "?".into(),
            },
        ]);
    }
    let mut widths = [0usize; 7];
    for r in &rows {
        for (i, c) in r.iter().enumerate() {
            widths[i] = widths[i].max(c.len());
        }
    }
    let mut out = String::new();
    for r in &rows {
        let line: Vec<String> = r
            .iter()
            .enumerate()
            .map(|(i, c)| format!("{c:<w$}", w = widths[i]))
            .collect();
        out.push_str(line.join("  ").trim_end());
        out.push('\n');
    }
    for s in report["servers"].as_array().into_iter().flatten() {
        if let Some(e) = s["lastError"].as_str()
            && s["state"] != "running"
        {
            out.push_str(&format!(
                "{}: last error: {e}\n",
                s["name"].as_str().unwrap_or("?")
            ));
        }
    }
    for s in report["skipped"].as_array().into_iter().flatten() {
        out.push_str(&format!(
            "{}: skipped: {}\n",
            s["name"].as_str().unwrap_or("?"),
            s["reason"].as_str().unwrap_or("")
        ));
    }
    out
}

pub fn servers(args: &[String]) -> Result<(), String> {
    let json_out = match args.first().map(String::as_str) {
        None => false,
        Some("--json") => true,
        Some(other) => return Err(format!("unknown option {other}\n{USAGE}")),
    };
    let paths = Paths::from_env();
    match hub::query(&paths.socket(), "servers") {
        Ok(report) => {
            if json_out {
                println!("{}", serde_json::to_string_pretty(&report).unwrap_or_default());
            } else {
                print!("{}", render_servers(&report));
            }
        }
        Err(_) => {
            let reg = registry::load(&paths.registry())?;
            if json_out {
                let list: Vec<Value> = reg.servers.iter().map(|s| s.to_value()).collect();
                println!(
                    "{}",
                    serde_json::to_string_pretty(&serde_json::json!({"hubRunning": false, "servers": list}))
                        .unwrap_or_default()
                );
                return Ok(());
            }
            println!("hub: not running; registry {}", paths::tilde(&paths.registry()));
            if reg.servers.is_empty() {
                println!("no servers registered (try `mcp-hub import --dry-run`)");
            }
            for s in &reg.servers {
                println!(
                    "  {:<20} {}  {}",
                    s.name,
                    if s.enabled { "stopped " } else { "disabled" },
                    s.command_line()
                );
            }
            for s in &reg.skipped {
                println!("  {}: skipped: {}", s.name, s.reason);
            }
        }
    }
    Ok(())
}

pub fn import(args: &[String]) -> Result<(), String> {
    import::run(args)
}

fn plist_path() -> PathBuf {
    paths::user_home()
        .join("Library/LaunchAgents")
        .join(format!("{}.plist", hub::LABEL))
}

fn xml_escape(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
}

pub fn install() -> Result<(), String> {
    if !Paths::is_default() {
        return Err("unset MCP_HUB_HOME and MCP_HUB_SOCKET_DIR to install the LaunchAgent".into());
    }
    let exe = std::env::current_exe()
        .and_then(|p| p.canonicalize())
        .map_err(|e| format!("can't find this binary: {e}"))?;
    let paths = Paths::from_env();
    fs::create_dir_all(&paths.logs)
        .map_err(|e| format!("can't create {}: {e}", paths.logs.display()))?;
    let plist = format!(
        r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>{label}</string>
  <key>ProgramArguments</key>
  <array><string>{exe}</string><string>daemon</string></array>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>{path}</string></dict>
  <key>WorkingDirectory</key><string>/</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardErrorPath</key><string>{log}</string>
</dict>
</plist>
"#,
        label = hub::LABEL,
        exe = xml_escape(&exe.display().to_string()),
        path = xml_escape(&paths::child_path()),
        log = xml_escape(&paths.log_file().display().to_string()),
    );
    let path = plist_path();
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)
            .map_err(|e| format!("can't create {}: {e}", parent.display()))?;
    }
    let domain = format!("gui/{}", sys::uid());
    // Replace a previous registration (say, from an older binary path).
    let _ = Command::new("launchctl")
        .args(["bootout", &format!("{domain}/{}", hub::LABEL)])
        .output();
    fs::write(&path, plist).map_err(|e| format!("can't write {}: {e}", path.display()))?;
    let out = Command::new("launchctl")
        .args(["bootstrap", &domain])
        .arg(&path)
        .output()
        .map_err(|e| format!("can't run launchctl: {e}"))?;
    if !out.status.success() {
        return Err(format!(
            "launchctl bootstrap failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        ));
    }
    println!(
        "installed {} (runs {} daemon)",
        path.display(),
        exe.display()
    );
    println!("logs: {}", paths.log_file().display());
    Ok(())
}

pub fn uninstall() -> Result<(), String> {
    let path = plist_path();
    let _ = Command::new("launchctl")
        .args(["bootout", &format!("gui/{}/{}", sys::uid(), hub::LABEL)])
        .output();
    if path.exists() {
        fs::remove_file(&path).map_err(|e| format!("can't remove {}: {e}", path.display()))?;
        println!("removed {}", path.display());
    } else {
        println!("the LaunchAgent wasn't installed");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn renders_the_servers_table() {
        let now = log::now_secs();
        let report = json!({
            "servers": [
                {"name": "blender", "state": "running", "pid": 42, "rssKiB": 204800,
                 "sessions": 3, "lastCall": now - 120, "tools": 12},
                {"name": "glab", "state": "backoff", "backoffMs": 1500, "pid": null,
                 "sessions": 0, "lastCall": null, "tools": null, "lastError": "exit 1"}
            ],
            "skipped": [{"name": "x", "reason": "mode \"per-session\" is not supported yet"}]
        });
        let text = render_servers(&report);
        let lines: Vec<&str> = text.lines().collect();
        assert!(lines[0].starts_with("NAME"));
        assert!(lines[1].contains("running") && lines[1].contains("200 MB") && lines[1].contains("2m ago"));
        assert!(lines[2].contains("backoff 1.5s") && lines[2].contains("never"));
        assert!(text.contains("glab: last error: exit 1"));
        assert!(text.contains("x: skipped:"));
    }
}
