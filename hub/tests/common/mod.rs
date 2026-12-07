//! Shared helpers for the end-to-end tests: a real `mcp-hub daemon` on a
//! temporary socket and home, real shims as sessions, and the fake server.

#![allow(dead_code)]

use std::fs;
use std::io::{BufRead, BufReader, Write};
use std::path::PathBuf;
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{self, Receiver};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};

pub const HUB: &str = env!("CARGO_BIN_EXE_mcp-hub");
pub const FAKE: &str = env!("CARGO_BIN_EXE_mcp-hub-fake-server");
pub const TIMEOUT: Duration = Duration::from_secs(20);

pub struct Env {
    pub root: PathBuf,
    daemon: Option<Child>,
}

impl Env {
    pub fn new(tag: &str) -> Env {
        let root = PathBuf::from(format!("/tmp/mcphub-t{}-{tag}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(root.join("home")).unwrap();
        Env { root, daemon: None }
    }

    pub fn home(&self) -> PathBuf {
        self.root.join("home")
    }

    pub fn socket_dir(&self) -> PathBuf {
        self.root.join("sock")
    }

    pub fn envs(&self, cmd: &mut Command) {
        cmd.env("MCP_HUB_HOME", self.home())
            .env("MCP_HUB_SOCKET_DIR", self.socket_dir())
            .env("MCP_HUB_LOG_DIR", self.root.join("logs"))
            .env("MCP_HUB_PRIME_WAIT_SECS", "15")
            .env_remove("MCP_HUB_IDLE_EXIT");
    }

    /// A registry entry running the fake server.
    pub fn fake(&self, name: &str, tools: &[&str]) -> Value {
        json!({
            "name": name,
            "command": FAKE,
            "args": ["--name", name, "--tools", tools.join(","),
                     "--instructions", format!("Instructions for {name}."),
                     "--spawn-log", self.spawn_log(name).display().to_string()],
        })
    }

    pub fn spawn_log(&self, name: &str) -> PathBuf {
        self.root.join(format!("spawns-{name}.log"))
    }

    /// Pids the fake server `name` started as.
    pub fn spawns(&self, name: &str) -> Vec<u32> {
        fs::read_to_string(self.spawn_log(name))
            .unwrap_or_default()
            .lines()
            .filter_map(|l| l.trim().parse().ok())
            .collect()
    }

    pub fn write_registry(&self, servers: Vec<Value>) {
        self.write_registry_doc(json!({"servers": servers}));
    }

    pub fn write_registry_doc(&self, doc: Value) {
        let path = self.home().join("servers.json");
        let tmp = self.home().join("servers.json.tmp");
        fs::write(&tmp, serde_json::to_string_pretty(&doc).unwrap()).unwrap();
        fs::rename(tmp, path).unwrap();
    }

    /// A fake server entry with extra command-line options.
    pub fn fake_with(&self, name: &str, tools: &[&str], extra: &[&str]) -> Value {
        let mut entry = self.fake(name, tools);
        let args = entry["args"].as_array_mut().unwrap();
        for a in extra {
            args.push(json!(a));
        }
        entry
    }

    pub fn start_daemon(&mut self) {
        let log = fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(self.root.join("daemon.log"))
            .unwrap();
        let mut cmd = Command::new(HUB);
        cmd.arg("daemon")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::from(log));
        self.envs(&mut cmd);
        self.daemon = Some(cmd.spawn().expect("start daemon"));
        let socket = self.socket_dir().join("hub.sock");
        wait_for(
            || std::os::unix::net::UnixStream::connect(&socket).is_ok(),
            "the daemon's socket",
        );
    }

    /// SIGTERM the daemon and wait for it (it stops its servers first).
    pub fn stop_daemon(&mut self) {
        if let Some(mut d) = self.daemon.take() {
            mcp_hub::sys::signal_pid(d.id(), mcp_hub::sys::SIGTERM);
            let deadline = Instant::now() + TIMEOUT;
            while Instant::now() < deadline {
                if let Ok(Some(_)) = d.try_wait() {
                    return;
                }
                thread::sleep(Duration::from_millis(25));
            }
            let _ = d.kill();
            let _ = d.wait();
            panic!("the daemon didn't exit on SIGTERM\n{}", self.log());
        }
    }

    pub fn shim(&self) -> Shim {
        let mut cmd = Command::new(HUB);
        cmd.current_dir(&self.root)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit());
        self.envs(&mut cmd);
        // If a shim ever has to start a hub of its own (it shouldn't here),
        // that hub leaves soon instead of lingering.
        cmd.env("MCP_HUB_IDLE_EXIT", "5");
        let mut child = cmd.spawn().expect("start shim");
        let stdin = child.stdin.take().unwrap();
        let stdout = child.stdout.take().unwrap();
        let (tx, rx) = mpsc::channel();
        thread::spawn(move || {
            for line in BufReader::new(stdout).lines() {
                let Ok(line) = line else { break };
                if let Ok(v) = serde_json::from_str::<Value>(&line)
                    && tx.send(v).is_err()
                {
                    break;
                }
            }
        });
        Shim {
            child,
            stdin,
            rx,
            seen: Vec::new(),
            next_id: 100,
        }
    }

    pub fn control(&self, method: &str) -> Value {
        mcp_hub::hub::query(&self.socket_dir().join("hub.sock"), method).expect("control query")
    }

    pub fn server_state(&self, name: &str) -> Value {
        let report = self.control("servers");
        report["servers"]
            .as_array()
            .unwrap()
            .iter()
            .find(|s| s["name"] == name)
            .cloned()
            .unwrap_or(Value::Null)
    }

    pub fn log(&self) -> String {
        fs::read_to_string(self.root.join("daemon.log")).unwrap_or_default()
    }
}

impl Drop for Env {
    fn drop(&mut self) {
        if let Some(mut d) = self.daemon.take() {
            mcp_hub::sys::signal_pid(d.id(), mcp_hub::sys::SIGTERM);
            let deadline = Instant::now() + Duration::from_secs(10);
            while Instant::now() < deadline {
                if let Ok(Some(_)) = d.try_wait() {
                    break;
                }
                thread::sleep(Duration::from_millis(25));
            }
            let _ = d.kill();
            let _ = d.wait();
        }
        if !thread::panicking() {
            let _ = fs::remove_dir_all(&self.root);
        } else {
            eprintln!("--- daemon log ({}) ---\n{}", self.root.display(), self.log());
        }
    }
}

pub fn wait_for(mut ok: impl FnMut() -> bool, what: &str) {
    let deadline = Instant::now() + TIMEOUT;
    while Instant::now() < deadline {
        if ok() {
            return;
        }
        thread::sleep(Duration::from_millis(25));
    }
    panic!("timed out waiting for {what}");
}

pub struct Shim {
    child: Child,
    stdin: ChildStdin,
    rx: Receiver<Value>,
    /// Messages received but not yet consumed.
    pub seen: Vec<Value>,
    next_id: i64,
}

impl Shim {
    pub fn send(&mut self, msg: Value) {
        writeln!(self.stdin, "{msg}").unwrap();
        self.stdin.flush().unwrap();
    }

    /// The first message matching `pred` (received earlier or within the
    /// timeout); it's consumed.
    pub fn take(&mut self, pred: impl Fn(&Value) -> bool, timeout: Duration) -> Option<Value> {
        if let Some(i) = self.seen.iter().position(&pred) {
            return Some(self.seen.remove(i));
        }
        let deadline = Instant::now() + timeout;
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            match self.rx.recv_timeout(left) {
                Ok(v) if pred(&v) => return Some(v),
                Ok(v) => self.seen.push(v),
                Err(_) => return None,
            }
        }
    }

    pub fn response(&mut self, id: &Value) -> Value {
        let id = id.clone();
        self.take(
            |m| m.get("id") == Some(&id) && m.get("method").is_none(),
            TIMEOUT,
        )
        .unwrap_or_else(|| panic!("no response to id {id}"))
    }

    pub fn request(&mut self, method: &str, params: Value) -> Value {
        self.next_id += 1;
        let id = json!(self.next_id);
        self.send(json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params}));
        self.response(&id)
    }

    pub fn initialize(&mut self) -> Value {
        let r = self.request(
            "initialize",
            json!({"protocolVersion": "2025-06-18", "capabilities": {"roots": {}},
                   "clientInfo": {"name": "test", "version": "0"}}),
        );
        self.send(json!({"jsonrpc": "2.0", "method": "notifications/initialized"}));
        r
    }

    pub fn tool_names(&mut self) -> Vec<String> {
        let r = self.request("tools/list", json!({}));
        r["result"]["tools"]
            .as_array()
            .expect("tools")
            .iter()
            .map(|t| t["name"].as_str().unwrap().to_string())
            .collect()
    }

    pub fn call(&mut self, tool: &str, args: Value) -> Value {
        self.request("tools/call", json!({"name": tool, "arguments": args}))
    }
}

impl Drop for Shim {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

pub fn text(resp: &Value) -> String {
    resp["result"]["content"][0]["text"]
        .as_str()
        .unwrap_or_else(|| panic!("no text in {resp}"))
        .to_string()
}

pub fn is_error(resp: &Value) -> bool {
    resp.get("error").is_some() || resp["result"]["isError"] == true
}

