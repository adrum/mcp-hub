//! One agent session on the hub (one `/v1/mcp` connection from a shim).
//! The hub presents itself as a single MCP server with every registered
//! server's tools; `tools/call` is routed to the server that owns the tool.
//!
//! `initialize`, `ping` and `tools/list` are answered on the session's
//! reader thread; each `tools/call` runs on its own thread, so one slow
//! call (or a server that's starting) doesn't hold up the others.

use std::collections::HashMap;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::mpsc::{Receiver, Sender};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use serde_json::{Value, json};

use crate::hub::Hub;
use crate::jsonrpc::{self, Kind};
use crate::server::Server;
use crate::{log, skill_methods, skills};

pub const SUPPORTED_VERSIONS: &[&str] = &["2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"];

/// The notification a shim sends first: where its agent runs.
pub const CONTEXT_METHOD: &str = "mcp-hub/context";

/// A request a child sent that this session is answering.
struct Upstream {
    server: Arc<Server>,
    generation: u64,
    child_id: Value,
}

pub struct Session {
    pub id: u64,
    out: Sender<String>,
    pub connected_at: u64,
    /// `{"cwd", "pid", "ppid"}` from the shim; kept for per-project
    /// filtering later, not used for routing yet.
    context: Mutex<Value>,
    client: Mutex<Value>,
    initialized: AtomicBool,
    /// True when this session's `initialize` advertised the skills extension.
    skills: AtomicBool,
    upstream: Mutex<HashMap<String, Upstream>>,
    next_upstream: AtomicU64,
}

impl Session {
    pub fn new(id: u64, out: Sender<String>) -> Session {
        Session {
            id,
            out,
            connected_at: log::now_secs(),
            context: Mutex::new(Value::Null),
            client: Mutex::new(Value::Null),
            initialized: AtomicBool::new(false),
            skills: AtomicBool::new(false),
            upstream: Mutex::new(HashMap::new()),
            next_upstream: AtomicU64::new(1),
        }
    }

    pub fn send(&self, msg: &Value) {
        let _ = self.out.send(msg.to_string());
    }

    /// True once the session ran `initialize` (it may hear list_changed).
    pub fn is_initialized(&self) -> bool {
        self.initialized.load(Ordering::SeqCst)
    }

    /// True when the hub told this session it serves skills.
    pub fn offered_skills(&self) -> bool {
        self.skills.load(Ordering::SeqCst)
    }

    pub fn context(&self) -> Value {
        self.context.lock().unwrap().clone()
    }

    pub fn summary(&self) -> Value {
        let ctx = self.context();
        json!({
            "id": self.id,
            "connectedAt": self.connected_at,
            "cwd": ctx.get("cwd"),
            "pid": ctx.get("pid"),
            "ppid": ctx.get("ppid"),
            "client": self.client.lock().unwrap().get("name"),
        })
    }

    /// Pass a request from a child (sampling, elicitation, roots) to this
    /// session under an id of the hub's.
    pub fn forward_request(&self, server: &Arc<Server>, generation: u64, child_id: Value, mut msg: Value) {
        let n = self.next_upstream.fetch_add(1, Ordering::SeqCst);
        let hub_id = format!("mcp-hub-{}-{n}", server.name);
        self.upstream.lock().unwrap().insert(
            hub_id.clone(),
            Upstream {
                server: server.clone(),
                generation,
                child_id,
            },
        );
        msg["id"] = json!(hub_id);
        self.send(&msg);
    }

    /// The child cancelled a request it sent here.
    pub fn cancel_upstream(&self, server: &str, generation: u64, child_id: &Value) {
        let mut up = self.upstream.lock().unwrap();
        let key = up
            .iter()
            .find(|(_, u)| {
                u.server.name == server && u.generation == generation && &u.child_id == child_id
            })
            .map(|(k, _)| k.clone());
        if let Some(key) = key {
            up.remove(&key);
            drop(up);
            self.send(&jsonrpc::notification(
                "notifications/cancelled",
                json!({"requestId": key}),
            ));
        }
    }

    /// The session is gone: answer the children's requests it held.
    pub fn close(&self) {
        let pending: Vec<Upstream> = self.upstream.lock().unwrap().drain().map(|(_, u)| u).collect();
        for u in pending {
            u.server.answer(
                u.generation,
                &jsonrpc::error(
                    &u.child_id,
                    jsonrpc::INTERNAL_ERROR,
                    "the session that was asked disconnected",
                ),
            );
        }
    }
}

/// The hub's `initialize` result. The skills extension is declared (with
/// directory reads) only when there's a skill source.
pub fn initialize_result(params: &Value, instructions: &str, offer_skills: bool) -> Value {
    let requested = params
        .get("protocolVersion")
        .and_then(Value::as_str)
        .unwrap_or("");
    let version = if SUPPORTED_VERSIONS.contains(&requested) {
        requested
    } else {
        SUPPORTED_VERSIONS[0]
    };
    let mut capabilities = json!({"tools": {"listChanged": true}});
    if offer_skills {
        capabilities["extensions"] = json!({skills::EXTENSION: {"directoryRead": true}});
    }
    json!({
        "protocolVersion": version,
        "capabilities": capabilities,
        "serverInfo": {"name": "mcp-hub", "version": crate::VERSION},
        "instructions": instructions,
    })
}

/// How long `initialize` and `tools/list` wait for servers with no cached
/// tools to start and report them.
pub fn prime_wait() -> Duration {
    let secs = std::env::var("MCP_HUB_PRIME_WAIT_SECS")
        .ok()
        .and_then(|s| s.parse().ok())
        .unwrap_or(20);
    Duration::from_secs(secs)
}

/// Serve one session until `incoming` ends.
pub fn serve(hub: &Arc<Hub>, session: &Arc<Session>, incoming: Receiver<String>) {
    for line in incoming {
        let line = line.trim();
        if line.is_empty() {
            continue;
        }
        let msg: Value = match serde_json::from_str(line) {
            Ok(v) => v,
            Err(e) => {
                session.send(&jsonrpc::error(
                    &Value::Null,
                    jsonrpc::PARSE_ERROR,
                    &format!("parse error: {e}"),
                ));
                continue;
            }
        };
        let msgs = match msg {
            Value::Array(items) => items,
            single => vec![single],
        };
        for msg in msgs {
            handle(hub, session, msg);
        }
    }
}

fn handle(hub: &Arc<Hub>, session: &Arc<Session>, msg: Value) {
    let params = msg.get("params").cloned().unwrap_or(Value::Null);
    match jsonrpc::kind(&msg) {
        Kind::Request { id, method } => {
            let id = id.clone();
            match method {
                "initialize" => {
                    *session.client.lock().unwrap() =
                        params.get("clientInfo").cloned().unwrap_or(Value::Null);
                    hub.wait_catalog(prime_wait());
                    let catalog = hub.catalog();
                    session
                        .skills
                        .store(catalog.skills_enabled, Ordering::SeqCst);
                    session.send(&jsonrpc::result(
                        &id,
                        initialize_result(&params, &catalog.instructions, catalog.skills_enabled),
                    ));
                    session.initialized.store(true, Ordering::SeqCst);
                }
                "ping" => session.send(&jsonrpc::result(&id, json!({}))),
                "tools/list" => {
                    hub.wait_catalog(prime_wait());
                    let tools = hub.catalog().tools.clone();
                    session.send(&jsonrpc::result(&id, json!({"tools": tools})));
                }
                "tools/call" => {
                    let hub = hub.clone();
                    let session = session.clone();
                    thread::spawn(move || call_tool(&hub, &session, &id, params));
                }
                "skills/list" | "skills/get" | "resources/read" | "resources/directory/read" => {
                    let hub = hub.clone();
                    let session = session.clone();
                    let method = method.to_string();
                    thread::spawn(move || {
                        let r = match method.as_str() {
                            "skills/list" => skill_methods::list(&hub, &params),
                            "skills/get" => skill_methods::get(&hub, &params),
                            "resources/read" => skill_methods::read(&hub, &session, &params),
                            _ => skill_methods::directory(&hub, &session, &params),
                        };
                        session.send(&match r {
                            Ok(result) => jsonrpc::result(&id, result),
                            Err((code, message)) => jsonrpc::error(&id, code, &message),
                        });
                    });
                }
                "resources/list" => session.send(&jsonrpc::result(&id, json!({"resources": []}))),
                "resources/templates/list" => {
                    session.send(&jsonrpc::result(&id, json!({"resourceTemplates": []})))
                }
                "prompts/list" => session.send(&jsonrpc::result(&id, json!({"prompts": []}))),
                "logging/setLevel" => session.send(&jsonrpc::result(&id, json!({}))),
                other => session.send(&jsonrpc::error(
                    &id,
                    jsonrpc::METHOD_NOT_FOUND,
                    &format!("method not found: {other}"),
                )),
            }
        }
        Kind::Notification { method } => match method {
            CONTEXT_METHOD => {
                *session.context.lock().unwrap() = params;
            }
            "notifications/cancelled" => {
                if let Some(rid) = params.get("requestId") {
                    hub.cancel(session.id, rid, params.get("reason"));
                }
            }
            "notifications/initialized" => session.initialized.store(true, Ordering::SeqCst),
            _ => {}
        },
        Kind::Response { id } => {
            let up = id
                .as_str()
                .and_then(|k| session.upstream.lock().unwrap().remove(k));
            if let Some(up) = up {
                let mut reply = msg.clone();
                reply["id"] = up.child_id;
                up.server.answer(up.generation, &reply);
            }
        }
        Kind::Invalid => {
            if let Some(id) = msg.get("id") {
                session.send(&jsonrpc::error(
                    id,
                    jsonrpc::INVALID_REQUEST,
                    "invalid request",
                ));
            }
        }
    }
}

fn call_tool(hub: &Arc<Hub>, session: &Arc<Session>, id: &Value, params: Value) {
    let Some(name) = params.get("name").and_then(Value::as_str) else {
        session.send(&jsonrpc::error(
            id,
            jsonrpc::INVALID_PARAMS,
            "tools/call needs a tool name",
        ));
        return;
    };
    let route = hub.route(name).or_else(|| {
        // A server may still be reporting its tools.
        hub.wait_catalog(prime_wait());
        hub.route(name)
    });
    let Some((server_name, tool)) = route else {
        session.send(&jsonrpc::error(
            id,
            jsonrpc::INVALID_PARAMS,
            &format!("unknown tool {name:?}; list the tools again"),
        ));
        return;
    };
    let Some(server) = hub.server(&server_name) else {
        session.send(&jsonrpc::tool_error(
            id,
            &format!("{server_name} was removed from the mcp-hub registry"),
        ));
        return;
    };
    if let Err(e) = server.call(session, id, &tool, params) {
        session.send(&jsonrpc::tool_error(id, &e));
    }
}
