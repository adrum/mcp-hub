//! What the panel does: start the hub, keep it running at login, connect
//! Claude Code, import its servers, and edit the registry (servers.json).
//!
//! The registry is the hub's only input: the hub re-reads it on its own, so
//! every edit here takes effect without telling the hub anything.

use std::fs::{self, OpenOptions};
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};

use mcp_hub::paths::{self, Paths};
use mcp_hub::registry::{self, ServerSpec};
use mcp_hub::{hub, proxy, sys};
use serde_json::{Value, json};

/// The name Claude Code knows the hub by.
const SERVER_NAME: &str = "mcp-hub";

/// The `mcp-hub` binary: `$MCP_HUB_BIN`, next to this app (inside the
/// bundle, or in the same cargo target folder), on PATH, or a usual install
/// location.
pub fn hub_binary() -> Option<PathBuf> {
    if let Some(p) = std::env::var_os("MCP_HUB_BIN")
        .map(PathBuf::from)
        .filter(|p| p.is_file())
    {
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
    [
        paths::user_home().join(".local/bin/mcp-hub"),
        PathBuf::from("/opt/homebrew/bin/mcp-hub"),
        PathBuf::from("/usr/local/bin/mcp-hub"),
    ]
    .into_iter()
    .find(|p| p.is_file())
}

fn need_hub_binary() -> Result<PathBuf, String> {
    hub_binary().ok_or_else(|| "Can't find the mcp-hub binary".to_string())
}

fn run(program: &Path, args: &[&str]) -> Result<String, String> {
    let out = Command::new(program)
        .args(args)
        .stdin(Stdio::null())
        .output()
        .map_err(|e| format!("can't run {}: {e}", program.display()))?;
    let text = format!(
        "{}{}",
        String::from_utf8_lossy(&out.stdout),
        String::from_utf8_lossy(&out.stderr)
    );
    if out.status.success() {
        Ok(text.trim().to_string())
    } else {
        Err(text.trim().to_string())
    }
}

// MARK: the hub

/// Start the hub now: through launchd when it's installed there, otherwise
/// as a detached `mcp-hub daemon` that keeps running after this app quits.
pub fn start_hub() -> Result<String, String> {
    let bin = need_hub_binary()?;
    if Paths::is_default()
        && let Some(plist) = proxy::launch_agent_plist()
    {
        let launchctl = Path::new("/bin/launchctl");
        let uid = sys::uid();
        if run(launchctl, &["kickstart", &format!("gui/{uid}/{}", hub::LABEL)]).is_ok() {
            return Ok("Started the hub".into());
        }
        // launchd hasn't loaded the agent: loading it starts the hub, as
        // RunAtLoad says.
        let plist = plist.display().to_string();
        if run(launchctl, &["bootstrap", &format!("gui/{uid}"), &plist]).is_ok() {
            return Ok("Started the hub".into());
        }
    }
    let paths = Paths::from_env();
    let _ = fs::create_dir_all(&paths.logs);
    let log = OpenOptions::new()
        .create(true)
        .append(true)
        .open(paths.log_file());
    let mut cmd = Command::new(&bin);
    cmd.arg("daemon")
        .current_dir("/")
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(match log {
            Ok(f) => Stdio::from(f),
            Err(_) => Stdio::null(),
        });
    // SAFETY: setsid is async-signal-safe.
    unsafe {
        cmd.pre_exec(sys::detach_session);
    }
    let mut child = cmd.spawn().map_err(|e| format!("can't start the hub: {e}"))?;
    std::thread::spawn(move || {
        let _ = child.wait();
    });
    Ok("Started the hub".into())
}

pub fn launch_agent_installed() -> bool {
    proxy::launch_agent_plist().is_some()
}

/// Turn "keep the hub running" (the LaunchAgent) on or off.
pub fn set_launch_agent(on: bool) -> Result<String, String> {
    if !Paths::is_default() {
        return Err("Unset MCP_HUB_HOME and MCP_HUB_SOCKET_DIR to install the LaunchAgent".into());
    }
    let bin = need_hub_binary()?;
    if on {
        run(&bin, &["install"])?;
        Ok("The hub now starts at login and restarts if it stops".into())
    } else {
        run(&bin, &["uninstall"])?;
        Ok("The hub no longer starts at login".into())
    }
}

// MARK: Claude Code

fn claude() -> Option<PathBuf> {
    let home = paths::user_home();
    let mut candidates = vec![home.join(".local/bin/claude"), home.join(".claude/local/claude")];
    if let Some(path) = std::env::var_os("PATH") {
        candidates.extend(std::env::split_paths(&path).map(|d| d.join("claude")));
    }
    candidates.push(PathBuf::from("/opt/homebrew/bin/claude"));
    candidates.push(PathBuf::from("/usr/local/bin/claude"));
    candidates.into_iter().find(|p| p.is_file())
}

/// Whether Claude Code is installed: a quick look for its CLI.
pub fn claude_installed() -> bool {
    claude().is_some()
}

/// Whether Claude Code has the hub as a server (None: no Claude Code).
/// `claude mcp get` checks the server's health, so this can take a while.
pub fn claude_configured() -> Option<bool> {
    let cli = claude()?;
    Some(run(&cli, &["mcp", "get", SERVER_NAME]).is_ok())
}

/// Add the hub to Claude Code for every project. Only when the person asks:
/// this is the one place the app changes Claude Code's settings.
pub fn add_to_claude() -> Result<String, String> {
    let bin = need_hub_binary()?.display().to_string();
    let cli = claude().ok_or("Claude Code isn't installed")?;
    run(&cli, &["mcp", "add", "--scope", "user", SERVER_NAME, "--", &bin])?;
    Ok("Added mcp-hub to Claude Code for all your projects".into())
}

/// Copy Claude Code's user-scope stdio servers into the registry
/// (`mcp-hub import`), and put the `claude mcp` commands that finish the
/// switch on the clipboard. Claude Code's own settings aren't changed.
pub fn import_from_claude() -> Result<String, String> {
    let bin = need_hub_binary()?;
    let out = run(&bin, &["import"])?;
    let commands: Vec<&str> = out
        .lines()
        .map(str::trim)
        .filter(|l| l.starts_with("claude mcp "))
        .collect();
    let added = out
        .lines()
        .filter(|l| l.trim_start().starts_with("+ "))
        .count();
    let what = match added {
        0 => "Nothing new to import".to_string(),
        1 => "Imported 1 server".to_string(),
        n => format!("Imported {n} servers"),
    };
    if commands.is_empty() {
        return Ok(what);
    }
    copy_to_clipboard(&(commands.join("\n") + "\n"))?;
    Ok(format!(
        "{what}. The claude mcp commands that switch Claude Code over are on your clipboard."
    ))
}

// MARK: odds and ends

pub fn copy_to_clipboard(text: &str) -> Result<(), String> {
    use std::io::Write;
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

/// Open the hub's log in Console.
pub fn open_hub_log() -> Result<String, String> {
    let log = Paths::from_env().log_file();
    if !log.is_file() {
        return Err("No hub log yet".into());
    }
    run(Path::new("/usr/bin/open"), &["-a", "Console", &log.display().to_string()])?;
    Ok("Opened the hub log".into())
}

/// Open servers.json in the default text editor, for what the panel doesn't
/// edit (env, cwd, idle timeouts).
pub fn open_registry() -> Result<String, String> {
    let path = Paths::from_env().registry();
    if !path.is_file() {
        registry::write_doc(&path, &registry::doc(Vec::new()))?;
    }
    run(Path::new("/usr/bin/open"), &["-t", &path.display().to_string()])?;
    Ok("Opened servers.json".into())
}

/// Whether this copy runs from an app bundle (a release, not `cargo run`).
pub fn in_app_bundle() -> bool {
    std::env::current_exe().is_ok_and(|p| p.to_string_lossy().contains(".app/Contents/MacOS/"))
}

// MARK: the registry

/// What servers.json holds, for the panel.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Registry {
    pub servers: Vec<ServerSpec>,
    pub skills: Vec<SkillDir>,
    /// Why the file can't be read, when it can't.
    pub error: Option<String>,
}

#[derive(Clone, Debug, PartialEq)]
pub struct SkillDir {
    /// As written in servers.json.
    pub entry: String,
    /// The skills in it (folders with a SKILL.md); None when it's missing.
    pub skills: Option<usize>,
}

pub fn load_registry() -> Registry {
    let path = Paths::from_env().registry();
    match registry::load(&path) {
        Ok(reg) => {
            let base = path.parent().unwrap_or(Path::new("/")).to_path_buf();
            Registry {
                servers: reg.servers,
                skills: reg
                    .skill_dirs
                    .into_iter()
                    .map(|entry| {
                        let dir = registry::resolve_skill_dir(&entry, &base);
                        SkillDir {
                            skills: count_skills(&dir),
                            entry,
                        }
                    })
                    .collect(),
                error: None,
            }
        }
        Err(e) => Registry {
            error: Some(e),
            ..Registry::default()
        },
    }
}

fn count_skills(dir: &Path) -> Option<usize> {
    let entries = fs::read_dir(dir).ok()?;
    Some(
        entries
            .flatten()
            .filter(|e| e.path().join("SKILL.md").is_file())
            .count(),
    )
}

/// Change servers.json's document with `f` and write it back. Refuses a
/// file it can't parse rather than overwrite it.
fn edit(f: impl FnOnce(&mut serde_json::Map<String, Value>) -> Result<(), String>) -> Result<(), String> {
    let path = Paths::from_env().registry();
    let text = registry::read_text(&path)?;
    let mut doc = if text.trim().is_empty() {
        registry::doc(Vec::new())
    } else {
        let v: Value = serde_json::from_str(&text)
            .map_err(|e| format!("servers.json isn't valid JSON ({e}). Fix it in a text editor first."))?;
        match v {
            Value::Object(_) => v,
            // A bare list of entries: keep them under "servers".
            Value::Array(a) => registry::doc(a),
            _ => return Err("servers.json must hold an object".into()),
        }
    };
    let Value::Object(map) = &mut doc else {
        unreachable!()
    };
    if !matches!(map.get("servers"), Some(Value::Array(_))) {
        map.insert("servers".into(), json!([]));
    }
    f(map)?;
    registry::write_doc(&path, &doc)
}

fn servers(map: &mut serde_json::Map<String, Value>) -> &mut Vec<Value> {
    match map.get_mut("servers") {
        Some(Value::Array(a)) => a,
        _ => unreachable!("edit() makes sure there's a list"),
    }
}

fn entry_name(v: &Value) -> Option<&str> {
    v.get("name").and_then(Value::as_str).map(str::trim)
}

pub fn set_enabled(name: &str, on: bool) -> Result<(), String> {
    edit(|map| {
        let entry = servers(map)
            .iter_mut()
            .find(|v| entry_name(v) == Some(name))
            .ok_or_else(|| format!("{name} isn't in servers.json"))?;
        entry["enabled"] = json!(on);
        Ok(())
    })
}

pub fn remove_server(name: &str) -> Result<String, String> {
    edit(|map| {
        let list = servers(map);
        let before = list.len();
        list.retain(|v| entry_name(v) != Some(name));
        if list.len() == before {
            return Err(format!("{name} isn't in servers.json"));
        }
        Ok(())
    })?;
    Ok(format!("Removed {name}"))
}

/// Register a server from a name and a command line.
pub fn add_server(name: &str, command_line: &str) -> Result<String, String> {
    let name = name.trim();
    if name.is_empty() {
        return Err("Give the server a name".into());
    }
    if !registry::valid_name(name) {
        return Err("Names may use only letters, digits, '_', '-' and '.'".into());
    }
    let words = split_command(command_line)?;
    let Some((command, args)) = words.split_first() else {
        return Err("Enter the command that starts the server".into());
    };
    let entry = json!({
        "name": name,
        "command": command,
        "args": args,
        "env": {},
        "enabled": true,
        "mode": registry::SHARED,
    });
    ServerSpec::from_value(&entry)?;
    edit(|map| {
        let list = servers(map);
        if list.iter().any(|v| entry_name(v) == Some(name)) {
            return Err(format!("There's already a server named {name}"));
        }
        list.push(entry);
        Ok(())
    })?;
    Ok(format!("Added {name}. It starts the first time an agent needs it."))
}

pub fn add_skill_dir(path: &str) -> Result<String, String> {
    let path = path.trim();
    if path.is_empty() {
        return Err("Enter a folder of skills".into());
    }
    let base = Paths::from_env().home;
    let dir = registry::resolve_skill_dir(path, &base);
    if !dir.is_dir() {
        return Err(format!("{} isn't a folder", paths::tilde(&dir)));
    }
    edit(|map| {
        let list = map
            .entry("skills")
            .or_insert_with(|| json!([]));
        let Value::Array(list) = list else {
            return Err("\"skills\" in servers.json isn't a list".into());
        };
        if list.iter().any(|v| v.as_str() == Some(path)) {
            return Err("That folder is already listed".into());
        }
        list.push(json!(path));
        Ok(())
    })?;
    Ok(match count_skills(&dir) {
        Some(0) | None => "Added the folder. It has no skills yet.".into(),
        Some(1) => "Added the folder with 1 skill".into(),
        Some(n) => format!("Added the folder with {n} skills"),
    })
}

pub fn remove_skill_dir(entry: &str) -> Result<String, String> {
    edit(|map| {
        let Some(Value::Array(list)) = map.get_mut("skills") else {
            return Err("No skill folders are listed".into());
        };
        list.retain(|v| {
            v.as_str()
                .or_else(|| v.get("path").and_then(Value::as_str))
                .map(str::trim)
                != Some(entry)
        });
        Ok(())
    })?;
    Ok("Removed the skill folder".into())
}

/// Split a command line into words as a POSIX shell would, for quotes and
/// backslashes only (no variables, globs or operators).
pub fn split_command(line: &str) -> Result<Vec<String>, String> {
    let mut words = Vec::new();
    let mut word = String::new();
    let mut in_word = false;
    let mut chars = line.trim().chars();
    while let Some(c) = chars.next() {
        match c {
            '\'' => {
                in_word = true;
                loop {
                    match chars.next() {
                        Some('\'') => break,
                        Some(c) => word.push(c),
                        None => return Err("A quote isn't closed".into()),
                    }
                }
            }
            '"' => {
                in_word = true;
                loop {
                    match chars.next() {
                        Some('"') => break,
                        Some('\\') => match chars.next() {
                            Some(c @ ('"' | '\\' | '$' | '`')) => word.push(c),
                            Some(c) => {
                                word.push('\\');
                                word.push(c);
                            }
                            None => return Err("A quote isn't closed".into()),
                        },
                        Some(c) => word.push(c),
                        None => return Err("A quote isn't closed".into()),
                    }
                }
            }
            '\\' => {
                in_word = true;
                if let Some(c) = chars.next() {
                    word.push(c);
                }
            }
            c if c.is_whitespace() => {
                if in_word {
                    words.push(std::mem::take(&mut word));
                    in_word = false;
                }
            }
            c => {
                in_word = true;
                word.push(c);
            }
        }
    }
    if in_word {
        words.push(word);
    }
    Ok(words)
}

#[cfg(test)]
mod tests {
    use super::split_command;

    #[test]
    fn splits_like_a_shell() {
        assert_eq!(
            split_command("uv run --directory '/a b/c' blender-mcp").unwrap(),
            ["uv", "run", "--directory", "/a b/c", "blender-mcp"]
        );
        assert_eq!(
            split_command(r#"npx -y "@scope/pkg" a\ b "q\"x" ''"#).unwrap(),
            ["npx", "-y", "@scope/pkg", "a b", "q\"x", ""]
        );
        assert_eq!(split_command("   ").unwrap(), Vec::<String>::new());
        assert!(split_command("echo 'open").is_err());
    }
}
