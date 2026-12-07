//! The supervisor for one registered server: starts it as a child over
//! stdio (newline-delimited JSON-RPC), runs the MCP handshake once, and
//! shares it across sessions.
//!
//! - Calls from sessions get fresh numeric ids on the way in, so calls
//!   from many sessions never collide; replies get the session's id back.
//!   Progress tokens are rewritten the same way.
//! - A crash fails the calls in flight and restarts the server after an
//!   exponential backoff. After `MAX_RESTARTS` crashes in a row it stays
//!   down until the next call.
//! - It stops after its idle timeout with nothing in flight.
//! - Each child leads its own process group, so stopping it also stops
//!   what a wrapper like `npx` or `uv run` started.

use std::collections::{HashMap, HashSet};
use std::io::{BufRead, BufReader, Write};
use std::path::PathBuf;
use std::os::unix::process::CommandExt;
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc;
use std::sync::{Arc, Condvar, Mutex, MutexGuard, Weak};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};

use crate::hub::Hub;
use crate::jsonrpc::{self, Kind};
use crate::registry::ServerSpec;
use crate::session::Session;
use crate::{cache, hlog, log, paths, skills, sys};

pub const BACKOFF_BASE: Duration = Duration::from_millis(500);
pub const BACKOFF_MAX: Duration = Duration::from_secs(30);
/// Crashes in a row before the hub stops restarting a server on its own.
pub const MAX_RESTARTS: u32 = 6;
/// A child that ran this long before crashing starts a fresh backoff.
pub const STABLE_AFTER: Duration = Duration::from_secs(60);
/// How long a server gets to start and answer `initialize` and `tools/list`.
pub const START_TIMEOUT: Duration = Duration::from_secs(60);
/// How long a call waits for a server that's starting or backing off.
pub const READY_WAIT: Duration = Duration::from_secs(90);
/// How long a stopped child gets to exit on SIGTERM before SIGKILL.
pub const STOP_GRACE: Duration = Duration::from_secs(3);
pub const PROTOCOL_VERSION: &str = "2025-06-18";
/// How long a session's read (a skill file, a directory) may take.
pub const READ_TIMEOUT: Duration = Duration::from_secs(120);

/// A JSON-RPC error from a child, or the hub's own reason a request failed
/// (with `INTERNAL_ERROR`).
#[derive(Clone, Debug, PartialEq)]
pub struct RpcError {
    pub code: i64,
    pub message: String,
}

impl RpcError {
    pub fn internal(message: impl Into<String>) -> RpcError {
        RpcError {
            code: jsonrpc::INTERNAL_ERROR,
            message: message.into(),
        }
    }
}

pub fn backoff(crashes: u32) -> Duration {
    let factor = 1u32 << crashes.saturating_sub(1).min(16);
    (BACKOFF_BASE * factor).min(BACKOFF_MAX)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Phase {
    Stopped,
    Starting,
    Running,
    /// Crashed; restarts at this instant.
    Backoff(Instant),
    /// Crashed too often; starts again only for a call.
    Failed,
}

enum Pending {
    /// A session's `tools/call`.
    Call {
        session: u64,
        orig_id: Value,
        token: Option<String>,
    },
    /// The hub's own request (`initialize`, `tools/list`, a skill read).
    Internal(mpsc::Sender<Result<Value, RpcError>>),
}

struct State {
    phase: Phase,
    /// Bumped on every start; ties threads and replies to one child.
    generation: u64,
    /// The generation whose child is alive.
    live: Option<u64>,
    child: Option<Child>,
    pid: Option<u32>,
    started_at: Option<Instant>,
    next_id: u64,
    pending: HashMap<u64, Pending>,
    /// Hub progress token → (session, the session's token).
    progress: HashMap<String, (u64, Value)>,
    last_used: Instant,
    last_call: Option<u64>,
    crashes: u32,
    restarts: u64,
    last_error: Option<String>,
    /// Connected sessions that have called this server.
    users: HashSet<u64>,
    priming: bool,
    prime_failed: bool,
}

struct Writer {
    generation: u64,
    stdin: ChildStdin,
}

pub struct Server {
    pub name: String,
    spec: Mutex<ServerSpec>,
    state: Mutex<State>,
    changed: Condvar,
    writer: Mutex<Option<Writer>>,
    info: Mutex<Option<cache::Entry>>,
    hub: Weak<Hub>,
    cache_dir: PathBuf,
}

/// Where a spec runs and what it's fingerprinted with.
struct Launch {
    cwd: PathBuf,
    path_env: String,
}

fn launch(spec: &ServerSpec) -> Launch {
    Launch {
        cwd: spec
            .cwd
            .as_ref()
            .map(PathBuf::from)
            .unwrap_or_else(paths::user_home),
        path_env: spec
            .env
            .get("PATH")
            .cloned()
            .unwrap_or_else(paths::child_path),
    }
}

impl Server {
    pub fn new(spec: ServerSpec, hub: Weak<Hub>, cache_dir: PathBuf) -> Arc<Server> {
        let l = launch(&spec);
        let fp = cache::fingerprint(&spec, &l.cwd, &l.path_env);
        let info = cache::load_valid(&cache_dir, &spec.name, &fp);
        Arc::new(Server {
            name: spec.name.clone(),
            spec: Mutex::new(spec),
            state: Mutex::new(State {
                phase: Phase::Stopped,
                generation: 0,
                live: None,
                child: None,
                pid: None,
                started_at: None,
                next_id: 1,
                pending: HashMap::new(),
                progress: HashMap::new(),
                last_used: Instant::now(),
                last_call: None,
                crashes: 0,
                restarts: 0,
                last_error: None,
                users: HashSet::new(),
                priming: false,
                prime_failed: false,
            }),
            changed: Condvar::new(),
            writer: Mutex::new(None),
            info: Mutex::new(info),
            hub,
            cache_dir,
        })
    }

    pub fn spec(&self) -> ServerSpec {
        self.spec.lock().unwrap().clone()
    }

    pub fn enabled(&self) -> bool {
        self.spec.lock().unwrap().enabled
    }

    /// The tools entry (live or cached) when there's a valid one.
    pub fn info(&self) -> Option<cache::Entry> {
        self.info.lock().unwrap().clone()
    }

    pub fn phase(&self) -> Phase {
        self.lock().phase
    }

    pub fn pid(&self) -> Option<u32> {
        self.lock().pid
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap()
    }

    fn hub(&self) -> Option<Arc<Hub>> {
        self.hub.upgrade()
    }

    /// True when the catalog needn't wait for this server: it has tools to
    /// show, or getting them failed, or it's disabled.
    pub fn ready_for_catalog(&self) -> bool {
        !self.enabled() || self.info().is_some() || self.lock().prime_failed
    }

    /// Apply an edited registry entry: restart with the new command line if
    /// it changed, and drop a cache entry that no longer matches.
    pub fn set_spec(&self, spec: ServerSpec) {
        let old = self.spec();
        if old == spec {
            return;
        }
        let relaunch = ServerSpec {
            enabled: true,
            idle_timeout_secs: 0,
            ..old.clone()
        } != ServerSpec {
            enabled: true,
            idle_timeout_secs: 0,
            ..spec.clone()
        };
        if relaunch || !spec.enabled {
            let why = if spec.enabled {
                "its registry entry changed"
            } else {
                "it was disabled"
            };
            self.stop(why, false);
        }
        let l = launch(&spec);
        let fp = cache::fingerprint(&spec, &l.cwd, &l.path_env);
        *self.spec.lock().unwrap() = spec;
        let mut info = self.info.lock().unwrap();
        if info.as_ref().map(|e| &e.fingerprint) != Some(&fp) {
            *info = cache::load_valid(&self.cache_dir, &self.name, &fp);
        }
        drop(info);
        let mut st = self.lock();
        st.prime_failed = false;
        st.crashes = 0;
        if st.phase == Phase::Failed {
            st.phase = Phase::Stopped;
        }
    }

    /// Start the server in the background to learn its tools, unless it's
    /// already starting or known.
    pub fn prime(self: &Arc<Self>) {
        if !self.enabled() || self.info().is_some() {
            return;
        }
        {
            let mut st = self.lock();
            if st.priming || st.prime_failed {
                return;
            }
            st.priming = true;
        }
        let server = self.clone();
        thread::spawn(move || {
            let res = server.ensure_running();
            {
                let mut st = server.lock();
                st.priming = false;
                if let Err(e) = &res {
                    st.prime_failed = true;
                    hlog!("[{}] couldn't list its tools: {e}", server.name);
                }
            }
            if let Some(hub) = server.hub() {
                hub.rebuild_catalog();
            }
        });
    }

    /// Wait until the server is running, starting it if needed.
    pub fn ensure_running(self: &Arc<Self>) -> Result<(), String> {
        if !self.enabled() {
            return Err(format!("{} is disabled in the mcp-hub registry", self.name));
        }
        let deadline = Instant::now() + READY_WAIT;
        let mut st = self.lock();
        loop {
            let now = Instant::now();
            match st.phase {
                Phase::Running => return Ok(()),
                Phase::Stopped | Phase::Failed => break,
                Phase::Backoff(until) if now >= until => break,
                Phase::Backoff(_) | Phase::Starting => {}
            }
            if now >= deadline {
                return Err(format!(
                    "{} didn't come up within {} s{}",
                    self.name,
                    READY_WAIT.as_secs(),
                    st.last_error
                        .as_ref()
                        .map(|e| format!(" (last error: {e})"))
                        .unwrap_or_default()
                ));
            }
            let mut wake = deadline;
            if let Phase::Backoff(until) = st.phase {
                wake = wake.min(until);
            }
            let wait = wake.saturating_duration_since(now).max(Duration::from_millis(1));
            st = self.changed.wait_timeout(st, wait).unwrap().0;
        }
        st.phase = Phase::Starting;
        st.generation += 1;
        let generation = st.generation;
        drop(st);
        self.changed.notify_all();
        match self.start(generation) {
            Ok(()) => Ok(()),
            Err(e) => {
                self.fail_start(generation, &e);
                Err(format!("{} failed to start: {e}", self.name))
            }
        }
    }

    fn start(self: &Arc<Self>, generation: u64) -> Result<(), String> {
        let spec = self.spec();
        let l = launch(&spec);
        let program = cache::resolve_command(&spec.command, &l.cwd, &l.path_env)
            .unwrap_or_else(|| PathBuf::from(&spec.command));
        let mut cmd = Command::new(&program);
        cmd.args(&spec.args)
            .envs(&spec.env)
            .env("PATH", &l.path_env)
            .current_dir(&l.cwd)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .process_group(0);
        let mut child = cmd
            .spawn()
            .map_err(|e| format!("can't run {}: {e}", spec.command_line()))?;
        let pid = child.id();
        let (Some(stdin), Some(stdout), Some(stderr)) =
            (child.stdin.take(), child.stdout.take(), child.stderr.take())
        else {
            sys::signal_group(pid, sys::SIGKILL);
            let _ = child.wait();
            return Err("no stdio pipes".into());
        };
        {
            let mut st = self.lock();
            if st.generation != generation || st.phase != Phase::Starting {
                drop(st);
                sys::signal_group(pid, sys::SIGKILL);
                let _ = child.wait();
                return Err("stopped while starting".into());
            }
            st.child = Some(child);
            st.pid = Some(pid);
            st.live = Some(generation);
            st.started_at = Some(Instant::now());
        }
        *self.writer.lock().unwrap() = Some(Writer { generation, stdin });
        hlog!("[{}] started pid {pid}: {}", self.name, spec.command_line());

        let reader = self.clone();
        thread::spawn(move || {
            let mut why = "closed its stdout".to_string();
            for line in BufReader::new(stdout).lines() {
                match line {
                    Ok(line) => reader.on_line(generation, &line),
                    Err(e) => {
                        why = format!("stdout read failed: {e}");
                        break;
                    }
                }
            }
            reader.on_exit(generation, &why);
        });
        let name = self.name.clone();
        thread::spawn(move || {
            for line in BufReader::new(stderr).lines() {
                let Ok(line) = line else { break };
                hlog!("[{name}] {line}");
            }
        });

        let init = self.request(
            generation,
            "initialize",
            json!({
                "protocolVersion": PROTOCOL_VERSION,
                // No roots: a shared server has no single project. Sampling
                // and elicitation go to the session whose call is running.
                "capabilities": {"sampling": {}, "elicitation": {}},
                "clientInfo": {"name": "mcp-hub", "version": crate::VERSION},
            }),
            START_TIMEOUT,
        )?;
        self.send(
            generation,
            &jsonrpc::notification("notifications/initialized", json!({})),
        )?;
        let tools = self.list_tools(generation)?;
        let skills = self.list_skills(generation, &init);
        let fp = cache::fingerprint(&spec, &l.cwd, &l.path_env);
        let entry = cache::Entry::from_initialize(fp, &init, tools, skills);
        if let Err(e) = cache::save(&self.cache_dir, &self.name, &entry) {
            hlog!("[{}] {e}", self.name);
        }
        let count = entry.tools.len();
        let skill_count = entry.skills.as_ref().map(Vec::len);
        *self.info.lock().unwrap() = Some(entry);
        {
            let mut st = self.lock();
            if st.live != Some(generation) || st.phase != Phase::Starting {
                return Err("exited during startup".into());
            }
            st.phase = Phase::Running;
            st.last_used = Instant::now();
            st.prime_failed = false;
        }
        self.changed.notify_all();
        match skill_count {
            Some(n) => hlog!("[{}] ready with {count} tools and {n} skills", self.name),
            None => hlog!("[{}] ready with {count} tools", self.name),
        }
        if let Some(hub) = self.hub() {
            hub.rebuild_catalog();
        }
        Ok(())
    }

    /// Every page of a list (`tools/list`, `skills/list`, ...), following
    /// `nextCursor`.
    fn pages(
        &self,
        generation: u64,
        method: &str,
        key: &str,
        params: &Value,
        timeout: Duration,
    ) -> Result<Vec<Value>, RpcError> {
        let mut items = Vec::new();
        let mut cursor: Option<Value> = None;
        let mut seen = std::collections::HashSet::new();
        for _ in 0..skills::MAX_PAGES {
            let mut page_params = if params.is_object() { params.clone() } else { json!({}) };
            if let Some(c) = &cursor {
                page_params["cursor"] = c.clone();
            }
            let page = self.request_raw(generation, method, page_params, timeout)?;
            if let Some(list) = page.get(key).and_then(Value::as_array) {
                items.extend(list.iter().cloned());
            }
            cursor = page.get("nextCursor").filter(|c| !c.is_null()).cloned();
            match &cursor {
                Some(c) if seen.insert(c.to_string()) => {}
                _ => break,
            }
        }
        Ok(items)
    }

    /// `tools/list`, every page.
    fn list_tools(&self, generation: u64) -> Result<Vec<Value>, String> {
        self.pages(generation, "tools/list", "tools", &json!({}), START_TIMEOUT)
            .map_err(|e| e.message)
    }

    /// `skills/list`, every page, when the child declared the skills
    /// extension; entries a client would refuse are dropped and logged. A
    /// failed list counts as none: the tools stand on their own.
    fn list_skills(&self, generation: u64, init: &Value) -> Option<Vec<Value>> {
        let caps = init.get("capabilities").cloned().unwrap_or(Value::Null);
        skills::extension(&caps)?;
        match self.pages(generation, "skills/list", "skills", &json!({}), START_TIMEOUT) {
            Ok(listed) => {
                let (kept, skipped) = skills::keep_entries(&listed);
                for (uri, why) in skipped {
                    hlog!("[{}] skipping skill {uri}: {why}", self.name);
                }
                Some(kept)
            }
            Err(e) => {
                hlog!("[{}] couldn't list its skills: {}", self.name, e.message);
                Some(Vec::new())
            }
        }
    }

    /// Send the hub's own request and wait for the answer.
    fn request(
        &self,
        generation: u64,
        method: &str,
        params: Value,
        timeout: Duration,
    ) -> Result<Value, String> {
        self.request_raw(generation, method, params, timeout)
            .map_err(|e| e.message)
    }

    fn request_raw(
        &self,
        generation: u64,
        method: &str,
        params: Value,
        timeout: Duration,
    ) -> Result<Value, RpcError> {
        let (tx, rx) = mpsc::channel();
        let id = {
            let mut st = self.lock();
            if st.live != Some(generation) {
                return Err(RpcError::internal(format!("{} isn't running", self.name)));
            }
            let id = st.next_id;
            st.next_id += 1;
            st.pending.insert(id, Pending::Internal(tx));
            id
        };
        if let Err(e) = self.send(generation, &jsonrpc::request(&json!(id), method, params)) {
            self.lock().pending.remove(&id);
            return Err(RpcError::internal(e));
        }
        match rx.recv_timeout(timeout) {
            Ok(r) => r,
            Err(_) => {
                self.lock().pending.remove(&id);
                Err(RpcError::internal(format!(
                    "{} didn't answer {method} within {} s",
                    self.name,
                    timeout.as_secs()
                )))
            }
        }
    }

    /// Start the server if needed and run one request for a session (a
    /// skill file or directory read). Counts as use for the idle timer.
    pub fn request_for(
        self: &Arc<Self>,
        session: u64,
        method: &str,
        params: Value,
    ) -> Result<Value, RpcError> {
        let generation = self.ready_generation(session)?;
        let r = self.request_raw(generation, method, params, READ_TIMEOUT);
        self.lock().last_used = Instant::now();
        r
    }

    /// Every page of a list, for a session (a directory read).
    pub fn pages_for(
        self: &Arc<Self>,
        session: u64,
        method: &str,
        key: &str,
        params: Value,
    ) -> Result<Vec<Value>, RpcError> {
        let generation = self.ready_generation(session)?;
        let r = self.pages(generation, method, key, &params, READ_TIMEOUT);
        self.lock().last_used = Instant::now();
        r
    }

    fn ready_generation(self: &Arc<Self>, session: u64) -> Result<u64, RpcError> {
        for _ in 0..3 {
            self.ensure_running().map_err(RpcError::internal)?;
            let mut st = self.lock();
            if let (Phase::Running, Some(generation)) = (st.phase, st.live) {
                st.last_used = Instant::now();
                st.last_call = Some(log::now_secs());
                st.users.insert(session);
                return Ok(generation);
            }
        }
        Err(RpcError::internal(format!("{} keeps stopping; try again", self.name)))
    }

    /// Write one message to the child's stdin.
    fn send(&self, generation: u64, msg: &Value) -> Result<(), String> {
        let mut w = self.writer.lock().unwrap();
        let Some(writer) = w.as_mut().filter(|w| w.generation == generation) else {
            return Err(format!("{} isn't running", self.name));
        };
        let mut line = msg.to_string();
        line.push('\n');
        writer
            .stdin
            .write_all(line.as_bytes())
            .and_then(|_| writer.stdin.flush())
            .map_err(|e| format!("can't write to {}: {e}", self.name))
    }

    /// Run a session's `tools/call` for `tool`. The reply reaches the
    /// session asynchronously; an error here means it was never sent.
    pub fn call(
        self: &Arc<Self>,
        session: &Session,
        orig_id: &Value,
        tool: &str,
        mut params: Value,
    ) -> Result<(), String> {
        params["name"] = json!(tool);
        for _ in 0..3 {
            self.ensure_running()?;
            let mut st = self.lock();
            let (Phase::Running, Some(generation)) = (st.phase, st.live) else {
                continue;
            };
            let id = st.next_id;
            st.next_id += 1;
            let mut msg_params = params.clone();
            let token = match msg_params.pointer("/_meta/progressToken").cloned() {
                Some(orig) if !orig.is_null() => {
                    let token = format!("mcp-hub-{id}");
                    st.progress.insert(token.clone(), (session.id, orig));
                    msg_params["_meta"]["progressToken"] = json!(token);
                    Some(token)
                }
                _ => None,
            };
            st.pending.insert(
                id,
                Pending::Call {
                    session: session.id,
                    orig_id: orig_id.clone(),
                    token,
                },
            );
            st.last_used = Instant::now();
            st.last_call = Some(log::now_secs());
            st.users.insert(session.id);
            drop(st);
            let msg = jsonrpc::request(&json!(id), "tools/call", msg_params);
            if let Err(e) = self.send(generation, &msg) {
                let mut st = self.lock();
                if let Some(Pending::Call { token, .. }) = st.pending.remove(&id) {
                    if let Some(t) = token {
                        st.progress.remove(&t);
                    }
                    return Err(e);
                }
                // The crash handler already answered the session.
            }
            return Ok(());
        }
        Err(format!("{} keeps stopping; try again", self.name))
    }

    /// The session cancelled its call `orig_id`: tell the child, and drop
    /// the reply when it comes.
    pub fn cancel(&self, session: u64, orig_id: &Value, reason: Option<&Value>) -> bool {
        let mut st = self.lock();
        let found = st.pending.iter().find_map(|(id, p)| match p {
            Pending::Call {
                session: s,
                orig_id: o,
                ..
            } if *s == session && o == orig_id => Some(*id),
            _ => None,
        });
        let Some(id) = found else {
            return false;
        };
        if let Some(Pending::Call {
            token: Some(t), ..
        }) = st.pending.remove(&id)
        {
            st.progress.remove(&t);
        }
        let Some(generation) = st.live else {
            return true;
        };
        drop(st);
        let mut params = json!({"requestId": id});
        if let Some(r) = reason {
            params["reason"] = r.clone();
        }
        let _ = self.send(
            generation,
            &jsonrpc::notification("notifications/cancelled", params),
        );
        true
    }

    /// A session left: cancel its calls and stop counting it as a user.
    pub fn forget_session(&self, session: u64) {
        let mut st = self.lock();
        st.users.remove(&session);
        let ids: Vec<u64> = st
            .pending
            .iter()
            .filter_map(|(id, p)| match p {
                Pending::Call { session: s, .. } if *s == session => Some(*id),
                _ => None,
            })
            .collect();
        for id in &ids {
            if let Some(Pending::Call {
                token: Some(t), ..
            }) = st.pending.remove(id)
            {
                st.progress.remove(&t);
            }
        }
        let live = st.live;
        drop(st);
        if let Some(generation) = live {
            for id in ids {
                let _ = self.send(
                    generation,
                    &jsonrpc::notification(
                        "notifications/cancelled",
                        json!({"requestId": id, "reason": "the session disconnected"}),
                    ),
                );
            }
        }
    }

    /// Send a session's answer to a request this child made.
    pub fn answer(&self, generation: u64, msg: &Value) {
        let _ = self.send(generation, msg);
    }

    /// One line from the child's stdout.
    fn on_line(self: &Arc<Self>, generation: u64, line: &str) {
        let line = line.trim();
        if line.is_empty() {
            return;
        }
        let Ok(msg) = serde_json::from_str::<Value>(line) else {
            hlog!("[{}] stdout: {line}", self.name);
            return;
        };
        let msgs = match msg {
            Value::Array(items) => items,
            single => vec![single],
        };
        for msg in msgs {
            self.on_message(generation, msg);
        }
    }

    fn on_message(self: &Arc<Self>, generation: u64, mut msg: Value) {
        match jsonrpc::kind(&msg) {
            Kind::Response { id } => {
                let Some(id) = id.as_u64() else {
                    return;
                };
                let pending = {
                    let mut st = self.lock();
                    if st.live != Some(generation) {
                        return;
                    }
                    let p = st.pending.remove(&id);
                    if let Some(Pending::Call {
                        token: Some(t), ..
                    }) = &p
                    {
                        st.progress.remove(t);
                    }
                    st.last_used = Instant::now();
                    p
                };
                match pending {
                    Some(Pending::Call {
                        session, orig_id, ..
                    }) => {
                        msg["id"] = orig_id;
                        if let Some(s) = self.hub().and_then(|h| h.session(session)) {
                            s.send(&msg);
                        }
                    }
                    Some(Pending::Internal(tx)) => {
                        let r = match (msg.get("result"), msg.get("error")) {
                            (_, Some(err)) => Err(RpcError {
                                code: err
                                    .get("code")
                                    .and_then(Value::as_i64)
                                    .unwrap_or(jsonrpc::INTERNAL_ERROR),
                                message: err
                                    .get("message")
                                    .and_then(Value::as_str)
                                    .unwrap_or("error")
                                    .to_string(),
                            }),
                            (Some(r), None) => Ok(r.clone()),
                            (None, None) => Err(RpcError::internal("empty reply")),
                        };
                        let _ = tx.send(r);
                    }
                    // Cancelled, or its session left.
                    None => {}
                }
            }
            Kind::Notification { method } => match method {
                "notifications/progress" => {
                    let token = msg
                        .pointer("/params/progressToken")
                        .and_then(Value::as_str)
                        .map(str::to_string);
                    let Some(token) = token else { return };
                    let target = self.lock().progress.get(&token).cloned();
                    if let Some((session, orig)) = target
                        && let Some(s) = self.hub().and_then(|h| h.session(session))
                    {
                        msg["params"]["progressToken"] = orig;
                        s.send(&msg);
                    }
                }
                "notifications/tools/list_changed" => self.refresh_tools(generation),
                "notifications/skills/list_changed" => self.refresh_skills(generation),
                "notifications/message" => {
                    let p = msg.get("params").cloned().unwrap_or(Value::Null);
                    let level = p.get("level").and_then(Value::as_str).unwrap_or("info");
                    let data = match p.get("data") {
                        Some(Value::String(s)) => s.clone(),
                        Some(other) => other.to_string(),
                        None => String::new(),
                    };
                    hlog!("[{}] {level}: {data}", self.name);
                }
                "notifications/cancelled" => {
                    // The child gave up on a request it sent a session.
                    if let (Some(hub), Some(rid)) = (self.hub(), msg.pointer("/params/requestId"))
                    {
                        for s in hub.sessions() {
                            s.cancel_upstream(&self.name, generation, rid);
                        }
                    }
                }
                _ => {}
            },
            Kind::Request { id, method } => {
                let id = id.clone();
                if method == "ping" {
                    self.answer(generation, &jsonrpc::result(&id, json!({})));
                    return;
                }
                // Sampling, roots, elicitation: they belong to whichever
                // session's call is running here, if that's unambiguous.
                let sessions: HashSet<u64> = self
                    .lock()
                    .pending
                    .values()
                    .filter_map(|p| match p {
                        Pending::Call { session, .. } => Some(*session),
                        Pending::Internal(_) => None,
                    })
                    .collect();
                let target = match sessions.len() {
                    1 => sessions
                        .iter()
                        .next()
                        .and_then(|s| self.hub().and_then(|h| h.session(*s))),
                    _ => None,
                };
                match target {
                    Some(session) => session.forward_request(self, generation, id, msg),
                    None => {
                        let why = if sessions.is_empty() {
                            "no session has a call running on this server"
                        } else {
                            "several sessions have calls running on this server"
                        };
                        self.answer(
                            generation,
                            &jsonrpc::error(
                                &id,
                                jsonrpc::INTERNAL_ERROR,
                                &format!(
                                    "mcp-hub shares this server between sessions and can't route {method}: {why}"
                                ),
                            ),
                        );
                    }
                }
            }
            Kind::Invalid => {}
        }
    }

    /// The child said its tools changed: fetch them again, update the
    /// cache, and tell the sessions.
    fn refresh_tools(self: &Arc<Self>, generation: u64) {
        let server = self.clone();
        thread::spawn(move || {
            let tools = match server.list_tools(generation) {
                Ok(t) => t,
                Err(e) => {
                    hlog!("[{}] couldn't refresh its tools: {e}", server.name);
                    return;
                }
            };
            let mut info = server.info.lock().unwrap();
            let Some(entry) = info.as_mut() else { return };
            entry.tools = tools;
            entry.saved_at = log::now_secs();
            if let Err(e) = cache::save(&server.cache_dir, &server.name, entry) {
                hlog!("[{}] {e}", server.name);
            }
            drop(info);
            hlog!("[{}] tools changed", server.name);
            if let Some(hub) = server.hub() {
                hub.rebuild_catalog();
            }
        });
    }

    /// The child said its skills changed: list them again, update the
    /// cache, and tell the sessions.
    fn refresh_skills(self: &Arc<Self>, generation: u64) {
        let server = self.clone();
        thread::spawn(move || {
            let caps = match server.info() {
                Some(e) => e.capabilities,
                None => return,
            };
            let Some(skills) = server.list_skills(generation, &json!({"capabilities": caps})) else {
                return;
            };
            let mut info = server.info.lock().unwrap();
            let Some(entry) = info.as_mut() else { return };
            entry.skills = Some(skills);
            entry.saved_at = log::now_secs();
            if let Err(e) = cache::save(&server.cache_dir, &server.name, entry) {
                hlog!("[{}] {e}", server.name);
            }
            drop(info);
            hlog!("[{}] skills changed", server.name);
            if let Some(hub) = server.hub() {
                hub.rebuild_catalog();
            }
        });
    }

    /// Count a crash and decide what's next: a restart after a delay, or
    /// none (Failed).
    fn record_crash(st: &mut State, why: &str) -> Option<Duration> {
        let uptime = st.started_at.map(|t| t.elapsed()).unwrap_or_default();
        st.crashes = if uptime >= STABLE_AFTER {
            1
        } else {
            st.crashes + 1
        };
        st.last_error = Some(why.to_string());
        if st.crashes > MAX_RESTARTS {
            st.phase = Phase::Failed;
            None
        } else {
            let delay = backoff(st.crashes);
            st.phase = Phase::Backoff(Instant::now() + delay);
            st.restarts += 1;
            Some(delay)
        }
    }

    fn schedule_restart(self: &Arc<Self>, delay: Duration, generation: u64) {
        let server = self.clone();
        thread::spawn(move || {
            thread::sleep(delay);
            let due = {
                let st = server.lock();
                matches!(st.phase, Phase::Backoff(_)) && st.generation == generation
            };
            if due && let Err(e) = server.ensure_running() {
                hlog!("[{}] restart failed: {e}", server.name);
            }
        });
    }

    /// Answer what was waiting on a child that went away.
    fn fail_pending(&self, pending: Vec<Pending>, message: &str) {
        let hub = self.hub();
        for p in pending {
            match p {
                Pending::Call {
                    session, orig_id, ..
                } => {
                    if let Some(s) = hub.as_ref().and_then(|h| h.session(session)) {
                        s.send(&jsonrpc::tool_error(&orig_id, message));
                    }
                }
                Pending::Internal(tx) => {
                    let _ = tx.send(Err(RpcError::internal(message)));
                }
            }
        }
    }

    /// The child's stdout closed: it exited or is about to.
    fn on_exit(self: &Arc<Self>, generation: u64, why: &str) {
        let mut st = self.lock();
        if st.live != Some(generation) {
            // Stopped on purpose, or already handled.
            return;
        }
        st.live = None;
        let pid = st.pid.take();
        let child = st.child.take();
        let pending: Vec<Pending> = st.pending.drain().map(|(_, p)| p).collect();
        st.progress.clear();
        let was_starting = st.phase == Phase::Starting;
        let restart = Self::record_crash(&mut st, why);
        let gen_now = st.generation;
        drop(st);
        self.changed.notify_all();
        self.drop_writer(generation);
        let status = reap_now(child, pid);
        let next = match restart {
            Some(d) => format!("restarting in {} ms", d.as_millis()),
            None => format!(
                "giving up after {MAX_RESTARTS} crashes in a row; the next call starts it again"
            ),
        };
        hlog!(
            "[{}] {} ({why}; {status}); {next}",
            self.name,
            if was_starting { "failed while starting" } else { "crashed" }
        );
        self.fail_pending(
            pending,
            &format!(
                "{} crashed while this call ran ({status}). mcp-hub is restarting it; retry the call.",
                self.name
            ),
        );
        if let Some(delay) = restart {
            self.schedule_restart(delay, gen_now);
        }
    }

    /// A start that didn't finish: kill what's left and count it as a crash.
    fn fail_start(self: &Arc<Self>, generation: u64, why: &str) {
        let mut st = self.lock();
        if st.generation != generation || st.phase != Phase::Starting {
            return;
        }
        st.live = None;
        let pid = st.pid.take();
        let child = st.child.take();
        let pending: Vec<Pending> = st.pending.drain().map(|(_, p)| p).collect();
        st.progress.clear();
        let restart = Self::record_crash(&mut st, why);
        drop(st);
        self.changed.notify_all();
        self.drop_writer(generation);
        reap_now(child, pid);
        hlog!(
            "[{}] failed to start: {why}{}",
            self.name,
            match restart {
                Some(d) => format!("; retrying in {} ms", d.as_millis()),
                None => "; giving up until the next call".into(),
            }
        );
        self.fail_pending(pending, &format!("{} failed to start: {why}", self.name));
        if let Some(delay) = restart {
            self.schedule_restart(delay, generation);
        }
    }

    fn drop_writer(&self, generation: u64) {
        let mut w = self.writer.lock().unwrap();
        if w.as_ref().is_some_and(|w| w.generation == generation) {
            w.take();
        }
    }

    /// Stop the child (SIGTERM to its group, SIGKILL after a grace period).
    /// With `wait`, return only once it's gone.
    pub fn stop(&self, reason: &str, wait: bool) {
        let mut st = self.lock();
        match st.phase {
            Phase::Stopped => return,
            Phase::Backoff(_) | Phase::Failed => {
                st.phase = Phase::Stopped;
                drop(st);
                self.changed.notify_all();
                return;
            }
            Phase::Starting | Phase::Running => {}
        }
        st.phase = Phase::Stopped;
        let live = st.live.take();
        let pid = st.pid.take();
        let child = st.child.take();
        let pending: Vec<Pending> = st.pending.drain().map(|(_, p)| p).collect();
        st.progress.clear();
        drop(st);
        self.changed.notify_all();
        if let Some(g) = live {
            self.drop_writer(g);
        }
        self.fail_pending(
            pending,
            &format!("{} was stopped ({reason}); retry the call", self.name),
        );
        if let (Some(child), Some(pid)) = (child, pid) {
            hlog!("[{}] stopping pid {pid} ({reason})", self.name);
            sys::signal_group(pid, sys::SIGTERM);
            if wait {
                reap_gracefully(child, pid);
            } else {
                thread::spawn(move || reap_gracefully(child, pid));
            }
        }
    }

    /// Stop the child if it has been idle for its timeout.
    pub fn idle_check(&self) {
        let idle = self.spec.lock().unwrap().idle_timeout();
        let due = {
            let st = self.lock();
            st.phase == Phase::Running && st.pending.is_empty() && st.last_used.elapsed() >= idle
        };
        if due {
            self.stop(&format!("idle for {} s", idle.as_secs()), false);
        }
    }

    /// The server's state for `mcp-hub servers` (memory is added by the hub).
    pub fn snapshot(&self) -> Value {
        let spec = self.spec();
        let info = self.info();
        let st = self.lock();
        let state = if !spec.enabled {
            "disabled"
        } else {
            match st.phase {
                Phase::Stopped => "stopped",
                Phase::Starting => "starting",
                Phase::Running => "running",
                Phase::Backoff(_) => "backoff",
                Phase::Failed => "failed",
            }
        };
        let backoff_ms = match st.phase {
            Phase::Backoff(until) => {
                Some(until.saturating_duration_since(Instant::now()).as_millis() as u64)
            }
            _ => None,
        };
        let in_flight = st
            .pending
            .values()
            .filter(|p| matches!(p, Pending::Call { .. }))
            .count();
        json!({
            "name": self.name,
            "command": spec.command_line(),
            "enabled": spec.enabled,
            "mode": spec.mode,
            "state": state,
            "pid": st.pid,
            "backoffMs": backoff_ms,
            "sessions": st.users.len(),
            "inFlight": in_flight,
            "lastCall": st.last_call,
            "restarts": st.restarts,
            "lastError": st.last_error,
            "tools": info.as_ref().map(|e| e.tools.len()),
            "cached": info.is_some(),
            "idleTimeoutSecs": spec.idle_timeout_secs,
        })
    }
}

/// Kill a child that should already be gone and collect its status.
fn reap_now(child: Option<Child>, pid: Option<u32>) -> String {
    if let Some(pid) = pid {
        sys::signal_group(pid, sys::SIGKILL);
    }
    match child {
        Some(mut c) => match c.wait() {
            Ok(s) => s.to_string(),
            Err(e) => format!("wait failed: {e}"),
        },
        None => "no process".into(),
    }
}

/// Give a SIGTERMed child `STOP_GRACE` to exit, then SIGKILL its group.
fn reap_gracefully(mut child: Child, pid: u32) {
    let deadline = Instant::now() + STOP_GRACE;
    while Instant::now() < deadline {
        match child.try_wait() {
            Ok(Some(_)) => {
                // Take down anything the leader left in its group.
                sys::signal_group(pid, sys::SIGKILL);
                return;
            }
            Ok(None) => thread::sleep(Duration::from_millis(25)),
            Err(_) => break,
        }
    }
    sys::signal_group(pid, sys::SIGKILL);
    let _ = child.wait();
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backoff_doubles_up_to_the_cap() {
        assert_eq!(backoff(1), Duration::from_millis(500));
        assert_eq!(backoff(2), Duration::from_millis(1000));
        assert_eq!(backoff(4), Duration::from_millis(4000));
        assert_eq!(backoff(20), BACKOFF_MAX);
    }
}
