//! Keeps the panel in step with the hub: on one control connection, ask for
//! the hub's status and its servers every two seconds, and retry every two
//! seconds while the hub isn't running.

use std::io;
use std::os::unix::net::UnixStream;
use std::thread;
use std::time::Duration;

use mcp_hub::paths::Paths;
use mcp_hub::{hub, ws};
use serde_json::{Value, json};
use tungstenite::{Message, WebSocket};

const EVERY: Duration = Duration::from_secs(2);

/// What the panel shows about the hub.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct HubStatus {
    pub running: bool,
    pub version: String,
    pub pid: u64,
    pub sessions: u64,
    pub tools: u64,
    pub skills: u64,
    pub servers: Vec<ServerRow>,
    /// Registry entries the hub won't run: (name, why).
    pub skipped: Vec<(String, String)>,
}

impl HubStatus {
    pub fn running_servers(&self) -> usize {
        self.servers.iter().filter(|s| s.pid.is_some()).count()
    }

    pub fn server(&self, name: &str) -> Option<&ServerRow> {
        self.servers.iter().find(|s| s.name == name)
    }
}

/// One registered server, as the hub reports it.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct ServerRow {
    pub name: String,
    /// disabled, stopped, starting, running, backoff or failed.
    pub state: String,
    pub pid: Option<u64>,
    pub rss_kib: Option<u64>,
    pub sessions: u64,
    pub in_flight: u64,
    /// Unix seconds.
    pub last_call: Option<u64>,
    pub restarts: u64,
    pub last_error: Option<String>,
    /// None until the hub has learned the server's tools.
    pub tools: Option<u64>,
}

fn parse(status: &Value, servers: &Value) -> HubStatus {
    let s = |v: &Value, k: &str| v.get(k).and_then(Value::as_str).unwrap_or_default().to_string();
    let n = |v: &Value, k: &str| v.get(k).and_then(Value::as_u64).unwrap_or(0);
    let list = |k: &str| servers.get(k).and_then(Value::as_array).cloned().unwrap_or_default();
    HubStatus {
        running: true,
        version: s(status, "hub"),
        pid: n(status, "pid"),
        sessions: n(status, "sessions"),
        tools: n(status, "tools"),
        skills: n(status, "skills"),
        servers: list("servers")
            .iter()
            .map(|v| ServerRow {
                name: s(v, "name"),
                state: s(v, "state"),
                pid: v.get("pid").and_then(Value::as_u64),
                rss_kib: v.get("rssKiB").and_then(Value::as_u64),
                sessions: n(v, "sessions"),
                in_flight: n(v, "inFlight"),
                last_call: v.get("lastCall").and_then(Value::as_u64),
                restarts: n(v, "restarts"),
                last_error: v.get("lastError").and_then(Value::as_str).map(String::from),
                tools: v.get("tools").and_then(Value::as_u64),
            })
            .collect(),
        skipped: list("skipped")
            .iter()
            .map(|v| (s(v, "name"), s(v, "reason")))
            .collect(),
    }
}

/// Watch the hub forever, calling `publish` with each status that differs
/// from the last.
pub fn run(publish: impl Fn(HubStatus) + Send + 'static) {
    thread::spawn(move || {
        let socket = Paths::from_env().socket();
        let mut last: Option<HubStatus> = None;
        let mut emit = |status: HubStatus| {
            if last.as_ref() != Some(&status) {
                last = Some(status.clone());
                publish(status);
            }
        };
        loop {
            if watch_once(&socket, &mut emit).is_err() {
                emit(HubStatus::default());
            }
            thread::sleep(EVERY);
        }
    });
}

fn ask(socket: &mut WebSocket<UnixStream>, id: u64, method: &str) -> io::Result<Value> {
    socket
        .send(Message::text(
            json!({"jsonrpc": "2.0", "id": id, "method": method}).to_string(),
        ))
        .map_err(io::Error::other)?;
    loop {
        let Message::Text(text) = socket.read().map_err(io::Error::other)? else {
            continue;
        };
        let Ok(msg) = serde_json::from_str::<Value>(text.as_str()) else {
            continue;
        };
        if msg.get("id").and_then(Value::as_u64) != Some(id) {
            continue;
        }
        return msg
            .get("result")
            .cloned()
            .ok_or_else(|| io::Error::other(format!("{method} failed")));
    }
}

fn watch_once(socket: &std::path::Path, emit: &mut impl FnMut(HubStatus)) -> io::Result<()> {
    let mut ws = ws::connect(socket, hub::CONTROL_PATH)?;
    let mut id = 0;
    loop {
        id += 2;
        let status = ask(&mut ws, id, "status")?;
        let servers = ask(&mut ws, id + 1, "servers")?;
        emit(parse(&status, &servers));
        thread::sleep(EVERY);
    }
}
