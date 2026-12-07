//! End-to-end tests: a real `mcp-hub daemon` on a temporary socket and
//! home, real shims (`mcp-hub` over stdio) as sessions, and the fake MCP
//! server as the registered servers. Nothing here touches the user's
//! registry, cache or hub.

use std::collections::HashSet;
use std::fs;
use std::io::{BufRead, BufReader, Write};
use std::path::PathBuf;
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{self, Receiver};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};

const HUB: &str = env!("CARGO_BIN_EXE_mcp-hub");
const FAKE: &str = env!("CARGO_BIN_EXE_mcp-hub-fake-server");
const TIMEOUT: Duration = Duration::from_secs(20);

struct Env {
    root: PathBuf,
    daemon: Option<Child>,
}

impl Env {
    fn new(tag: &str) -> Env {
        let root = PathBuf::from(format!("/tmp/mcphub-t{}-{tag}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(root.join("home")).unwrap();
        Env { root, daemon: None }
    }

    fn home(&self) -> PathBuf {
        self.root.join("home")
    }

    fn socket_dir(&self) -> PathBuf {
        self.root.join("sock")
    }

    fn envs(&self, cmd: &mut Command) {
        cmd.env("MCP_HUB_HOME", self.home())
            .env("MCP_HUB_SOCKET_DIR", self.socket_dir())
            .env("MCP_HUB_LOG_DIR", self.root.join("logs"))
            .env("MCP_HUB_PRIME_WAIT_SECS", "15")
            .env_remove("MCP_HUB_IDLE_EXIT");
    }

    /// A registry entry running the fake server.
    fn fake(&self, name: &str, tools: &[&str]) -> Value {
        json!({
            "name": name,
            "command": FAKE,
            "args": ["--name", name, "--tools", tools.join(","),
                     "--instructions", format!("Instructions for {name}."),
                     "--spawn-log", self.spawn_log(name).display().to_string()],
        })
    }

    fn spawn_log(&self, name: &str) -> PathBuf {
        self.root.join(format!("spawns-{name}.log"))
    }

    /// Pids the fake server `name` started as.
    fn spawns(&self, name: &str) -> Vec<u32> {
        fs::read_to_string(self.spawn_log(name))
            .unwrap_or_default()
            .lines()
            .filter_map(|l| l.trim().parse().ok())
            .collect()
    }

    fn write_registry(&self, servers: Vec<Value>) {
        let path = self.home().join("servers.json");
        let tmp = self.home().join("servers.json.tmp");
        fs::write(&tmp, serde_json::to_string_pretty(&json!({"servers": servers})).unwrap())
            .unwrap();
        fs::rename(tmp, path).unwrap();
    }

    fn start_daemon(&mut self) {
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
    fn stop_daemon(&mut self) {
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

    fn shim(&self) -> Shim {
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

    fn control(&self, method: &str) -> Value {
        mcp_hub::hub::query(&self.socket_dir().join("hub.sock"), method).expect("control query")
    }

    fn server_state(&self, name: &str) -> Value {
        let report = self.control("servers");
        report["servers"]
            .as_array()
            .unwrap()
            .iter()
            .find(|s| s["name"] == name)
            .cloned()
            .unwrap_or(Value::Null)
    }

    fn log(&self) -> String {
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

fn wait_for(mut ok: impl FnMut() -> bool, what: &str) {
    let deadline = Instant::now() + TIMEOUT;
    while Instant::now() < deadline {
        if ok() {
            return;
        }
        thread::sleep(Duration::from_millis(25));
    }
    panic!("timed out waiting for {what}");
}

struct Shim {
    child: Child,
    stdin: ChildStdin,
    rx: Receiver<Value>,
    /// Messages received but not yet consumed.
    seen: Vec<Value>,
    next_id: i64,
}

impl Shim {
    fn send(&mut self, msg: Value) {
        writeln!(self.stdin, "{msg}").unwrap();
        self.stdin.flush().unwrap();
    }

    /// The first message matching `pred` (received earlier or within the
    /// timeout); it's consumed.
    fn take(&mut self, pred: impl Fn(&Value) -> bool, timeout: Duration) -> Option<Value> {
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

    fn response(&mut self, id: &Value) -> Value {
        let id = id.clone();
        self.take(
            |m| m.get("id") == Some(&id) && m.get("method").is_none(),
            TIMEOUT,
        )
        .unwrap_or_else(|| panic!("no response to id {id}"))
    }

    fn request(&mut self, method: &str, params: Value) -> Value {
        self.next_id += 1;
        let id = json!(self.next_id);
        self.send(json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params}));
        self.response(&id)
    }

    fn initialize(&mut self) -> Value {
        let r = self.request(
            "initialize",
            json!({"protocolVersion": "2025-06-18", "capabilities": {"roots": {}},
                   "clientInfo": {"name": "test", "version": "0"}}),
        );
        self.send(json!({"jsonrpc": "2.0", "method": "notifications/initialized"}));
        r
    }

    fn tool_names(&mut self) -> Vec<String> {
        let r = self.request("tools/list", json!({}));
        r["result"]["tools"]
            .as_array()
            .expect("tools")
            .iter()
            .map(|t| t["name"].as_str().unwrap().to_string())
            .collect()
    }

    fn call(&mut self, tool: &str, args: Value) -> Value {
        self.request("tools/call", json!({"name": tool, "arguments": args}))
    }
}

impl Drop for Shim {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn text(resp: &Value) -> String {
    resp["result"]["content"][0]["text"]
        .as_str()
        .unwrap_or_else(|| panic!("no text in {resp}"))
        .to_string()
}

fn is_error(resp: &Value) -> bool {
    resp.get("error").is_some() || resp["result"]["isError"] == true
}

// (a) Two sessions call one shared server at once with the same JSON-RPC
// ids; each gets its own answer, and the server runs once.
#[test]
fn concurrent_sessions_with_the_same_ids_get_their_own_answers() {
    let mut env = Env::new("a");
    env.write_registry(vec![env.fake("alpha", &["sleep", "echo", "progress"])]);
    env.start_daemon();
    let mut s1 = env.shim();
    let mut s2 = env.shim();
    s1.initialize();
    s2.initialize();
    for (s, tag) in [(&mut s1, "one"), (&mut s2, "two")] {
        for n in 0..3 {
            s.send(json!({"jsonrpc": "2.0", "id": n, "method": "tools/call",
                "params": {"name": "alpha_sleep", "arguments": {"ms": 300 - n * 100, "tag": format!("{tag}-{n}")}}}));
        }
    }
    for (s, tag) in [(&mut s1, "one"), (&mut s2, "two")] {
        for n in 0..3i64 {
            let r = s.response(&json!(n));
            assert_eq!(text(&r), format!("slept {} {tag}-{n}", 300 - n * 100));
        }
    }
    assert_eq!(env.spawns("alpha").len(), 1);

    // Progress goes back to the session that asked, under its own token.
    for s in [&mut s1, &mut s2] {
        s.send(json!({"jsonrpc": "2.0", "id": 7, "method": "tools/call",
            "params": {"name": "alpha_progress", "arguments": {}, "_meta": {"progressToken": "tok"}}}));
    }
    for s in [&mut s1, &mut s2] {
        let r = s.response(&json!(7));
        assert_eq!(text(&r), "done");
        let progress: Vec<Value> = std::iter::from_fn(|| {
            s.take(|m| m["method"] == "notifications/progress", Duration::from_millis(200))
        })
        .collect();
        assert_eq!(progress.len(), 3, "{progress:?}");
        assert!(progress.iter().all(|p| p["params"]["progressToken"] == "tok"));
    }
    let state = env.server_state("alpha");
    assert_eq!(state["state"], "running");
    assert_eq!(state["sessions"], 2);
}

// (b) tools/list comes from the cache without starting the server; the
// first call starts it, once.
#[test]
fn cached_tools_list_does_not_spawn_and_first_call_spawns_once() {
    let mut env = Env::new("b");
    env.write_registry(vec![env.fake("alpha", &["echo", "sleep"])]);
    env.start_daemon();
    {
        // No cache yet: listing primes the server once.
        let mut s = env.shim();
        let init = s.initialize();
        assert!(
            init["result"]["instructions"]
                .as_str()
                .unwrap()
                .contains("Instructions for alpha."),
            "{init}"
        );
        assert_eq!(s.tool_names(), ["alpha_echo", "alpha_sleep"]);
    }
    assert_eq!(env.spawns("alpha").len(), 1);
    assert!(env.home().join("cache/alpha.json").is_file());
    env.stop_daemon();

    env.start_daemon();
    let mut s = env.shim();
    let init = s.initialize();
    assert!(init["result"]["instructions"].as_str().unwrap().contains("Instructions for alpha."));
    assert_eq!(s.tool_names(), ["alpha_echo", "alpha_sleep"]);
    thread::sleep(Duration::from_millis(500));
    assert_eq!(env.spawns("alpha").len(), 1, "tools/list started the server");
    assert_eq!(env.server_state("alpha")["state"], "stopped");

    let mut s2 = env.shim();
    s2.initialize();
    s.send(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
        "params": {"name": "alpha_echo", "arguments": {"text": "hi"}}}));
    s2.send(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
        "params": {"name": "alpha_echo", "arguments": {"text": "there"}}}));
    assert_eq!(text(&s.response(&json!(1))), "hi");
    assert_eq!(text(&s2.response(&json!(1))), "there");
    assert_eq!(text(&s.call("alpha_echo", json!({"text": "again"}))), "again");
    assert_eq!(env.spawns("alpha").len(), 2, "the first calls started it exactly once");
}

// (c) A crash fails the call in flight; the server restarts after a backoff
// and the next call works.
#[test]
fn crash_fails_in_flight_calls_and_restarts_with_backoff() {
    let mut env = Env::new("c");
    env.write_registry(vec![env.fake("alpha", &["echo", "sleep", "crash"])]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    assert_eq!(text(&s.call("alpha_echo", json!({"text": "before"}))), "before");
    let first = env.spawns("alpha");
    assert_eq!(first.len(), 1);

    // A slow call in flight when another call crashes the server.
    s.send(json!({"jsonrpc": "2.0", "id": "slow", "method": "tools/call",
        "params": {"name": "alpha_sleep", "arguments": {"ms": 5000}}}));
    thread::sleep(Duration::from_millis(200));
    let crashed = s.call("alpha_crash", json!({}));
    assert!(is_error(&crashed), "{crashed}");
    let slow = s.response(&json!("slow"));
    assert!(is_error(&slow), "{slow}");
    assert!(text(&slow).contains("crashed"), "{slow}");

    let state = env.server_state("alpha");
    assert!(
        state["state"] == "backoff" || state["state"] == "starting" || state["state"] == "running",
        "{state}"
    );
    let started = Instant::now();
    assert_eq!(text(&s.call("alpha_echo", json!({"text": "after"}))), "after");
    assert!(started.elapsed() < Duration::from_secs(5));
    let spawns = env.spawns("alpha");
    assert_eq!(spawns.len(), 2, "{spawns:?}");
    assert!(!mcp_hub::sys::pid_alive(first[0]));
    let state = env.server_state("alpha");
    assert_eq!(state["restarts"], 1);
    assert_eq!(state["pid"], spawns[1]);
}

// (d) A server stops after its idle timeout.
#[test]
fn idle_timeout_stops_the_server() {
    let mut env = Env::new("d");
    let mut entry = env.fake("alpha", &["echo", "sleep", "whoami"]);
    entry["idleTimeoutSecs"] = json!(1);
    env.write_registry(vec![entry]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    // A call longer than the timeout isn't cut off.
    assert_eq!(text(&s.call("alpha_sleep", json!({"ms": 1500, "tag": "x"}))), "slept 1500 x");
    let pid: u32 = text(&s.call("alpha_whoami", json!({}))).parse().unwrap();
    assert!(mcp_hub::sys::pid_alive(pid));
    wait_for(|| env.server_state("alpha")["state"] == "stopped", "the idle stop");
    wait_for(|| !mcp_hub::sys::pid_alive(pid), "the child to exit");
    // And it comes back for the next call.
    let before = env.spawns("alpha").len();
    let again: u32 = text(&s.call("alpha_whoami", json!({}))).parse().unwrap();
    assert_ne!(again, pid);
    assert_eq!(env.spawns("alpha").len(), before + 1);
}

// (e) Editing the registry sends tools/list_changed and updates the list.
#[test]
fn registry_edit_sends_list_changed() {
    let mut env = Env::new("e");
    env.write_registry(vec![env.fake("alpha", &["echo"])]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    assert_eq!(s.tool_names(), ["alpha_echo"]);

    env.write_registry(vec![env.fake("alpha", &["echo"]), env.fake("beta", &["x", "y"])]);
    let note = s.take(
        |m| m["method"] == "notifications/tools/list_changed",
        TIMEOUT,
    );
    assert!(note.is_some(), "no list_changed after adding a server");
    wait_for(|| env.server_state("beta")["cached"] == true, "beta's tools");
    assert_eq!(s.tool_names(), ["alpha_echo", "beta_x", "beta_y"]);

    // Disabling a server takes its tools away.
    let mut beta = env.fake("beta", &["x", "y"]);
    beta["enabled"] = json!(false);
    s.seen.clear();
    env.write_registry(vec![env.fake("alpha", &["echo"]), beta]);
    assert!(
        s.take(|m| m["method"] == "notifications/tools/list_changed", TIMEOUT)
            .is_some()
    );
    assert_eq!(s.tool_names(), ["alpha_echo"]);
    assert_eq!(env.server_state("beta")["state"], "disabled");

    // A server announcing new tools refreshes the list too.
    s.seen.clear();
    assert_eq!(
        text(&s.call("alpha_echo", json!({"text": "warm"}))),
        "warm"
    );
    env.write_registry(vec![env.fake("alpha", &["echo", "set_tools"])]);
    wait_for(|| env.server_state("alpha")["tools"] == 2, "alpha's new tool list");
    s.seen.clear();
    let r = s.call("alpha_set_tools", json!({"tools": ["echo", "set_tools", "fresh"]}));
    assert_eq!(text(&r), "ok");
    assert!(
        s.take(|m| m["method"] == "notifications/tools/list_changed", TIMEOUT)
            .is_some()
    );
    wait_for(|| env.server_state("alpha")["tools"] == 3, "the refreshed tools");
    assert!(s.tool_names().contains(&"alpha_fresh".to_string()));
    let cached = fs::read_to_string(env.home().join("cache/alpha.json")).unwrap();
    assert!(cached.contains("\"fresh\""));
}

// (f) Prefixed names stay valid and unique, and collisions route to the
// right server.
#[test]
fn tool_names_are_prefixed_and_collisions_route_correctly() {
    let mut env = Env::new("f");
    let long = format!("{}_tool", "x".repeat(70));
    env.write_registry(vec![
        env.fake("a", &["b_c", &long]),
        env.fake("a_b", &["c"]),
        env.fake("my.server", &["do"]),
    ]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    let names = s.tool_names();
    assert_eq!(names.len(), 4, "{names:?}");
    let unique: HashSet<&String> = names.iter().collect();
    assert_eq!(unique.len(), 4);
    assert!(names.iter().all(|n| mcp_hub::names::is_valid(n)), "{names:?}");
    assert!(names.contains(&"a_b_c".to_string()));
    assert!(names.contains(&"my_server_do".to_string()));
    let collided = names
        .iter()
        .find(|n| n.starts_with("a_b_c_"))
        .expect("hashed collision name")
        .clone();
    let long_name = names
        .iter()
        .find(|n| n.len() == 64)
        .expect("shortened long name")
        .clone();
    assert_eq!(text(&s.call("a_b_c", json!({}))), "called b_c");
    assert_eq!(text(&s.call(&collided, json!({}))), "called c");
    assert_eq!(text(&s.call(&long_name, json!({}))), format!("called {long}"));
    assert_eq!(text(&s.call("my_server_do", json!({}))), "called do");
    let unknown = s.call("nope_nothing", json!({}));
    assert!(unknown.get("error").is_some(), "{unknown}");
}

// Requests from a server reach the session whose call is running there.
#[test]
fn server_requests_go_to_the_calling_session() {
    let mut env = Env::new("g");
    env.write_registry(vec![env.fake("alpha", &["ask_roots", "echo"])]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    s.send(json!({"jsonrpc": "2.0", "id": "q", "method": "tools/call",
        "params": {"name": "alpha_ask_roots", "arguments": {}}}));
    let ask = s
        .take(|m| m["method"] == "roots/list", TIMEOUT)
        .expect("roots/list from the server");
    let ask_id = ask["id"].clone();
    s.send(json!({"jsonrpc": "2.0", "id": ask_id, "result": {"roots": [{"uri": "file:///project"}]}}));
    let r = s.response(&json!("q"));
    assert!(text(&r).contains("file:///project"), "{r}");

    // The shim reported where it runs.
    let sessions = env.control("sessions");
    let cwd = sessions["sessions"][0]["cwd"].as_str().unwrap().to_string();
    assert_eq!(
        fs::canonicalize(cwd).unwrap(),
        fs::canonicalize(&env.root).unwrap()
    );
}

// Shutting the daemon down stops its servers.
#[test]
fn daemon_exit_stops_servers() {
    let mut env = Env::new("h");
    env.write_registry(vec![env.fake("alpha", &["echo"])]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    assert_eq!(text(&s.call("alpha_echo", json!({"text": "x"}))), "x");
    let pid = env.spawns("alpha")[0];
    // Close the session first: a connected shim would start a new hub.
    drop(s);
    env.stop_daemon();
    wait_for(|| !mcp_hub::sys::pid_alive(pid), "the server to exit with the daemon");
    assert!(!env.socket_dir().join("hub.sock").exists());
}

// `import` reads a Claude config, writes the registry, never the config.
#[test]
fn import_writes_the_registry_and_leaves_the_config_alone() {
    let env = Env::new("i");
    let claude = env.root.join("claude.json");
    let original = serde_json::to_string_pretty(&json!({
        "mcpServers": {
            "blender": {"command": "uv", "args": ["run", "--directory", "/x", "blender-mcp"]},
            "remote": {"type": "http", "url": "https://example.com/mcp"}
        }
    }))
    .unwrap();
    fs::write(&claude, &original).unwrap();
    let run = |extra: &[&str]| {
        let mut cmd = Command::new(HUB);
        cmd.arg("import").arg("--from").arg(&claude).args(extra);
        env.envs(&mut cmd);
        let out = cmd.output().unwrap();
        assert!(out.status.success(), "{}", String::from_utf8_lossy(&out.stderr));
        String::from_utf8(out.stdout).unwrap()
    };
    let registry = env.home().join("servers.json");

    let dry = run(&["--dry-run"]);
    assert!(dry.contains("Would import"), "{dry}");
    assert!(dry.contains("+ blender"), "{dry}");
    assert!(dry.contains("- remote (http)"), "{dry}");
    assert!(dry.contains("claude mcp remove --scope user blender"), "{dry}");
    assert!(!registry.exists());

    let real = run(&[]);
    assert!(real.contains("Imported into"), "{real}");
    let reg = mcp_hub::registry::load(&registry).unwrap();
    assert_eq!(reg.servers.len(), 1);
    assert_eq!(reg.servers[0].args, ["run", "--directory", "/x", "blender-mcp"]);
    assert_eq!(fs::read_to_string(&claude).unwrap(), original);
    use std::os::unix::fs::PermissionsExt;
    assert_eq!(fs::metadata(&registry).unwrap().permissions().mode() & 0o777, 0o600);

    let again = run(&[]);
    assert!(again.contains("= blender"), "{again}");
    assert_eq!(mcp_hub::registry::load(&registry).unwrap().servers.len(), 1);
}
