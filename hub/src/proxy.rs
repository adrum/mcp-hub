//! The stdio MCP process an agent starts (`mcp-hub` with no arguments).
//! It relays lines between the agent and an MCP session on the hub, starts
//! the hub if it isn't running, and survives the hub restarting: it
//! reconnects, replays `initialize`, and answers requests that were in
//! flight with an error asking the agent to retry. From Porthole.
//!
//! On every connect it first tells the hub its working directory and pids
//! (`mcp-hub/context`).

use std::collections::HashSet;
use std::fs::{self, OpenOptions};
use std::io::{self, BufRead, Write};
use std::os::unix::net::UnixStream;
use std::os::unix::process::CommandExt;
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::mpsc::{self, Receiver, TryRecvError};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use tungstenite::{Message, WebSocket};

use crate::paths::{self, Paths};
use crate::session::CONTEXT_METHOD;
use crate::{hub, jsonrpc, sys, ws};

const REPLAY_ID: &str = "mcp-hub-relay-initialize";

/// The LaunchAgent plist, if `mcp-hub install` wrote one.
pub fn launch_agent_plist() -> Option<PathBuf> {
    let p = paths::user_home()
        .join("Library/LaunchAgents")
        .join(format!("{}.plist", hub::LABEL));
    p.is_file().then_some(p)
}

/// Start the hub: through launchd when it's installed there (and nothing
/// is overridden), otherwise as a detached process that exits when idle.
fn start_hub(paths: &Paths) {
    if Paths::is_default() && launch_agent_plist().is_some() {
        let kicked = Command::new("launchctl")
            .args(["kickstart", &format!("gui/{}/{}", sys::uid(), hub::LABEL)])
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status()
            .is_ok_and(|s| s.success());
        // A plist that launchd hasn't loaded can't be kickstarted: start
        // the hub directly instead.
        if kicked {
            return;
        }
    }
    let Ok(exe) = std::env::current_exe() else {
        return;
    };
    let _ = hub::prepare_dir(&paths.socket_dir);
    let _ = fs::create_dir_all(&paths.logs);
    let log = OpenOptions::new()
        .create(true)
        .append(true)
        .open(paths.log_file());
    let mut cmd = Command::new(exe);
    cmd.arg("daemon")
        .current_dir("/")
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(match log {
            Ok(f) => Stdio::from(f),
            Err(_) => Stdio::null(),
        });
    if std::env::var_os("MCP_HUB_IDLE_EXIT").is_none() {
        cmd.env("MCP_HUB_IDLE_EXIT", "900");
    }
    // SAFETY: setsid is async-signal-safe.
    unsafe {
        cmd.pre_exec(sys::detach_session);
    }
    if let Ok(mut child) = cmd.spawn() {
        // Reap it if it exits while we're still around.
        thread::spawn(move || {
            let _ = child.wait();
        });
    }
}

fn connect(paths: &Paths) -> io::Result<WebSocket<UnixStream>> {
    let socket = paths.socket();
    if let Ok(ws) = ws::connect(&socket, hub::MCP_PATH) {
        return Ok(ws);
    }
    start_hub(paths);
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        match ws::connect(&socket, hub::MCP_PATH) {
            Ok(ws) => return Ok(ws),
            Err(e) if Instant::now() >= deadline => {
                return Err(io::Error::other(format!(
                    "can't reach the mcp-hub daemon at {}: {e}",
                    socket.display()
                )));
            }
            Err(_) => thread::sleep(Duration::from_millis(100)),
        }
    }
}

fn write_line(out: &mut impl Write, line: &str) -> bool {
    out.write_all(line.as_bytes())
        .and_then(|_| out.write_all(b"\n"))
        .and_then(|_| out.flush())
        .is_ok()
}

fn error_reply(id: &Value, message: &str) -> String {
    jsonrpc::error(id, jsonrpc::INTERNAL_ERROR, message).to_string()
}

/// What the hub keeps about this session's agent.
fn context() -> Value {
    let cwd = std::env::current_dir()
        .map(|p| p.display().to_string())
        .ok();
    jsonrpc::notification(
        CONTEXT_METHOD,
        json!({"cwd": cwd, "pid": std::process::id(), "ppid": sys::parent_pid()}),
    )
}

pub fn run() -> io::Result<()> {
    let paths = Paths::from_env();
    let (tx, lines) = mpsc::channel::<Option<String>>();
    thread::spawn(move || {
        for line in io::stdin().lock().lines() {
            let Ok(line) = line else { break };
            if tx.send(Some(line)).is_err() {
                return;
            }
        }
        let _ = tx.send(None);
    });
    let mut stdout = io::stdout();
    let mut initialize: Option<String> = None;
    let mut in_flight: HashSet<String> = HashSet::new();
    let mut ids: Vec<Value> = Vec::new();
    let mut first = true;
    loop {
        let mut socket = match connect(&paths) {
            Ok(s) => s,
            Err(e) => {
                // Answer whatever is waiting, then try again for the next one.
                eprintln!("mcp-hub: {e}");
                match lines.recv() {
                    Ok(Some(line)) => {
                        if let Ok(msg) = serde_json::from_str::<Value>(&line)
                            && let Some(id) = msg.get("id").filter(|_| msg.get("method").is_some())
                        {
                            write_line(
                                &mut stdout,
                                &error_reply(id, &format!("{e}. Check `mcp-hub status`.")),
                            );
                        }
                        continue;
                    }
                    _ => return Ok(()),
                }
            }
        };
        if socket.send(Message::text(context().to_string())).is_err() {
            thread::sleep(Duration::from_millis(200));
            continue;
        }
        if !first {
            // A new hub session: re-run initialize, and fail what was lost.
            if let Some(init) = &initialize
                && let Ok(mut msg) = serde_json::from_str::<Value>(init)
            {
                msg["id"] = json!(REPLAY_ID);
                let _ = socket.send(Message::text(msg.to_string()));
                let _ = socket.send(Message::text(
                    jsonrpc::notification("notifications/initialized", json!({})).to_string(),
                ));
            }
            for id in ids.drain(..) {
                if in_flight.remove(&id.to_string()) {
                    write_line(
                        &mut stdout,
                        &error_reply(
                            &id,
                            "the mcp-hub daemon restarted while this ran; retry the call",
                        ),
                    );
                }
            }
            in_flight.clear();
        }
        first = false;
        match relay(
            &mut socket,
            &lines,
            &mut stdout,
            &mut initialize,
            &mut in_flight,
            &mut ids,
        ) {
            Relay::InputEnded => {
                let _ = socket.close(None);
                let _ = socket.flush();
                return Ok(());
            }
            Relay::HubGone => continue,
        }
    }
}

enum Relay {
    InputEnded,
    HubGone,
}

fn relay(
    socket: &mut WebSocket<UnixStream>,
    lines: &Receiver<Option<String>>,
    stdout: &mut impl Write,
    initialize: &mut Option<String>,
    in_flight: &mut HashSet<String>,
    ids: &mut Vec<Value>,
) -> Relay {
    let _ = socket
        .get_mut()
        .set_read_timeout(Some(Duration::from_millis(20)));
    loop {
        loop {
            match lines.try_recv() {
                Ok(Some(line)) => {
                    if line.trim().is_empty() {
                        continue;
                    }
                    if let Ok(msg) = serde_json::from_str::<Value>(&line)
                        && msg.get("method").is_some()
                        && let Some(id) = msg.get("id")
                    {
                        if msg.get("method").and_then(Value::as_str) == Some("initialize") {
                            *initialize = Some(line.clone());
                        }
                        in_flight.insert(id.to_string());
                        ids.push(id.clone());
                    }
                    if socket.send(Message::text(line)).is_err() {
                        return Relay::HubGone;
                    }
                }
                Ok(None) | Err(TryRecvError::Disconnected) => return Relay::InputEnded,
                Err(TryRecvError::Empty) => break,
            }
        }
        match socket.read() {
            Ok(Message::Text(t)) => {
                let text = t.as_str();
                if let Ok(msg) = serde_json::from_str::<Value>(text)
                    && msg.get("method").is_none()
                    && let Some(id) = msg.get("id")
                {
                    if id == REPLAY_ID {
                        continue;
                    }
                    in_flight.remove(&id.to_string());
                    ids.retain(|i| i != id);
                }
                if !write_line(stdout, text) {
                    return Relay::InputEnded;
                }
            }
            Ok(Message::Close(_)) => return Relay::HubGone,
            Ok(_) => {}
            Err(tungstenite::Error::Io(e))
                if matches!(
                    e.kind(),
                    io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut
                ) => {}
            Err(_) => return Relay::HubGone,
        }
    }
}
