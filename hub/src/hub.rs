//! The hub (`mcp-hub daemon`): one Unix socket that shims open MCP sessions
//! on (`/v1/mcp`) and that the CLI (and later the menu bar app) queries
//! (`/v1/control`); it also answers plain HTTP `GET /v1/info` for debugging.
//! It owns the registry's servers, the local skill folders, and the catalog
//! of their tools and skills.
//!
//! The socket handling (private directory, one hub per socket, idle exit,
//! HTTP upgrade routing, pings) comes from Porthole's hub.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs;
use std::io;
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc;
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use tungstenite::WebSocket;

use crate::catalog::Catalog;
use crate::local_skills::{self, LocalSkills};
use crate::paths::Paths;
use crate::registry::{self, Registry, Skipped};
use crate::server::Server;
use crate::session::{self, Session};
use crate::{hlog, jsonrpc, log, sys, ws};

pub const PROTOCOL: u64 = 1;
pub const LABEL: &str = "com.austindrummond.mcp-hub.daemon";
pub const MCP_PATH: &str = "/v1/mcp";
pub const CONTROL_PATH: &str = "/v1/control";
const PING_EVERY: Duration = Duration::from_secs(10);
/// How often the daemon checks the registry, idle servers and signals.
const TICK: Duration = Duration::from_millis(250);
/// Skill folders are checked every this many ticks (once a second).
const SKILL_SCAN_TICKS: u64 = 4;

pub fn version() -> String {
    format!("mcp-hub {}", crate::VERSION)
}

/// Create the directory (0700), or check an existing one is ours and private.
pub fn prepare_dir(dir: &Path) -> Result<(), String> {
    if !dir.exists() {
        fs::create_dir_all(dir).map_err(|e| format!("can't create {}: {e}", dir.display()))?;
        fs::set_permissions(dir, fs::Permissions::from_mode(0o700))
            .map_err(|e| format!("can't set permissions on {}: {e}", dir.display()))?;
    }
    let meta =
        fs::symlink_metadata(dir).map_err(|e| format!("can't stat {}: {e}", dir.display()))?;
    if !meta.is_dir() {
        return Err(format!("{} exists but is not a directory", dir.display()));
    }
    if meta.uid() != sys::uid() {
        return Err(format!(
            "{} is owned by uid {}, not {}; refusing to use it",
            dir.display(),
            meta.uid(),
            sys::uid()
        ));
    }
    if meta.mode() & 0o077 != 0 {
        return Err(format!(
            "{} has mode {:o}; it must not be group or world accessible (chmod 700 it)",
            dir.display(),
            meta.mode() & 0o777
        ));
    }
    Ok(())
}

pub struct Hub {
    pub paths: Paths,
    servers: Mutex<BTreeMap<String, Arc<Server>>>,
    skipped: Mutex<Vec<Skipped>>,
    /// The registry text last applied.
    registry_text: Mutex<Option<String>>,
    sessions: Mutex<HashMap<u64, Arc<Session>>>,
    next_session: AtomicU64,
    catalog: Mutex<Arc<Catalog>>,
    catalog_changed: Condvar,
    last_activity: Mutex<Instant>,
    started_at: u64,
    /// Skill folders from the registry, resolved.
    skill_dirs: Mutex<Vec<PathBuf>>,
    local_skills: Mutex<Arc<LocalSkills>>,
    /// The skill folders' signature at the last scan.
    skills_signature: Mutex<Option<u64>>,
    ticks: AtomicU64,
}

impl Hub {
    pub fn new(paths: Paths) -> Arc<Hub> {
        Arc::new(Hub {
            paths,
            servers: Mutex::new(BTreeMap::new()),
            skipped: Mutex::new(Vec::new()),
            registry_text: Mutex::new(None),
            sessions: Mutex::new(HashMap::new()),
            next_session: AtomicU64::new(1),
            catalog: Mutex::new(Arc::new(Catalog::default())),
            catalog_changed: Condvar::new(),
            last_activity: Mutex::new(Instant::now()),
            started_at: log::now_secs(),
            skill_dirs: Mutex::new(Vec::new()),
            local_skills: Mutex::new(Arc::new(LocalSkills::default())),
            skills_signature: Mutex::new(None),
            ticks: AtomicU64::new(0),
        })
    }

    pub fn server(&self, name: &str) -> Option<Arc<Server>> {
        self.servers.lock().unwrap().get(name).cloned()
    }

    pub fn servers(&self) -> Vec<Arc<Server>> {
        self.servers.lock().unwrap().values().cloned().collect()
    }

    pub fn session(&self, id: u64) -> Option<Arc<Session>> {
        self.sessions.lock().unwrap().get(&id).cloned()
    }

    pub fn sessions(&self) -> Vec<Arc<Session>> {
        let mut v: Vec<Arc<Session>> = self.sessions.lock().unwrap().values().cloned().collect();
        v.sort_by_key(|s| s.id);
        v
    }

    pub fn session_count(&self) -> usize {
        self.sessions.lock().unwrap().len()
    }

    fn touch(&self) {
        *self.last_activity.lock().unwrap() = Instant::now();
    }

    fn add_session(&self, out: mpsc::Sender<String>) -> Arc<Session> {
        let id = self.next_session.fetch_add(1, Ordering::SeqCst);
        let s = Arc::new(Session::new(id, out));
        self.sessions.lock().unwrap().insert(id, s.clone());
        self.touch();
        s
    }

    fn remove_session(&self, session: &Session) {
        self.sessions.lock().unwrap().remove(&session.id);
        for server in self.servers() {
            server.forget_session(session.id);
        }
        session.close();
        self.touch();
    }

    // MARK: registry

    /// Re-read the registry; apply it when the text changed.
    pub fn reload_registry(self: &Arc<Self>) {
        let path = self.paths.registry();
        let text = match registry::read_text(&path) {
            Ok(t) => t,
            Err(e) => {
                hlog!("mcp-hub: {e}");
                return;
            }
        };
        {
            let mut last = self.registry_text.lock().unwrap();
            if last.as_deref() == Some(text.as_str()) {
                return;
            }
            *last = Some(text.clone());
        }
        match registry::parse(&text) {
            Ok(reg) => {
                hlog!(
                    "mcp-hub: registry {} has {} server(s)",
                    path.display(),
                    reg.servers.len()
                );
                self.apply_registry(reg);
            }
            // Keep running what we have until the file is fixed.
            Err(e) => hlog!("mcp-hub: ignoring {}: {e}", path.display()),
        }
    }

    pub fn apply_registry(self: &Arc<Self>, reg: Registry) {
        for s in &reg.skipped {
            hlog!("mcp-hub: skipping server {:?}: {}", s.name, s.reason);
        }
        let wanted: HashSet<&str> = reg.servers.iter().map(|s| s.name.as_str()).collect();
        let mut removed = Vec::new();
        let mut changed = Vec::new();
        {
            let mut servers = self.servers.lock().unwrap();
            servers.retain(|name, s| {
                let keep = wanted.contains(name.as_str());
                if !keep {
                    removed.push(s.clone());
                }
                keep
            });
            for spec in reg.servers {
                match servers.get(&spec.name) {
                    Some(s) => {
                        if s.spec() != spec {
                            changed.push((s.clone(), spec));
                        }
                    }
                    None => {
                        let s = Server::new(spec, Arc::downgrade(self), self.paths.cache_dir());
                        servers.insert(s.name.clone(), s);
                    }
                }
            }
        }
        *self.skipped.lock().unwrap() = reg.skipped;
        let base = self
            .paths
            .registry()
            .parent()
            .map(Path::to_path_buf)
            .unwrap_or_default();
        let dirs: Vec<PathBuf> = reg
            .skill_dirs
            .iter()
            .map(|d| registry::resolve_skill_dir(d, &base))
            .collect();
        let dirs_changed = {
            let mut current = self.skill_dirs.lock().unwrap();
            let changed = *current != dirs;
            *current = dirs;
            changed
        };
        if dirs_changed {
            *self.skills_signature.lock().unwrap() = None;
        }
        self.rescan_skills();
        for s in removed {
            hlog!("[{}] removed from the registry", s.name);
            s.stop("removed from the registry", false);
        }
        for (s, spec) in changed {
            hlog!("[{}] registry entry changed", s.name);
            s.set_spec(spec);
        }
        self.rebuild_catalog();
        // Connected sessions should see new servers' tools soon.
        if self.session_count() > 0 {
            for s in self.servers() {
                s.prime();
            }
        }
    }

    // MARK: catalog

    pub fn catalog(&self) -> Arc<Catalog> {
        self.catalog.lock().unwrap().clone()
    }

    pub fn local_skills(&self) -> Arc<LocalSkills> {
        self.local_skills.lock().unwrap().clone()
    }

    /// Re-read the skill folders when they changed (or were never read).
    /// True when the skills found changed.
    fn rescan_skills(&self) -> bool {
        let dirs = self.skill_dirs.lock().unwrap().clone();
        let signature = local_skills::signature(&dirs);
        {
            let mut last = self.skills_signature.lock().unwrap();
            if *last == Some(signature) {
                return false;
            }
            *last = Some(signature);
        }
        let found = local_skills::scan(&dirs);
        let mut current = self.local_skills.lock().unwrap();
        if **current == found {
            return false;
        }
        if !dirs.is_empty() {
            hlog!(
                "mcp-hub: {} local skill(s): {}",
                found.skills.len(),
                found.skills.keys().cloned().collect::<Vec<_>>().join(", ")
            );
        }
        *current = Arc::new(found);
        true
    }

    pub fn route(&self, exposed: &str) -> Option<(String, String)> {
        self.catalog().route(exposed).cloned()
    }

    /// Rebuild the catalog from the enabled servers' tools; tell
    /// initialized sessions when the tool list changed.
    pub fn rebuild_catalog(&self) {
        let sources: Vec<(String, crate::cache::Entry)> = self
            .servers()
            .into_iter()
            .filter(|s| s.enabled())
            .filter_map(|s| s.info().map(|e| (s.name.clone(), e)))
            .collect();
        let local = self.local_skills().entries();
        let new = Catalog::build(&sources, &local);
        let (tools_changed, skills_changed) = {
            let mut cat = self.catalog.lock().unwrap();
            let changed = (cat.tools != new.tools, cat.skills != new.skills);
            *cat = Arc::new(new);
            changed
        };
        self.catalog_changed.notify_all();
        if tools_changed {
            let msg = jsonrpc::notification("notifications/tools/list_changed", json!({}));
            for s in self.sessions() {
                if s.is_initialized() {
                    s.send(&msg);
                }
            }
        }
        if skills_changed {
            let msg = jsonrpc::notification("notifications/skills/list_changed", json!({}));
            for s in self.sessions() {
                if s.is_initialized() && s.offered_skills() {
                    s.send(&msg);
                }
            }
        }
    }

    /// Start servers with no known tools, and wait (up to `timeout`) until
    /// each has reported them or failed.
    pub fn wait_catalog(self: &Arc<Self>, timeout: Duration) {
        let deadline = Instant::now() + timeout;
        for s in self.servers() {
            s.prime();
        }
        let mut guard = self.catalog.lock().unwrap();
        loop {
            if self.servers().iter().all(|s| s.ready_for_catalog()) {
                return;
            }
            let now = Instant::now();
            if now >= deadline {
                return;
            }
            let wait = (deadline - now).min(Duration::from_millis(200));
            guard = self.catalog_changed.wait_timeout(guard, wait).unwrap().0;
        }
    }

    /// A session cancelled one of its calls.
    pub fn cancel(&self, session: u64, request_id: &Value, reason: Option<&Value>) {
        for s in self.servers() {
            if s.cancel(session, request_id, reason) {
                return;
            }
        }
    }

    // MARK: lifecycle

    /// One pass of housekeeping: registry changes and idle servers.
    pub fn tick(self: &Arc<Self>) {
        self.reload_registry();
        let n = self.ticks.fetch_add(1, Ordering::SeqCst);
        if n.is_multiple_of(SKILL_SCAN_TICKS) && self.rescan_skills() {
            self.rebuild_catalog();
        }
        for s in self.servers() {
            s.idle_check();
        }
    }

    /// True when any server process is up.
    fn any_child(&self) -> bool {
        self.servers().iter().any(|s| s.pid().is_some())
    }

    /// Stop every server and wait for them to exit.
    pub fn shutdown(&self) {
        let servers = self.servers();
        let handles: Vec<_> = servers
            .into_iter()
            .map(|s| thread::spawn(move || s.stop("the hub is exiting", true)))
            .collect();
        for h in handles {
            let _ = h.join();
        }
    }

    // MARK: reports

    pub fn status(&self) -> Value {
        let servers = self.servers();
        json!({
            "hub": version(),
            "protocol": PROTOCOL,
            "pid": std::process::id(),
            "startedAt": self.started_at,
            "socket": self.paths.socket().display().to_string(),
            "registry": self.paths.registry().display().to_string(),
            "sessions": self.session_count(),
            "servers": servers.len(),
            "running": servers.iter().filter(|s| s.pid().is_some()).count(),
            "tools": self.catalog().tools.len(),
            "skills": self.catalog().skills.len(),
        })
    }

    /// Every registered server with its state, memory and users.
    pub fn servers_report(&self) -> Value {
        let servers = self.servers();
        let pids: Vec<u32> = servers.iter().filter_map(|s| s.pid()).collect();
        let rss = sys::group_rss_kib(&pids);
        let list: Vec<Value> = servers
            .iter()
            .map(|s| {
                let mut v = s.snapshot();
                if let Some(pid) = v["pid"].as_u64() {
                    v["rssKiB"] = json!(rss.get(&(pid as u32)));
                }
                v
            })
            .collect();
        let skipped: Vec<Value> = self
            .skipped
            .lock()
            .unwrap()
            .iter()
            .map(|s| json!({"name": s.name, "reason": s.reason}))
            .collect();
        json!({"servers": list, "skipped": skipped})
    }

    pub fn sessions_report(&self) -> Value {
        json!({"sessions": self.sessions().iter().map(|s| s.summary()).collect::<Vec<_>>()})
    }
}

/// The socket's inode, to tell our socket from a successor's.
fn socket_inode(path: &Path) -> Option<u64> {
    fs::symlink_metadata(path).ok().map(|m| m.ino())
}

/// Start a hub on `paths` and return it; the accept loop runs on a thread.
/// Refuses when a live hub already holds the socket; takes over a dead one.
pub fn start(paths: Paths) -> Result<(Arc<Hub>, u64), String> {
    prepare_dir(&paths.socket_dir)?;
    let path = paths.socket();
    if path.exists() {
        if UnixStream::connect(&path).is_ok() {
            return Err(format!("a hub is already running on {}", path.display()));
        }
        let _ = fs::remove_file(&path);
    }
    let listener =
        UnixListener::bind(&path).map_err(|e| format!("can't listen on {}: {e}", path.display()))?;
    let _ = fs::set_permissions(&path, fs::Permissions::from_mode(0o600));
    let inode = socket_inode(&path).unwrap_or(0);
    let hub = Hub::new(paths);
    let accept_hub = hub.clone();
    thread::spawn(move || {
        for conn in listener.incoming() {
            let Ok(conn) = conn else { continue };
            let hub = accept_hub.clone();
            thread::spawn(move || handle_connection(hub, conn));
        }
    });
    Ok((hub, inode))
}

/// `mcp-hub daemon`: run a hub until signalled (or idle, with `idle_exit`).
/// Servers are stopped before it returns.
pub fn run_daemon(idle_exit: Option<Duration>) -> Result<(), String> {
    sys::trap_termination();
    let paths = Paths::from_env();
    let path = paths.socket();
    let (hub, inode) = start(paths)?;
    hlog!(
        "mcp-hub {} (pid {}) listening on {}",
        crate::VERSION,
        std::process::id(),
        path.display()
    );
    hub.reload_registry();
    let result = loop {
        thread::sleep(TICK);
        if sys::terminating() {
            hlog!("mcp-hub: terminating");
            break Ok(());
        }
        // Another hub took the socket over: let it have it.
        if socket_inode(&path) != Some(inode) {
            hlog!("mcp-hub: {} was removed or replaced; stopping", path.display());
            hub.shutdown();
            return Ok(());
        }
        hub.tick();
        if let Some(idle) = idle_exit {
            let quiet = hub.session_count() == 0;
            if quiet && hub.last_activity.lock().unwrap().elapsed() > idle {
                hlog!(
                    "mcp-hub: no sessions for {} s, exiting{}",
                    idle.as_secs(),
                    if hub.any_child() { " and stopping servers" } else { "" }
                );
                break Ok(());
            }
        }
    };
    if socket_inode(&path) == Some(inode) {
        let _ = fs::remove_file(&path);
    }
    hub.shutdown();
    hlog!("mcp-hub: stopped");
    result
}

fn json_body(v: &Value) -> Vec<u8> {
    serde_json::to_vec_pretty(v).unwrap_or_default()
}

fn handle_connection(hub: Arc<Hub>, mut stream: UnixStream) {
    let _ = stream.set_read_timeout(Some(Duration::from_secs(10)));
    let Ok(head) = ws::read_head(&mut stream) else {
        return;
    };
    let path = head.path.split('?').next().unwrap_or_default().to_string();
    hub.touch();
    if head.is_upgrade() {
        let Ok(socket) = ws::accept(stream, &head) else {
            return;
        };
        match path.as_str() {
            MCP_PATH => mcp_session(hub, socket),
            CONTROL_PATH => control(hub, socket),
            _ => {}
        }
        return;
    }
    match (head.method.as_str(), path.as_str()) {
        ("GET", "/v1/info") => ws::respond(stream, 200, &json_body(&hub.status()), "application/json"),
        ("GET", "/v1/servers") => {
            ws::respond(stream, 200, &json_body(&hub.servers_report()), "application/json")
        }
        _ => ws::respond(
            stream,
            404,
            &json_body(&json!({"error": format!("no route {} {path}", head.method)})),
            "application/json",
        ),
    }
}

fn mcp_session(hub: Arc<Hub>, socket: WebSocket<UnixStream>) {
    let (out_tx, out_rx) = mpsc::channel::<String>();
    let (in_tx, in_rx) = mpsc::channel::<String>();
    let session = hub.add_session(out_tx);
    let worker_hub = hub.clone();
    let worker_session = session.clone();
    let worker = thread::spawn(move || session::serve(&worker_hub, &worker_session, in_rx));
    let why = ws::pump(
        socket,
        &out_rx,
        move |text| {
            let _ = in_tx.send(text);
        },
        Some(PING_EVERY),
        None,
    );
    let _ = worker.join();
    hub.remove_session(&session);
    let ctx = session.context();
    hlog!(
        "mcp-hub: session {} ended ({why}; cwd {})",
        session.id,
        ctx.get("cwd").and_then(Value::as_str).unwrap_or("?")
    );
}

fn control(hub: Arc<Hub>, socket: WebSocket<UnixStream>) {
    let (tx, rx) = mpsc::channel::<String>();
    let handler_hub = hub.clone();
    ws::pump(
        socket,
        &rx,
        move |text| {
            let Ok(msg) = serde_json::from_str::<Value>(&text) else {
                return;
            };
            let Some(id) = msg.get("id").cloned() else {
                return;
            };
            let result = match msg.get("method").and_then(Value::as_str) {
                Some("status") => Ok(handler_hub.status()),
                Some("servers") => Ok(handler_hub.servers_report()),
                Some("sessions") => Ok(handler_hub.sessions_report()),
                Some("reload") => {
                    *handler_hub.registry_text.lock().unwrap() = None;
                    handler_hub.reload_registry();
                    Ok(json!({}))
                }
                Some(other) => Err(format!("unknown method {other}")),
                None => return,
            };
            let reply = match result {
                Ok(r) => jsonrpc::result(&id, r),
                Err(e) => jsonrpc::error(&id, jsonrpc::METHOD_NOT_FOUND, &e),
            };
            let _ = tx.send(reply.to_string());
        },
        Some(PING_EVERY),
        None,
    );
}

/// Ask the hub on `socket` a control question (`status`, `servers`,
/// `sessions`, `reload`).
pub fn query(socket: &Path, method: &str) -> io::Result<Value> {
    let mut ws = ws::connect(socket, CONTROL_PATH)?;
    ws.send(tungstenite::Message::text(
        jsonrpc::request(&json!(1), method, json!({})).to_string(),
    ))
    .map_err(io::Error::other)?;
    loop {
        if let tungstenite::Message::Text(t) = ws.read().map_err(io::Error::other)? {
            let v: Value = serde_json::from_str(t.as_str()).map_err(io::Error::other)?;
            let _ = ws.close(None);
            if let Some(e) = v.get("error") {
                return Err(io::Error::other(e["message"].as_str().unwrap_or("error").to_string()));
            }
            return v
                .get("result")
                .cloned()
                .ok_or_else(|| io::Error::other("no result"));
        }
    }
}
