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
//! - `set_skills`: replaces the skills with `arguments.skills` and sends
//!   `notifications/skills/list_changed`.
//! - anything else listed: replies `called <name>`.
//!
//! Skills (SEP-2640), declared only when a skills option is given:
//! `--skills a,b` serves skills with SKILL.md, references/guide.md and
//! assets/logo.png at `<prefix><name>/...` (`--skill-prefix`, default
//! `skill://`); `--dynamic-skills c` serves skills with `"resources":
//! "dynamic"`; `--skills-page N` pages skills/list N at a time. Contents
//! name the server, so tests can tell servers apart.

use std::collections::HashMap;
use std::io::{self, BufRead, Write};
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use serde_json::{Value, json};

/// A skill's folder URI, its files (path, type, bytes), and whether it's
/// dynamic.
type SkillFiles = (String, Vec<(String, String, Vec<u8>)>, bool);

struct Fake {
    name: String,
    skills_on: bool,
    skills: Mutex<Vec<String>>,
    dynamic: Vec<String>,
    prefix: String,
    page: usize,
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

    fn not_found(&self, id: &Value) {
        self.send(&json!({"jsonrpc": "2.0", "id": id, "error": {"code": -32602, "message": "Resource not found"}}));
    }

    /// Every skill's folder URI, its files (path, type, bytes), and whether
    /// it's dynamic.
    fn skill_files(&self) -> Vec<SkillFiles> {
        let mut out = Vec::new();
        let names: Vec<(String, bool)> = self
            .skills
            .lock()
            .unwrap()
            .iter()
            .map(|n| (n.clone(), false))
            .chain(self.dynamic.iter().map(|n| (n.clone(), true)))
            .collect();
        for (skill, dynamic) in names {
            let md = format!(
                "---\nname: {skill}\ndescription: Fake skill {skill} from {}.\n---\n# {skill}\n\nSee [the guide](references/guide.md).\n",
                self.name
            );
            let files = vec![
                ("SKILL.md".to_string(), "text/markdown".to_string(), md.into_bytes()),
                (
                    "references/guide.md".to_string(),
                    "text/markdown".to_string(),
                    format!("Guide for {skill} on {}\n", self.name).into_bytes(),
                ),
                (
                    "assets/logo.png".to_string(),
                    "image/png".to_string(),
                    b"\x89PNG\r\n\x1a\nfake".to_vec(),
                ),
            ];
            out.push((format!("{}{skill}", self.prefix), files, dynamic));
        }
        out
    }

    fn entries(&self) -> Vec<Value> {
        self.skill_files()
            .into_iter()
            .map(|(folder, files, dynamic)| {
                let skill = folder.rsplit('/').next().unwrap_or("").to_string();
                let resources = if dynamic {
                    json!("dynamic")
                } else {
                    Value::Array(
                        files
                            .iter()
                            .map(|(p, _, b)| {
                                json!({
                                    "uri": format!("{folder}/{p}"),
                                    "digest": format!("sha256:{}", mcp_hub::sha256::hex(b)),
                                    "size": b.len(),
                                })
                            })
                            .collect(),
                    )
                };
                json!({
                    "uri": format!("{folder}/SKILL.md"),
                    "frontmatter": {"name": skill, "description": format!("Fake skill {skill} from {}.", self.name)},
                    "resources": resources,
                })
            })
            .collect()
    }

    fn file(&self, uri: &str) -> Option<(String, Vec<u8>)> {
        for (folder, files, _) in self.skill_files() {
            for (p, mime, bytes) in files {
                if format!("{folder}/{p}") == uri {
                    return Some((mime, bytes));
                }
            }
        }
        None
    }

    fn children(&self, uri: &str) -> Vec<Value> {
        for (folder, files, _) in self.skill_files() {
            let rel = if uri == folder {
                ""
            } else if let Some(r) = uri.strip_prefix(&format!("{folder}/")) {
                r
            } else {
                continue;
            };
            let prefix = if rel.is_empty() { String::new() } else { format!("{rel}/") };
            let mut kids: Vec<Value> = Vec::new();
            for (p, mime, _) in &files {
                let Some(rest) = p.strip_prefix(&prefix) else { continue };
                let (child, dir) = match rest.find('/') {
                    Some(i) => (&rest[..i], true),
                    None => (rest, false),
                };
                if kids.iter().any(|k| k["name"] == child) {
                    continue;
                }
                kids.push(json!({
                    "uri": format!("{folder}/{prefix}{child}"),
                    "name": child,
                    "mimeType": if dir { "inode/directory" } else { mime.as_str() },
                }));
            }
            return kids;
        }
        Vec::new()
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
    let mut skills_on = false;
    let mut skills = String::new();
    let mut dynamic = String::new();
    let mut prefix = "skill://".to_string();
    let mut page = 0usize;
    let mut args = std::env::args().skip(1);
    while let Some(a) = args.next() {
        match a.as_str() {
            "--name" => name = args.next().unwrap_or_default(),
            "--tools" => tools = args.next().unwrap_or_default(),
            "--instructions" => instructions = args.next(),
            "--skills" => {
                skills_on = true;
                skills = args.next().unwrap_or_default();
            }
            "--dynamic-skills" => {
                skills_on = true;
                dynamic = args.next().unwrap_or_default();
            }
            "--skill-prefix" => prefix = args.next().unwrap_or_default(),
            "--skills-page" => page = args.next().and_then(|n| n.parse().ok()).unwrap_or(0),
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
    let list = |s: &str| -> Vec<String> {
        s.split(',').filter(|x| !x.is_empty()).map(str::to_string).collect()
    };
    let fake = Arc::new(Fake {
        name: name.clone(),
        skills_on,
        skills: Mutex::new(list(&skills)),
        dynamic: list(&dynamic),
        prefix,
        page,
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
                if fake.skills_on {
                    result["capabilities"]["extensions"] =
                        json!({"io.modelcontextprotocol/skills": {"directoryRead": true}});
                }
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": result}));
            }
            (Some("tools/list"), Some(id)) => {
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {"tools": fake.tool_defs()}}));
            }
            (Some("ping"), Some(id)) => {
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {}}));
            }
            (Some("skills/list"), Some(id)) if fake.skills_on => {
                let all = fake.entries();
                let start: usize = msg["params"]["cursor"]
                    .as_str()
                    .and_then(|c| c.parse().ok())
                    .unwrap_or(0);
                let size = if fake.page == 0 { all.len().max(1) } else { fake.page };
                let mut result = json!({"skills": all.iter().skip(start).take(size).cloned().collect::<Vec<_>>()});
                if start + size < all.len() {
                    result["nextCursor"] = json!((start + size).to_string());
                }
                fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": result}));
            }
            (Some("skills/get"), Some(id)) if fake.skills_on => {
                let uri = msg["params"]["uri"].as_str().unwrap_or("");
                match fake.entries().into_iter().find(|e| e["uri"] == uri) {
                    Some(e) => fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {"skill": e}})),
                    None => fake.not_found(&id),
                }
            }
            (Some("resources/read"), Some(id)) if fake.skills_on => {
                let uri = msg["params"]["uri"].as_str().unwrap_or("");
                match fake.file(uri) {
                    Some((mime, bytes)) => {
                        let mut c = json!({"uri": uri, "mimeType": mime});
                        match String::from_utf8(bytes.clone()) {
                            Ok(t) if mime.starts_with("text/") => c["text"] = json!(t),
                            _ => c["blob"] = json!(mcp_hub::b64::encode(&bytes)),
                        }
                        fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {"contents": [c]}}));
                    }
                    None => fake.not_found(&id),
                }
            }
            (Some("resources/directory/read"), Some(id)) if fake.skills_on => {
                let uri = msg["params"]["uri"].as_str().unwrap_or("").trim_end_matches('/');
                let kids = fake.children(uri);
                if kids.is_empty() {
                    fake.not_found(&id);
                } else {
                    fake.send(&json!({"jsonrpc": "2.0", "id": id, "result": {"resources": kids}}));
                }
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
        "set_skills" => {
            let list: Vec<String> = args["skills"]
                .as_array()
                .map(|a| a.iter().filter_map(|v| v.as_str().map(str::to_string)).collect())
                .unwrap_or_default();
            *fake.skills.lock().unwrap() = list;
            fake.send(&json!({"jsonrpc": "2.0", "method": "notifications/skills/list_changed"}));
            fake.reply(id, "ok");
        }
        other => fake.reply(id, &format!("called {other}")),
    }
}
