//! Skills over MCP (SEP-2640): the wire format the hub serves, matching
//! Reusser's ai-hub gateway.
//!
//! - The hub's own skills (from local skill folders) are
//!   `skill://{name}/{path}`.
//! - A registered server's skills move under that server's own authority,
//!   `skill://{slug}.connector/...`, as ai-hub does for its connectors:
//!
//!   ```text
//!   skill://acme-docs/SKILL.md     on acme  ->  skill://acme.connector/acme-docs/SKILL.md
//!   github://repo/review/SKILL.md  on gh    ->  skill://gh.connector/~github/repo/review/SKILL.md
//!   ```
//!
//!   Only the prefix changes, so a skill's relative links, its name (last
//!   folder) and every digest still hold. Hub skill names can't contain a
//!   dot, so a server's skills never collide with the hub's own or with
//!   another server's.

use std::collections::{BTreeMap, HashSet};

use serde_json::{Map, Value, json};

use crate::{b64, frontmatter, names};

pub const EXTENSION: &str = "io.modelcontextprotocol/skills";
pub const URI_SCHEME: &str = "skill://";
pub const AUTHORITY_SUFFIX: &str = ".connector";
pub const DIRECTORY_MIME: &str = "inode/directory";
/// A skill whose files aren't listed; any file in its folder may be read.
pub const DYNAMIC: &str = "dynamic";
/// Provenance the hub adds to a server's skill entries, under its own
/// reverse-domain prefix as SEP-2640 asks.
pub const META_KEY: &str = "com.austindrummond.mcp-hub/server";
const SCHEME_MARKER: char = '~';
/// Lists go out whole unless a client asks for smaller pages (as ai-hub).
pub const PAGE_SIZE: usize = 1000;
/// Pages the hub follows when a server paginates a list.
pub const MAX_PAGES: usize = 100;

/// SEP-2640 cache hints, as ai-hub sends them.
pub fn with_cache_hints(mut v: Value) -> Value {
    v["ttlMs"] = json!(60_000);
    v["cacheScope"] = json!("private");
    v
}

/// The skills extension a server declared in its `initialize` result.
pub fn extension(capabilities: &Value) -> Option<&Value> {
    capabilities
        .get("extensions")
        .and_then(|e| e.get(EXTENSION))
        .filter(|e| e.is_object())
}

pub fn directory_read(capabilities: &Value) -> bool {
    extension(capabilities).is_some_and(|e| e.get("directoryRead") == Some(&json!(true)))
}

// MARK: URIs

fn valid_slug(s: &str) -> bool {
    !s.is_empty()
        && s
            .split('-')
            .all(|p| !p.is_empty() && p.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit()))
}

fn valid_scheme(s: &str) -> bool {
    let mut bytes = s.bytes();
    bytes.next().is_some_and(|b| b.is_ascii_lowercase())
        && bytes.all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'+' | b'.' | b'-'))
}

fn bad_segments(path: &str) -> bool {
    path.split('/').any(|s| s.is_empty() || s == "." || s == "..")
}

/// Split `skill://{name}/{path}` (a hub skill). `path` is "" for the
/// skill's root and never ends in a slash.
pub fn parse_hub_uri(uri: &str) -> Option<(String, String)> {
    let rest = uri.strip_prefix(URI_SCHEME)?.trim_end_matches('/');
    let (name, path) = rest.split_once('/').unwrap_or((rest, ""));
    if !frontmatter::valid_name(name) || (!path.is_empty() && bad_segments(path)) {
        return None;
    }
    Some((name.to_string(), path.to_string()))
}

/// Scheme and the rest of a URI with no empty, `.` or `..` segment, query
/// or fragment, so nothing can climb out of a server's prefix.
pub fn split(uri: &str) -> Option<(String, String)> {
    let (scheme, rest) = uri.split_once("://")?;
    if scheme.is_empty() || scheme.contains(['/', '?', '#', ':']) {
        return None;
    }
    if rest.is_empty() || rest.contains(['?', '#']) {
        return None;
    }
    let scheme = scheme.to_ascii_lowercase();
    let rest = rest.trim_end_matches('/');
    if !valid_scheme(&scheme) || rest.is_empty() || bad_segments(rest) {
        return None;
    }
    // A marker-led first segment of a skill:// URI would read back as another scheme.
    if scheme == "skill" && rest.starts_with(SCHEME_MARKER) {
        return None;
    }
    Some((scheme, rest.to_string()))
}

/// The hub URI for a server's resource, or None when it can't be carried
/// safely.
pub fn to_hub(slug: &str, upstream: &str) -> Option<String> {
    let (scheme, rest) = split(upstream)?;
    if !valid_slug(slug) {
        return None;
    }
    let path = if scheme == "skill" {
        rest
    } else {
        format!("{SCHEME_MARKER}{scheme}/{rest}")
    };
    Some(format!("{URI_SCHEME}{slug}{AUTHORITY_SUFFIX}/{path}"))
}

/// The server slug and the server's own URI behind a hub URI. None for
/// anything else, hub skills included.
pub fn parse_server_uri(uri: &str) -> Option<(String, String)> {
    let after = uri.strip_prefix(URI_SCHEME)?;
    let (authority, rest) = after.split_once('/').unwrap_or((after, ""));
    let slug = authority.strip_suffix(AUTHORITY_SUFFIX)?;
    let rest = rest.trim_end_matches('/');
    if !valid_slug(slug) || rest.is_empty() {
        return None;
    }
    let upstream = match rest.strip_prefix(SCHEME_MARKER) {
        Some(marked) => {
            let (scheme, path) = marked.split_once('/').unwrap_or((marked, ""));
            format!("{scheme}://{path}")
        }
        None => format!("{URI_SCHEME}{rest}"),
    };
    split(&upstream)?;
    Some((slug.to_string(), upstream))
}

/// The folder a SKILL.md sits in: what relative links resolve against.
pub fn directory_of(uri: &str) -> &str {
    &uri[..uri.rfind('/').unwrap_or(0)]
}

fn contains(folder: &str, uri: &str) -> bool {
    uri == folder || uri.starts_with(&format!("{folder}/"))
}

// MARK: server slugs

/// A registry name as a URI authority label: lowercase letters, digits and
/// single hyphens.
pub fn slug_for(name: &str) -> String {
    let mut out = String::new();
    for c in name.chars() {
        if c.is_ascii_alphanumeric() {
            out.push(c.to_ascii_lowercase());
        } else if !out.ends_with('-') {
            out.push('-');
        }
    }
    let out = out.trim_matches('-').to_string();
    if out.is_empty() { "server".into() } else { out }
}

/// Slugs for server names, in the same order. Names are taken in sorted
/// order; when two map to the same slug, the later one gets a hash suffix.
pub fn assign_slugs(server_names: &[String]) -> Vec<String> {
    let mut order: Vec<usize> = (0..server_names.len()).collect();
    order.sort_by(|a, b| server_names[*a].cmp(&server_names[*b]));
    let mut used = HashSet::new();
    let mut out = vec![String::new(); server_names.len()];
    for i in order {
        let base = slug_for(&server_names[i]);
        let mut slug = base.clone();
        let mut n = 0u32;
        while used.contains(&slug) {
            let key = format!("{}\0{n}", server_names[i]);
            slug = format!("{base}-{:08x}", names::fnv64(key.as_bytes()) as u32);
            n += 1;
        }
        used.insert(slug.clone());
        out[i] = slug;
    }
    out
}

// MARK: entries

fn valid_digest(d: &str) -> bool {
    d.strip_prefix("sha256:")
        .is_some_and(|h| h.len() == 64 && h.bytes().all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)))
}

/// A server's skill entry as the hub keeps it, or why it's skipped (it
/// breaks the spec in a way a client would refuse anyway).
pub fn keep_entry(entry: &Value) -> Result<Value, String> {
    let uri = entry.get("uri").and_then(Value::as_str);
    let fm = entry.get("frontmatter").filter(|f| f.is_object());
    let name = fm.and_then(|f| f.get("name")).and_then(Value::as_str);
    let resources = entry.get("resources");
    let Some(uri) = uri.filter(|u| u.ends_with("/SKILL.md")) else {
        return Err("its uri is not a SKILL.md".into());
    };
    let (Some(fm), Some(name)) = (fm, name) else {
        return Err("its frontmatter has no name".into());
    };
    let folder = directory_of(uri);
    if folder.rsplit('/').next() != Some(name) {
        return Err("its folder is not named after the skill".into());
    }
    if split(uri).is_none() {
        return Err("its uri cannot be served safely".into());
    }
    let kept_resources = match resources {
        Some(Value::String(s)) if s == DYNAMIC => json!(DYNAMIC),
        Some(Value::Array(list)) => {
            let mut kept = Vec::new();
            for r in list {
                let ok_uri = r.get("uri").and_then(Value::as_str).filter(|u| split(u).is_some());
                let ok_digest = r.get("digest").and_then(Value::as_str).filter(|d| valid_digest(d));
                let ok_size = r.get("size").and_then(Value::as_u64);
                match (ok_uri, ok_digest, ok_size) {
                    (Some(u), Some(d), Some(s)) => kept.push(json!({"uri": u, "digest": d, "size": s})),
                    _ => return Err("its resources are malformed".into()),
                }
            }
            Value::Array(kept)
        }
        _ => return Err("its resources are malformed".into()),
    };
    let mut kept = json!({"uri": uri, "frontmatter": fm, "resources": kept_resources});
    if let Some(meta) = entry.get("_meta").filter(|m| m.as_object().is_some_and(|o| !o.is_empty())) {
        kept["_meta"] = meta.clone();
    }
    Ok(kept)
}

/// Every entry worth keeping from a server's list; when two share a URI the
/// first stands. Skipped entries are returned with the reason.
pub fn keep_entries(entries: &[Value]) -> (Vec<Value>, Vec<(String, String)>) {
    let mut seen = HashSet::new();
    let mut kept = Vec::new();
    let mut skipped = Vec::new();
    for e in entries {
        match keep_entry(e) {
            Ok(k) => {
                if seen.insert(k["uri"].as_str().unwrap_or_default().to_string()) {
                    kept.push(k);
                }
            }
            Err(why) => skipped.push((
                e.get("uri").and_then(Value::as_str).unwrap_or("?").to_string(),
                why,
            )),
        }
    }
    (kept, skipped)
}

/// A server's kept entry as sessions see it: every URI under the server's
/// prefix, and the server named in `_meta`.
pub fn served(slug: &str, server: &str, entry: &Value) -> Value {
    let uri = entry["uri"].as_str().unwrap_or_default();
    let resources = match &entry["resources"] {
        Value::Array(list) => Value::Array(
            list.iter()
                .map(|r| {
                    let mut r = r.clone();
                    let mapped = to_hub(slug, r["uri"].as_str().unwrap_or_default()).unwrap_or_default();
                    r["uri"] = json!(mapped);
                    r
                })
                .collect(),
        ),
        _ => json!(DYNAMIC),
    };
    let mut meta = entry
        .get("_meta")
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    meta.insert(
        META_KEY.into(),
        json!({"slug": slug, "name": server, "uri": uri}),
    );
    json!({
        "uri": to_hub(slug, uri).unwrap_or_default(),
        "frontmatter": entry["frontmatter"],
        "resources": resources,
        "_meta": Value::Object(meta),
    })
}

/// Whether a server URI is one this skill lets a client read: a listed file,
/// or for a dynamic skill, anything in its folder.
pub fn covers(entry: &Value, upstream: &str) -> bool {
    let uri = entry["uri"].as_str().unwrap_or_default();
    match &entry["resources"] {
        Value::Array(list) => list.iter().any(|r| r["uri"] == upstream),
        _ => upstream == uri || upstream.starts_with(&format!("{}/", directory_of(uri))),
    }
}

/// Whether `upstream` is the skill's folder or inside it.
pub fn in_folder(entry: &Value, upstream: &str) -> bool {
    contains(directory_of(entry["uri"].as_str().unwrap_or_default()), upstream)
}

// MARK: directories, pages, types

/// The direct children of `folder` (relative to the skill; "" for its root)
/// among `files` (paths relative to the skill, with their types), as
/// `resources/directory/read` lists them. Folders come from file paths, so
/// there are no empty ones.
pub fn children(files: &[(String, String)], root: &str, folder: &str) -> Vec<Value> {
    let prefix = if folder.is_empty() {
        String::new()
    } else {
        format!("{folder}/")
    };
    let mut out: BTreeMap<String, Value> = BTreeMap::new();
    for (path, mime) in files {
        let Some(rest) = path.strip_prefix(&prefix) else {
            continue;
        };
        let (child, is_dir) = match rest.find('/') {
            Some(i) => (&rest[..i], true),
            None => (rest, false),
        };
        out.entry(child.to_string()).or_insert_with(|| {
            json!({
                "uri": format!("{root}/{prefix}{child}"),
                "name": child,
                "mimeType": if is_dir { DIRECTORY_MIME } else { mime.as_str() },
            })
        });
    }
    out.into_values().collect()
}

fn cursor_offset(cursor: Option<&Value>) -> usize {
    let Some(text) = cursor.and_then(Value::as_str) else {
        return 0;
    };
    let Some(bytes) = b64::decode(text) else {
        return 0;
    };
    serde_json::from_slice::<Value>(&bytes)
        .ok()
        .and_then(|v| v.get("offset").and_then(Value::as_i64))
        .map(|o| o.max(0) as usize)
        .unwrap_or(0)
}

/// The cursor for a page starting at `offset`: base64 of `{"offset":N}`,
/// like laravel/mcp's cursor paginator.
pub fn cursor(offset: usize) -> String {
    b64::encode(json!({"offset": offset}).to_string().as_bytes())
}

/// One page of `items` under `key`, from the request's `cursor` and
/// `per_page`, with `nextCursor` when there's more.
pub fn paginate(items: Vec<Value>, key: &str, params: &Value) -> Value {
    let per_page = params
        .get("per_page")
        .and_then(Value::as_u64)
        .map(|n| n as usize)
        .unwrap_or(PAGE_SIZE)
        .clamp(1, PAGE_SIZE);
    let start = cursor_offset(params.get("cursor"));
    let total = items.len();
    let page: Vec<Value> = items.into_iter().skip(start).take(per_page).collect();
    let mut out = Map::new();
    out.insert(key.into(), Value::Array(page));
    if total > start + per_page {
        out.insert("nextCursor".into(), json!(cursor(start + per_page)));
    }
    Value::Object(out)
}

const TYPES: &[(&str, &str)] = &[
    ("md", "text/markdown"),
    ("markdown", "text/markdown"),
    ("txt", "text/plain"),
    ("csv", "text/csv"),
    ("html", "text/html"),
    ("htm", "text/html"),
    ("css", "text/css"),
    ("xml", "application/xml"),
    ("json", "application/json"),
    ("yaml", "application/yaml"),
    ("yml", "application/yaml"),
    ("toml", "application/toml"),
    ("py", "text/x-python"),
    ("sh", "application/x-sh"),
    ("js", "text/javascript"),
    ("mjs", "text/javascript"),
    ("ts", "text/x-typescript"),
    ("php", "text/x-php"),
    ("rb", "text/x-ruby"),
    ("sql", "application/sql"),
    ("svg", "image/svg+xml"),
    ("png", "image/png"),
    ("jpg", "image/jpeg"),
    ("jpeg", "image/jpeg"),
    ("gif", "image/gif"),
    ("webp", "image/webp"),
    ("pdf", "application/pdf"),
    ("zip", "application/zip"),
];

const TEXT_TYPES: &[&str] = &[
    "application/json",
    "application/yaml",
    "application/toml",
    "application/xml",
    "application/x-sh",
    "application/sql",
    "image/svg+xml",
];

/// A file's content type by extension (ai-hub's table).
pub fn mime_for(path: &str) -> &'static str {
    let file = path.rsplit('/').next().unwrap_or(path);
    let ext = match file.rfind('.') {
        Some(i) if i > 0 || file.len() > 1 => file[i + 1..].to_ascii_lowercase(),
        _ => String::new(),
    };
    TYPES
        .iter()
        .find(|(e, _)| *e == ext)
        .map(|(_, t)| *t)
        .unwrap_or("application/octet-stream")
}

/// Text types go out as `text`, everything else as a base64 `blob`.
pub fn is_text(mime: &str) -> bool {
    mime.starts_with("text/") || TEXT_TYPES.contains(&mime)
}

/// A `resources/read` content item for a file's bytes.
pub fn content(uri: &str, mime: &str, bytes: &[u8]) -> Value {
    let mut c = json!({"uri": uri, "mimeType": mime});
    match std::str::from_utf8(bytes) {
        Ok(text) if is_text(mime) => c["text"] = json!(text),
        _ => c["blob"] = json!(b64::encode(bytes)),
    }
    c
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn moves_server_uris_under_the_server_authority() {
        assert_eq!(
            to_hub("acme", "skill://acme-docs/SKILL.md").as_deref(),
            Some("skill://acme.connector/acme-docs/SKILL.md")
        );
        assert_eq!(
            to_hub("gh", "github://repo/review/SKILL.md").as_deref(),
            Some("skill://gh.connector/~github/repo/review/SKILL.md")
        );
        assert_eq!(
            parse_server_uri("skill://acme.connector/acme-docs/SKILL.md"),
            Some(("acme".into(), "skill://acme-docs/SKILL.md".into()))
        );
        assert_eq!(
            parse_server_uri("skill://gh.connector/~github/repo/review/SKILL.md"),
            Some(("gh".into(), "github://repo/review/SKILL.md".into()))
        );
        assert_eq!(
            parse_server_uri("skill://acme.connector/acme-docs/"),
            Some(("acme".into(), "skill://acme-docs".into()))
        );
        for bad in [
            "skill://acme-docs/SKILL.md",
            "skill://acme.connector",
            "skill://acme.connector/",
            "skill://Acme.connector/x",
            "skill://acme.connector/a/../b",
            "skill://acme.connector/a//b",
            "skill://acme.connector/a?q=1",
            "file:///etc/passwd",
        ] {
            assert_eq!(parse_server_uri(bad), None, "{bad}");
        }
        assert_eq!(to_hub("acme", "skill://~evil/x"), None);
        assert_eq!(to_hub("acme", "skill://a/./b"), None);
        assert_eq!(to_hub("Bad", "skill://a/b"), None);
    }

    #[test]
    fn parses_hub_uris() {
        assert_eq!(parse_hub_uri("skill://notes/SKILL.md"), Some(("notes".into(), "SKILL.md".into())));
        assert_eq!(parse_hub_uri("skill://notes/"), Some(("notes".into(), String::new())));
        assert_eq!(parse_hub_uri("skill://notes/a/b.md"), Some(("notes".into(), "a/b.md".into())));
        assert_eq!(parse_hub_uri("skill://notes/../x"), None);
        assert_eq!(parse_hub_uri("skill://notes/a//b"), None);
        assert_eq!(parse_hub_uri("skill://acme.connector/x"), None);
        assert_eq!(parse_hub_uri("file://notes/x"), None);
    }

    #[test]
    fn lists_direct_children() {
        let files = vec![
            ("SKILL.md".to_string(), "text/markdown".to_string()),
            ("references/a.md".to_string(), "text/markdown".to_string()),
            ("references/deep/b.md".to_string(), "text/markdown".to_string()),
            ("assets/logo.png".to_string(), "image/png".to_string()),
        ];
        let root = children(&files, "skill://x", "");
        let names: Vec<&str> = root.iter().map(|c| c["name"].as_str().unwrap()).collect();
        assert_eq!(names, ["SKILL.md", "assets", "references"]);
        assert_eq!(root[1]["mimeType"], DIRECTORY_MIME);
        assert_eq!(root[1]["uri"], "skill://x/assets");
        let refs = children(&files, "skill://x", "references");
        assert_eq!(refs[0]["uri"], "skill://x/references/a.md");
        assert_eq!(refs[1]["mimeType"], DIRECTORY_MIME);
        assert!(children(&files, "skill://x", "nope").is_empty());
        assert!(children(&files, "skill://x", "SKILL.md").is_empty());
    }

    #[test]
    fn pages_with_laravel_style_cursors() {
        assert_eq!(cursor(2), "eyJvZmZzZXQiOjJ9");
        let items: Vec<Value> = (0..5).map(|i| json!(i)).collect();
        let first = paginate(items.clone(), "skills", &json!({"per_page": 2}));
        assert_eq!(first["skills"], json!([0, 1]));
        let next = first["nextCursor"].clone();
        let second = paginate(items.clone(), "skills", &json!({"per_page": 2, "cursor": next}));
        assert_eq!(second["skills"], json!([2, 3]));
        let third = paginate(items.clone(), "skills", &json!({"per_page": 2, "cursor": second["nextCursor"]}));
        assert_eq!(third["skills"], json!([4]));
        assert!(third.get("nextCursor").is_none());
        assert_eq!(paginate(items, "skills", &json!({"cursor": "junk!"}))["skills"].as_array().unwrap().len(), 5);
    }

    #[test]
    fn keeps_valid_entries_and_serves_them() {
        let digest = format!("sha256:{}", "a".repeat(64));
        let good = json!({
            "uri": "skill://acme-docs/SKILL.md",
            "frontmatter": {"name": "acme-docs", "description": "d"},
            "resources": [{"uri": "skill://acme-docs/SKILL.md", "digest": digest, "size": 10, "extra": 1}],
            "_meta": {"x": 1}
        });
        let (kept, skipped) = keep_entries(&[
            good.clone(),
            good.clone(),
            json!({"uri": "skill://acme-docs/README.md", "frontmatter": {"name": "acme-docs"}, "resources": []}),
            json!({"uri": "skill://other/SKILL.md", "frontmatter": {"name": "acme-docs"}, "resources": []}),
            json!({"uri": "skill://bad/SKILL.md", "frontmatter": {"name": "bad"}, "resources": [{"uri": "skill://bad/SKILL.md", "digest": "md5:x", "size": 1}]}),
            json!({"uri": "skill://live/SKILL.md", "frontmatter": {"name": "live"}, "resources": "dynamic"}),
        ]);
        assert_eq!(kept.len(), 2);
        assert_eq!(skipped.len(), 3);
        assert!(kept[0]["resources"][0].get("extra").is_none());
        let served = served("acme", "Acme", &kept[0]);
        assert_eq!(served["uri"], "skill://acme.connector/acme-docs/SKILL.md");
        assert_eq!(served["resources"][0]["uri"], "skill://acme.connector/acme-docs/SKILL.md");
        assert_eq!(served["resources"][0]["digest"], digest);
        assert_eq!(served["_meta"]["x"], 1);
        assert_eq!(served["_meta"][META_KEY]["uri"], "skill://acme-docs/SKILL.md");
        assert!(covers(&kept[0], "skill://acme-docs/SKILL.md"));
        assert!(!covers(&kept[0], "skill://acme-docs/other.md"));
        assert!(covers(&kept[1], "skill://live/any/file.txt"));
        assert!(in_folder(&kept[0], "skill://acme-docs"));
        assert!(!in_folder(&kept[0], "skill://acme-docs-2"));
    }

    #[test]
    fn slugs_are_unique() {
        assert_eq!(slug_for("My_Server.v2"), "my-server-v2");
        assert_eq!(slug_for("__"), "server");
        let names = vec!["acme".to_string(), "Acme".to_string(), "blender".to_string()];
        let slugs = assign_slugs(&names);
        assert_eq!(slugs[1], "acme");
        assert!(slugs[0].starts_with("acme-") && slugs[0].len() == 13, "{slugs:?}");
        assert_eq!(slugs[2], "blender");
        assert!(slugs.iter().all(|s| valid_slug(s)));
    }

    #[test]
    fn types_and_contents() {
        assert_eq!(mime_for("a/b/SKILL.md"), "text/markdown");
        assert_eq!(mime_for("x.PNG"), "image/png");
        assert_eq!(mime_for("Makefile"), "application/octet-stream");
        assert_eq!(content("u", "text/markdown", b"hi")["text"], "hi");
        assert_eq!(content("u", "image/png", b"hi")["blob"], "aGk=");
        assert!(content("u", "text/plain", &[0xff, 0xfe]).get("blob").is_some());
    }
}
