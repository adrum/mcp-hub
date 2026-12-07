//! The Skills over MCP (SEP-2640) methods a session can call, answered as
//! Reusser's ai-hub gateway answers them: `skills/list`, `skills/get`,
//! `resources/read` and `resources/directory/read`.
//!
//! `skills/list` and `skills/get` come from the catalog, so neither starts a
//! server; reading a server's file or a dynamic folder starts it (lazily, as
//! a tool call would) and asks it under the hub's own request id. Unknown
//! skills and files answer -32602; a server that can't answer, -32603.

use std::sync::Arc;

use serde_json::{Value, json};

use crate::hub::Hub;
use crate::jsonrpc;
use crate::server::{RpcError, Server};
use crate::session::{self, Session};
use crate::skills;

/// A method's error: JSON-RPC code and message.
pub type Failure = (i64, String);

fn invalid(message: String) -> Failure {
    (jsonrpc::INVALID_PARAMS, message)
}

/// A server's skill a hub URI belongs to.
struct Located {
    server: Arc<Server>,
    slug: String,
    /// The entry as the hub keeps it (in the server's own URIs).
    entry: Value,
    /// The server's URI for what was asked.
    upstream: String,
    directory_read: bool,
}

/// Find the server skill behind a `skill://{slug}.connector/...` URI whose
/// entry satisfies `matches`.
fn locate(hub: &Arc<Hub>, uri: &str, matches: impl Fn(&Value, &str) -> bool) -> Option<Located> {
    let (slug, upstream) = skills::parse_server_uri(uri)?;
    let mut catalog = hub.catalog();
    if !catalog.slugs.contains_key(&slug) {
        hub.wait_catalog(session::prime_wait());
        catalog = hub.catalog();
    }
    let name = catalog.slugs.get(&slug)?;
    let server = hub.server(name).filter(|s| s.enabled())?;
    let info = server.info()?;
    let entry = info
        .skills
        .as_ref()?
        .iter()
        .find(|e| matches(e, &upstream))?
        .clone();
    Some(Located {
        server,
        slug,
        entry,
        upstream,
        directory_read: info.directory_read(),
    })
}

fn complete(v: Value) -> Value {
    let mut v = skills::with_cache_hints(v);
    v["resultType"] = json!("complete");
    v
}

fn uri_param(params: &Value) -> Option<&str> {
    params.get("uri").and_then(Value::as_str)
}

/// What error messages call a URI that may not be a string.
fn uri_label<'a>(params: &'a Value, fallback: &'a str) -> &'a str {
    uri_param(params).unwrap_or(fallback)
}

pub fn list(hub: &Arc<Hub>, params: &Value) -> Result<Value, Failure> {
    hub.wait_catalog(session::prime_wait());
    let items = hub.catalog().skills.clone();
    Ok(complete(skills::paginate(items, "skills", params)))
}

pub fn get(hub: &Arc<Hub>, params: &Value) -> Result<Value, Failure> {
    let uri = uri_param(params).unwrap_or_default();
    let entry = if skills::parse_server_uri(uri).is_some() {
        locate(hub, uri, |e, upstream| e["uri"] == upstream)
            .map(|l| skills::served(&l.slug, &l.server.name, &l.entry))
    } else {
        match skills::parse_hub_uri(uri) {
            Some((name, path)) if path == "SKILL.md" => {
                hub.local_skills().get(&name).map(|s| s.entry())
            }
            _ => None,
        }
    };
    match entry {
        Some(skill) => Ok(complete(json!({"skill": skill}))),
        None => Err(invalid(format!(
            "No skill is served at {}",
            uri_label(params, "that URI")
        ))),
    }
}

fn not_found(params: &Value) -> Failure {
    invalid(format!("Resource [{}] not found.", uri_label(params, "")))
}

/// A server error that means "no such resource" reads as not found;
/// anything else is the server failing to answer.
fn unavailable(server: &Server, e: RpcError) -> Option<Failure> {
    if matches!(e.code, jsonrpc::INVALID_PARAMS | -32002) {
        return None;
    }
    Some((
        jsonrpc::INTERNAL_ERROR,
        format!("{} could not send this skill file: {}", server.name, e.message),
    ))
}

pub fn read(hub: &Arc<Hub>, session: &Session, params: &Value) -> Result<Value, Failure> {
    let uri = uri_param(params).unwrap_or_default();
    if skills::parse_server_uri(uri).is_some() {
        let found = locate(hub, uri, skills::covers).ok_or_else(|| not_found(params))?;
        let result = match found.server.request_for(
            session.id,
            "resources/read",
            json!({"uri": found.upstream}),
        ) {
            Ok(r) => r,
            Err(e) => return Err(unavailable(&found.server, e).unwrap_or_else(|| not_found(params))),
        };
        let Some(contents) = result.get("contents").and_then(Value::as_array) else {
            return Err(not_found(params));
        };
        // The bytes pass through untouched, so they still match the digest
        // the server listed; only their URI moves under the server's prefix.
        let contents: Vec<Value> = contents
            .iter()
            .filter(|c| c.is_object())
            .map(|c| {
                let mut c = c.clone();
                let mapped = c
                    .get("uri")
                    .and_then(Value::as_str)
                    .and_then(|u| skills::to_hub(&found.slug, u))
                    .unwrap_or_else(|| uri.to_string());
                c["uri"] = json!(mapped);
                c
            })
            .collect();
        return Ok(skills::with_cache_hints(json!({"contents": contents})));
    }
    let Some((name, path)) = skills::parse_hub_uri(uri).filter(|(_, p)| !p.is_empty()) else {
        return Err(not_found(params));
    };
    let (file_uri, mime, bytes) = hub
        .local_skills()
        .read(&name, &path)
        .ok_or_else(|| not_found(params))?;
    Ok(skills::with_cache_hints(json!({
        "contents": [skills::content(&file_uri, &mime, &bytes)]
    })))
}

pub fn directory(hub: &Arc<Hub>, session: &Session, params: &Value) -> Result<Value, Failure> {
    let uri = uri_param(params).unwrap_or_default();
    let children = if skills::parse_server_uri(uri).is_some() {
        server_directory(hub, session, uri.trim_end_matches('/'))?
    } else {
        match skills::parse_hub_uri(uri) {
            Some((name, path)) => hub.local_skills().children(&name, &path),
            None => Vec::new(),
        }
    };
    if children.is_empty() {
        return Err(invalid(format!(
            "{} is not a directory resource",
            uri_label(params, "That URI")
        )));
    }
    Ok(complete(skills::paginate(children, "resources", params)))
}

/// A folder in a server's skill: from its file list, or for a dynamic skill
/// asked of the server when it offers directory reads.
fn server_directory(hub: &Arc<Hub>, session: &Session, uri: &str) -> Result<Vec<Value>, Failure> {
    let Some(found) = locate(hub, uri, skills::in_folder) else {
        return Ok(Vec::new());
    };
    let skill_uri = found.entry["uri"].as_str().unwrap_or_default().to_string();
    let folder = skills::directory_of(&skill_uri).to_string();
    if let Some(resources) = found.entry["resources"].as_array() {
        let prefix = format!("{folder}/");
        let files: Vec<(String, String)> = resources
            .iter()
            .filter_map(|r| r["uri"].as_str())
            .filter_map(|u| u.strip_prefix(&prefix))
            .map(|path| (path.to_string(), skills::mime_for(path).to_string()))
            .collect();
        let Some(root) = skills::to_hub(&found.slug, &folder) else {
            return Ok(Vec::new());
        };
        let relative = if found.upstream == folder {
            String::new()
        } else {
            found.upstream[folder.len() + 1..].to_string()
        };
        return Ok(skills::children(&files, &root, &relative));
    }
    if !found.directory_read {
        return Ok(Vec::new());
    }
    let listed = match found.server.pages_for(
        session.id,
        "resources/directory/read",
        "resources",
        json!({"uri": found.upstream}),
    ) {
        Ok(l) => l,
        Err(e) => {
            return match unavailable(&found.server, e) {
                Some(f) => Err(f),
                None => Ok(Vec::new()),
            };
        }
    };
    Ok(listed
        .into_iter()
        .filter_map(|mut child| {
            let mapped = child
                .get("uri")
                .and_then(Value::as_str)
                .and_then(|u| skills::to_hub(&found.slug, u))?;
            child["uri"] = json!(mapped);
            Some(child)
        })
        .collect())
}
