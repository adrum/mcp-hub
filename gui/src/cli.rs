//! The app is a thin wrapper over the `mcp-hub` CLI: it reads
//! `mcp-hub status --watch --json` for everything it shows, and runs
//! `mcp-hub --json <command>` for everything it does. No hub logic lives
//! here.

use std::io::{BufRead, BufReader, Write};
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::thread;
use std::time::Duration;

use serde_json::Value;

/// The `mcp-hub` binary: `$MCP_HUB_BIN`, next to this app (inside the
/// bundle, or in the same build folder), on PATH, or a usual install
/// location.
pub fn binary() -> Option<PathBuf> {
    if let Some(p) = std::env::var_os("MCP_HUB_BIN").map(PathBuf::from).filter(|p| p.is_file()) {
        return Some(p);
    }
    if let Ok(exe) = std::env::current_exe()
        && let Some(dir) = exe.parent()
    {
        let beside = dir.join("mcp-hub");
        if beside.is_file() {
            return Some(beside);
        }
    }
    if let Some(path) = std::env::var_os("PATH") {
        for dir in std::env::split_paths(&path) {
            let p = dir.join("mcp-hub");
            if p.is_file() {
                return Some(p);
            }
        }
    }
    let home = std::env::var_os("HOME").map(PathBuf::from).unwrap_or_default();
    [
        home.join(".local/bin/mcp-hub"),
        PathBuf::from("/opt/homebrew/bin/mcp-hub"),
        PathBuf::from("/usr/local/bin/mcp-hub"),
    ]
    .into_iter()
    .find(|p| p.is_file())
}

/// Run `mcp-hub --json <args>` and return what it printed. A printed
/// `{"error": ...}` (or a failure to run) is an Err with the message.
pub fn run(args: &[String]) -> Result<Value, String> {
    let bin = binary().ok_or("Can't find the mcp-hub command")?;
    let out = Command::new(&bin)
        .arg("--json")
        .args(args)
        .stdin(Stdio::null())
        .output()
        .map_err(|e| format!("can't run {}: {e}", bin.display()))?;
    let text = String::from_utf8_lossy(&out.stdout);
    let value: Value = serde_json::from_str(text.trim()).unwrap_or(Value::Null);
    if let Some(e) = value.get("error").and_then(Value::as_str) {
        return Err(e.to_string());
    }
    if !out.status.success() {
        let err = String::from_utf8_lossy(&out.stderr).trim().to_string();
        return Err(if err.is_empty() { "mcp-hub failed".into() } else { err });
    }
    Ok(value)
}

/// The message an edit printed, or a fallback.
pub fn message(v: &Value, fallback: &str) -> String {
    v.get("message").and_then(Value::as_str).unwrap_or(fallback).to_string()
}

/// Follow `mcp-hub status --watch --json` forever, calling `publish` with
/// each snapshot; restart it if it stops.
pub fn watch(publish: impl Fn(Value) + Send + 'static) {
    thread::spawn(move || {
        loop {
            if let Some(bin) = binary()
                && let Ok(mut child) = Command::new(&bin)
                    .args(["status", "--watch", "--json"])
                    .stdin(Stdio::null())
                    .stdout(Stdio::piped())
                    .stderr(Stdio::null())
                    .spawn()
            {
                if let Some(out) = child.stdout.take() {
                    for line in BufReader::new(out).lines() {
                        let Ok(line) = line else { break };
                        if let Ok(v) = serde_json::from_str::<Value>(&line) {
                            publish(v);
                        }
                    }
                }
                let _ = child.kill();
                let _ = child.wait();
            }
            thread::sleep(Duration::from_secs(2));
        }
    });
}

pub fn copy_to_clipboard(text: &str) -> Result<(), String> {
    let mut child = Command::new("/usr/bin/pbcopy")
        .stdin(Stdio::piped())
        .spawn()
        .map_err(|e| format!("can't copy: {e}"))?;
    child
        .stdin
        .take()
        .ok_or("can't copy")?
        .write_all(text.as_bytes())
        .map_err(|e| format!("can't copy: {e}"))?;
    child.wait().map_err(|e| format!("can't copy: {e}"))?;
    Ok(())
}

/// Open a file: in Console for logs, else in the default text editor.
pub fn open(path: &str, console: bool) -> Result<(), String> {
    let mut cmd = Command::new("/usr/bin/open");
    if console {
        cmd.args(["-a", "Console"]);
    } else {
        cmd.arg("-t");
    }
    let status = cmd.arg(path).status().map_err(|e| e.to_string())?;
    if status.success() { Ok(()) } else { Err(format!("can't open {path}")) }
}

/// Show a file or folder in Finder.
pub fn reveal(path: &str) -> Result<(), String> {
    let status = Command::new("/usr/bin/open").arg("-R").arg(path).status().map_err(|e| e.to_string())?;
    if status.success() { Ok(()) } else { Err(format!("can't show {path} in Finder")) }
}

/// Quote a word for a shell, only when it needs it.
pub fn quote(word: &str) -> String {
    if !word.is_empty()
        && word
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || "-_./:=@+,%".contains(c))
    {
        word.to_string()
    } else {
        format!("'{}'", word.replace('\'', "'\\''"))
    }
}

// MARK: reading snapshots

pub fn s<'a>(v: &'a Value, path: &[&str]) -> &'a str {
    get(v, path).as_str().unwrap_or("")
}

pub fn n(v: &Value, path: &[&str]) -> u64 {
    get(v, path).as_u64().unwrap_or(0)
}

pub fn b(v: &Value, path: &[&str]) -> bool {
    get(v, path).as_bool().unwrap_or(false)
}

pub fn list<'a>(v: &'a Value, path: &[&str]) -> &'a [Value] {
    get(v, path).as_array().map(Vec::as_slice).unwrap_or(&[])
}

pub fn get<'a>(v: &'a Value, path: &[&str]) -> &'a Value {
    let mut cur = v;
    for k in path {
        cur = cur.get(k).unwrap_or(&Value::Null);
    }
    cur
}
