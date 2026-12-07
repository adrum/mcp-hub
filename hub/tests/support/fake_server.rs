//! A scripted stdio MCP server for the hub's integration tests.
//!
//! Options: `--name <serverInfo name>`, `--tools a,b,c` (default
//! `echo,sleep,crash,progress,whoami,ask_roots`), `--instructions <text>`,
//! `--spawn-log <path>` (appends this process's pid on start).
//!
//! Tools, by name:
//! - `echo`: replies with `arguments.text`.
//! - `sleep`: waits `arguments.ms`, replies `slept <ms> <tag>`.
//! - `crash`: exits with status 3 without replying.
//! - `progress`: sends three progress notifications, then replies `done`.
//! - `whoami`: replies with its pid.
//! - `ask_roots`: asks the client `roots/list` and replies with the answer.
//! - `set_tools`: replaces the tool list with `arguments.tools` and sends
//!   `notifications/tools/list_changed`.
//! - anything else listed: replies `called <name>`.

use std::collections::HashMap;
use std::io::{self, BufRead, Write};
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use serde_json::{Value, json};

struct Fake {
    out: Mutex<io::Stdout>,
    tools: Mutex<Vec<String>>,
    asks: Mutex<HashMap<String, mpsc::Sender<Value>>>,
    next_ask: Mutex<u64>,
}

impl Fake {
    fn send(&self, msg: &Value) {
        let mut out = self.out.lock().unwrap();
        let _ = writeln!(out, "{msg}");
        let _ = out.flush();
    }

    fn reply(&self, id: &Value, text: &str) {
        self.send(&json!({"jsonrpc": "2.0", "id": id, "result": {
            "content": [{"type": "text", "text": text}]
        }}));
    }

    fn tool_defs(&self) -> Vec<Value> {
        self.tools
            .lock()
            .unwrap()
            .iter()
            .map(|t| {
                json!({
                    "name": t,
                    "description": format!("fake tool {t}"),
                    "inputSchema": {"type": "object"}
                })
            })
            .collect()
    }
}

fn main() {
    let mut name = "fake".to_string();
    let mut tools = "echo,sleep,crash,progress,whoami,ask_roots".to_string();
    let mut instructions: Option<String> = None;
    let mut args = std::env::args().skip(1);
    while let Some(a) = args.next() {
        match a.as_str() {
            "--name" => name = args.next().unwrap_or_default(),
            "--tools" => tools = args.next().unwrap_or_default(),
            "--instructions" => instructions = args.next(),
            "--spawn-log" => {
                if let Some(path) = args.next() {
                    let mut f = std::fs::OpenOptions::new()
                        .create(true)
                        .append(true)
                        .open(path)
                        .expect("spawn log");
                    let _ = writeln!(f, "{}", std::process::id());
                }
            }
            _ => {}
        }
    }
    eprintln!("fake server {name} up");
    let fake = Arc::new(Fake {
        out: Mutex::new(io::stdout()),
        tools: Mutex::new(
            tools
                .split(',')
                .filter(|s| !s.is_empty())
                .map(str::to_string)
                .collect(),
        ),
        asks: Mutex::new(HashMap::new()),
        next_ask: Mutex::new(1),
    });
    for line in io::stdin().lock().lines() {
        let Ok(line) = line else { break };
        let Ok(msg) = serde_json::from_str::<Value>(&line) else {
            continue;
        };
        let method = msg.get("method").and_then(Value::as_str).map(str::to_string);
        let id = msg.get("id").cloned();
        match (method.as_deref(), id) {
            (Some("initialize"), Some(id)) => {
                let mut result = json!({
                    "protocolVersion": "2025-06-18",
                    "capabilities": {"tools": {"listChanged": true}},
                    "serverInfo": {"name": name, "version": "1.0.0"},
                });
                if let Some(i) = &instructions {
                    result["instructions"] = json!(i);
                }
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": result}));
            }
            (Some("tools/list"), Some(id)) => {
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {"tools": fake.tool_defs()}}));
            }
            (Some("ping"), Some(id)) => {
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {}}));
            }
            (Some("tools/call"), Some(id)) => {
                let fake = fake.clone();
                thread::spawn(move || call(&fake, &id, &msg["params"]));
            }
            (Some(_), Some(id)) => {
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "error": {"code": -32601, "message": "method not found"}}));
            }
            (None, Some(id)) => {
                // A reply to one of our requests.
                let key = id.to_string();
                if let Some(tx) = fake.asks.lock().unwrap().remove(&key) {
                    let _ = tx.send(msg);
                }
            }
            _ => {}
        }
    }
}

fn call(fake: &Fake, id: &Value, params: &Value) {
    let tool = params["name"].as_str().unwrap_or("");
    let args = &params["arguments"];
    match tool {
        "echo" => fake.reply(id, args["text"].as_str().unwrap_or("")),
        "sleep" => {
            let ms = args["ms"].as_u64().unwrap_or(100);
            thread::sleep(Duration::from_millis(ms));
            fake.reply(id, &format!("slept {ms} {}", args["tag"].as_str().unwrap_or("")));
        }
        "crash" => {
            let _ = io::stdout().flush();
            std::process::exit(3);
        }
        "progress" => {
            let token = params.pointer("/_meta/progressToken").cloned();
            if let Some(token) = token {
                for i in 1..=3 {
                    fake.send(&json!({"jsonrpc": "2.0", "method": "notifications/progress",
                        "params": {"progressToken": token, "progress": i, "total": 3}}));
                    thread::sleep(Duration::from_millis(20));
                }
            }
            fake.reply(id, "done");
        }
        "whoami" => fake.reply(id, &std::process::id().to_string()),
        "ask_roots" => {
            let n = {
                let mut n = fake.next_ask.lock().unwrap();
                *n += 1;
                *n
            };
            let ask_id = json!(format!("ask-{n}"));
            let (tx, rx) = mpsc::channel();
            fake.asks.lock().unwrap().insert(ask_id.to_string(), tx);
            fake.send(&json!({"jsonrpc": "2.0", "id": ask_id, "method": "roots/list", "params": {}}));
            match rx.recv_timeout(Duration::from_secs(10)) {
                Ok(answer) => fake.reply(id, &answer.to_string()),
                Err(_) => fake.reply(id, "no answer"),
            }
        }
        "set_tools" => {
            let list: Vec<String> = args["tools"]
                .as_array()
                .map(|a| a.iter().filter_map(|v| v.as_str().map(str::to_string)).collect())
                .unwrap_or_default();
            *fake.tools.lock().unwrap() = list;
            fake.send(&json!({"jsonrpc": "2.0", "method": "notifications/tools/list_changed"}));
            fake.reply(id, "ok");
        }
        other => fake.reply(id, &format!("called {other}")),
    }
}
