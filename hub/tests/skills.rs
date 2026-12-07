//! End-to-end tests for Skills over MCP (SEP-2640): servers' skills
//! aggregated under `skill://{slug}.connector/`, local skill folders served
//! as `skill://{name}/`, and the wire format ai-hub's gateway uses.

use std::collections::HashSet;
use std::fs;
use std::path::Path;

use mcp_hub::{b64, sha256, skills};
use serde_json::{Value, json};

mod common;
use common::*;

const EXT: &str = "io.modelcontextprotocol/skills";

fn result(r: &Value) -> &Value {
    assert!(r.get("error").is_none(), "unexpected error: {r}");
    &r["result"]
}

fn error_code(r: &Value) -> i64 {
    r["error"]["code"]
        .as_i64()
        .unwrap_or_else(|| panic!("expected an error: {r}"))
}

fn uris(list: &Value) -> Vec<String> {
    list.as_array()
        .unwrap()
        .iter()
        .map(|e| e["uri"].as_str().unwrap().to_string())
        .collect()
}

fn names(list: &Value) -> Vec<String> {
    list.as_array()
        .unwrap()
        .iter()
        .map(|e| e["name"].as_str().unwrap().to_string())
        .collect()
}

fn find<'a>(list: &'a Value, uri: &str) -> &'a Value {
    list.as_array()
        .unwrap()
        .iter()
        .find(|e| e["uri"] == uri)
        .unwrap_or_else(|| panic!("{uri} not in {list}"))
}

fn digest_of(entry: &Value, uri: &str) -> (String, u64) {
    let r = find(&entry["resources"], uri);
    (r["digest"].as_str().unwrap().to_string(), r["size"].as_u64().unwrap())
}

fn bytes_of(content: &Value) -> Vec<u8> {
    match content.get("text").and_then(Value::as_str) {
        Some(t) => t.as_bytes().to_vec(),
        None => b64::decode(content["blob"].as_str().expect("text or blob")).unwrap(),
    }
}

fn all_skills(s: &mut Shim) -> Value {
    let r = s.request("skills/list", json!({}));
    let res = result(&r);
    assert_eq!(res["resultType"], "complete");
    assert_eq!(res["ttlMs"], 60_000);
    assert_eq!(res["cacheScope"], "private");
    assert!(res.get("nextCursor").is_none());
    res["skills"].clone()
}

// A server's skills are listed under its own prefix, and gets, reads and
// directory reads map back to the server's URIs and out again intact.
#[test]
fn server_skills_are_namespaced_and_round_trip() {
    let mut env = Env::new("sa");
    env.write_registry(vec![
        env.fake_with(
            "acme",
            &["echo", "set_skills"],
            &["--skills", "acme-docs,guide-two", "--dynamic-skills", "live"],
        ),
        env.fake_with(
            "gh",
            &["echo"],
            &["--skills", "review", "--skill-prefix", "github://repo/"],
        ),
    ]);
    env.start_daemon();
    let mut s = env.shim();
    let init = s.initialize();
    assert_eq!(
        init["result"]["capabilities"]["extensions"][EXT],
        json!({"directoryRead": true})
    );

    let list = all_skills(&mut s);
    let docs_uri = "skill://acme.connector/acme-docs/SKILL.md";
    let listed: HashSet<String> = uris(&list).into_iter().collect();
    for u in [
        docs_uri,
        "skill://acme.connector/guide-two/SKILL.md",
        "skill://acme.connector/live/SKILL.md",
        "skill://gh.connector/~github/repo/review/SKILL.md",
    ] {
        assert!(listed.contains(u), "{u} missing from {listed:?}");
    }
    let docs = find(&list, docs_uri).clone();
    assert!(uris(&docs["resources"])
        .iter()
        .all(|u| u.starts_with("skill://acme.connector/acme-docs/")));
    let meta = &docs["_meta"][skills::META_KEY];
    assert_eq!(meta["name"], "acme");
    assert_eq!(meta["slug"], "acme");
    assert_eq!(meta["uri"], "skill://acme-docs/SKILL.md");
    assert_eq!(find(&list, "skill://acme.connector/live/SKILL.md")["resources"], "dynamic");

    // skills/get answers with the listed entry.
    let got = s.request("skills/get", json!({"uri": docs_uri}));
    assert_eq!(result(&got)["resultType"], "complete");
    assert_eq!(result(&got)["skill"], docs);

    // Reads pass the bytes through: they match the listed digests.
    for file in ["SKILL.md", "references/guide.md", "assets/logo.png"] {
        let uri = format!("skill://acme.connector/acme-docs/{file}");
        let r = s.request("resources/read", json!({"uri": uri}));
        let c = &result(&r)["contents"][0];
        assert_eq!(c["uri"], uri);
        let bytes = bytes_of(c);
        let (digest, size) = digest_of(&docs, &uri);
        assert_eq!(digest, format!("sha256:{}", sha256::hex(&bytes)));
        assert_eq!(size, bytes.len() as u64);
        if file.ends_with(".png") {
            assert!(c.get("blob").is_some(), "{c}");
        } else {
            assert!(c["text"].as_str().unwrap().contains("acme"), "{c}");
        }
    }

    // Directory reads of a listed skill come from its file list.
    let root = s.request("resources/directory/read", json!({"uri": "skill://acme.connector/acme-docs"}));
    let root = result(&root);
    assert_eq!(root["resultType"], "complete");
    assert_eq!(names(&root["resources"]), ["SKILL.md", "assets", "references"]);
    assert_eq!(root["resources"][1]["mimeType"], skills::DIRECTORY_MIME);
    assert_eq!(root["resources"][1]["uri"], "skill://acme.connector/acme-docs/assets");
    let refs = s.request(
        "resources/directory/read",
        json!({"uri": "skill://acme.connector/acme-docs/references/"}),
    );
    assert_eq!(uris(&result(&refs)["resources"]), ["skill://acme.connector/acme-docs/references/guide.md"]);

    // A dynamic skill's files and folders are asked of the server.
    let r = s.request("resources/read", json!({"uri": "skill://acme.connector/live/references/guide.md"}));
    assert_eq!(result(&r)["contents"][0]["text"], "Guide for live on acme\n");
    let d = s.request("resources/directory/read", json!({"uri": "skill://acme.connector/live"}));
    assert_eq!(
        uris(&result(&d)["resources"]),
        [
            "skill://acme.connector/live/SKILL.md",
            "skill://acme.connector/live/references",
            "skill://acme.connector/live/assets",
        ]
    );

    // Another scheme rides as ~scheme and comes back the same.
    let review = "skill://gh.connector/~github/repo/review/SKILL.md";
    let r = s.request("resources/read", json!({"uri": review}));
    let c = &result(&r)["contents"][0];
    assert_eq!(c["uri"], review);
    assert!(c["text"].as_str().unwrap().contains("name: review"));

    // Unknown skills, files and folders, and climbing out, are -32602.
    let missing = s.request("resources/read", json!({"uri": "skill://acme.connector/acme-docs/missing.md"}));
    assert_eq!(error_code(&missing), -32602);
    assert_eq!(
        missing["error"]["message"],
        "Resource [skill://acme.connector/acme-docs/missing.md] not found."
    );
    let nope = s.request("skills/get", json!({"uri": "skill://acme.connector/nope/SKILL.md"}));
    assert_eq!(error_code(&nope), -32602);
    assert_eq!(nope["error"]["message"], "No skill is served at skill://acme.connector/nope/SKILL.md");
    let file_dir = s.request("resources/directory/read", json!({"uri": docs_uri}));
    assert_eq!(error_code(&file_dir), -32602);
    assert!(file_dir["error"]["message"].as_str().unwrap().ends_with("is not a directory resource"));
    for bad in [
        "skill://acme.connector/acme-docs/../guide-two/SKILL.md",
        "skill://other.connector/acme-docs/SKILL.md",
        "skill://acme.connector/~file/etc/passwd",
    ] {
        assert_eq!(error_code(&s.request("resources/read", json!({"uri": bad}))), -32602, "{bad}");
    }

    // A server announcing new skills refreshes the list.
    s.seen.clear();
    let r = s.call("acme_set_skills", json!({"skills": ["acme-docs", "fresh"]}));
    assert_eq!(text(&r), "ok");
    assert!(
        s.take(|m| m["method"] == "notifications/skills/list_changed", TIMEOUT)
            .is_some(),
        "no skills list_changed"
    );
    let list = all_skills(&mut s);
    assert!(uris(&list).contains(&"skill://acme.connector/fresh/SKILL.md".to_string()));
    assert!(!uris(&list).contains(&"skill://acme.connector/guide-two/SKILL.md".to_string()));
    let cached = fs::read_to_string(env.home().join("cache/acme.json")).unwrap();
    assert!(cached.contains("skill://fresh/SKILL.md"));
}

// skills/list and skills/get come from the cache without starting the
// server; reading a file starts it.
#[test]
fn cached_skills_list_does_not_spawn() {
    let mut env = Env::new("sb");
    env.write_registry(vec![env.fake_with("acme", &["echo"], &["--skills", "acme-docs"])]);
    env.start_daemon();
    {
        let mut s = env.shim();
        s.initialize();
        assert_eq!(all_skills(&mut s).as_array().unwrap().len(), 1);
    }
    assert_eq!(env.spawns("acme").len(), 1);
    env.stop_daemon();

    env.start_daemon();
    let mut s = env.shim();
    let init = s.initialize();
    assert!(init["result"]["capabilities"]["extensions"][EXT].is_object(), "{init}");
    let list = all_skills(&mut s);
    let uri = "skill://acme.connector/acme-docs/SKILL.md";
    assert_eq!(uris(&list), [uri]);
    assert!(result(&s.request("skills/get", json!({"uri": uri})))["skill"].is_object());
    let d = s.request("resources/directory/read", json!({"uri": "skill://acme.connector/acme-docs"}));
    assert_eq!(names(&result(&d)["resources"]), ["SKILL.md", "assets", "references"]);
    assert_eq!(env.spawns("acme").len(), 1, "listing started the server");
    assert_eq!(env.server_state("acme")["state"], "stopped");

    let r = s.request("resources/read", json!({"uri": uri}));
    assert!(result(&r)["contents"][0]["text"].as_str().unwrap().contains("acme-docs"));
    assert_eq!(env.spawns("acme").len(), 2, "the first read started it once");
}

fn write_skill(dir: &Path, name: &str, description_yaml: &str, body: &str) {
    fs::create_dir_all(dir).unwrap();
    fs::write(
        dir.join("SKILL.md"),
        format!("---\nname: {name}\ndescription: {description_yaml}\n---\n{body}"),
    )
    .unwrap();
}

// Local skill folders: listed with sha256 digests, read as text or blob,
// browsed by directory, nothing outside the skill readable, and changes
// noticed.
#[test]
fn local_folder_skills() {
    let mut env = Env::new("sc");
    let skills_dir = env.root.join("skills");
    let notes = skills_dir.join("notes");
    write_skill(&notes, "notes", ">\n  Keep notes\n  tidy.", "# Notes\n");
    fs::create_dir_all(notes.join("references/deep")).unwrap();
    fs::create_dir_all(notes.join("assets")).unwrap();
    fs::write(notes.join("references/a.md"), "A file\n").unwrap();
    fs::write(notes.join("references/deep/b.md"), "B file\n").unwrap();
    let png: &[u8] = &[0x89, b'P', b'N', b'G', 0, 0xff, 0x10];
    fs::write(notes.join("assets/pic.png"), png).unwrap();
    fs::write(env.root.join("outside.md"), "secret\n").unwrap();
    std::os::unix::fs::symlink(env.root.join("outside.md"), notes.join("escape.md")).unwrap();
    write_skill(&skills_dir.join("wrong-folder"), "other-name", "Mismatched.", "");

    // No skill source: no extension, as before.
    env.write_registry(vec![env.fake("alpha", &["echo"])]);
    env.start_daemon();
    let mut before = env.shim();
    let init = before.initialize();
    assert!(init["result"]["capabilities"].get("extensions").is_none(), "{init}");

    env.write_registry_doc(json!({
        "servers": [env.fake("alpha", &["echo"])],
        "skills": [skills_dir.display().to_string()],
    }));
    wait_for(|| env.control("status")["skills"] == 1, "the local skill");
    let mut s = env.shim();
    let init = s.initialize();
    assert_eq!(init["result"]["capabilities"]["extensions"][EXT]["directoryRead"], true);

    let list = all_skills(&mut s);
    assert_eq!(uris(&list), ["skill://notes/SKILL.md"]);
    let entry = &list[0];
    assert_eq!(entry["frontmatter"]["name"], "notes");
    assert_eq!(entry["frontmatter"]["description"], "Keep notes tidy.\n");
    assert!(entry.get("_meta").is_none());
    assert_eq!(
        uris(&entry["resources"]),
        [
            "skill://notes/SKILL.md",
            "skill://notes/assets/pic.png",
            "skill://notes/references/a.md",
            "skill://notes/references/deep/b.md",
        ]
    );
    let (digest, size) = digest_of(entry, "skill://notes/references/a.md");
    assert_eq!(digest, format!("sha256:{}", sha256::hex(b"A file\n")));
    assert_eq!(size, 7);
    assert!(digest.len() == 7 + 64);

    let got = s.request("skills/get", json!({"uri": "skill://notes/SKILL.md"}));
    assert_eq!(&result(&got)["skill"], entry);

    let r = s.request("resources/read", json!({"uri": "skill://notes/references/a.md"}));
    let c = &result(&r)["contents"][0];
    assert_eq!(c, &json!({"uri": "skill://notes/references/a.md", "mimeType": "text/markdown", "text": "A file\n"}));
    assert_eq!(result(&r)["ttlMs"], 60_000);
    let r = s.request("resources/read", json!({"uri": "skill://notes/assets/pic.png"}));
    let c = &result(&r)["contents"][0];
    assert_eq!(c["mimeType"], "image/png");
    assert_eq!(c["blob"], b64::encode(png));
    let (digest, _) = digest_of(entry, "skill://notes/assets/pic.png");
    assert_eq!(digest, format!("sha256:{}", sha256::hex(png)));

    let d = s.request("resources/directory/read", json!({"uri": "skill://notes"}));
    assert_eq!(names(&result(&d)["resources"]), ["SKILL.md", "assets", "references"]);
    let d = s.request("resources/directory/read", json!({"uri": "skill://notes/references"}));
    let kids = &result(&d)["resources"];
    assert_eq!(names(kids), ["a.md", "deep"]);
    assert_eq!(kids[1], json!({"uri": "skill://notes/references/deep", "name": "deep", "mimeType": "inode/directory"}));
    let d = s.request("resources/directory/read", json!({"uri": "skill://notes/references/deep/"}));
    assert_eq!(uris(&result(&d)["resources"]), ["skill://notes/references/deep/b.md"]);

    // Nothing outside the skill's folder, and only SKILL.md is a skill.
    for bad in [
        "skill://notes/../outside.md",
        "skill://notes/references/../../outside.md",
        "skill://notes/escape.md",
        "skill://notes/./SKILL.md",
        "skill://notes//SKILL.md",
        "skill://notes",
        "skill://other-name/SKILL.md",
    ] {
        let r = s.request("resources/read", json!({"uri": bad}));
        assert_eq!(error_code(&r), -32602, "{bad}: {r}");
    }
    for (method, uri) in [
        ("skills/get", "skill://notes/references/a.md"),
        ("skills/get", "skill://wrong-folder/SKILL.md"),
        ("resources/directory/read", "skill://notes/SKILL.md"),
        ("resources/directory/read", "skill://notes/../.."),
        ("resources/directory/read", "skill://missing"),
    ] {
        assert_eq!(error_code(&s.request(method, json!({"uri": uri}))), -32602, "{method} {uri}");
    }

    // New and edited skills are noticed.
    s.seen.clear();
    write_skill(&skills_dir.join("later"), "later", "Added later.", "");
    assert!(
        s.take(|m| m["method"] == "notifications/skills/list_changed", TIMEOUT)
            .is_some()
    );
    assert_eq!(uris(&all_skills(&mut s)), ["skill://later/SKILL.md", "skill://notes/SKILL.md"]);
    fs::write(notes.join("references/a.md"), "A file, edited\n").unwrap();
    wait_for(
        || {
            let list = all_skills(&mut s);
            digest_of(find(&list, "skill://notes/SKILL.md"), "skill://notes/references/a.md").0
                == format!("sha256:{}", sha256::hex(b"A file, edited\n"))
        },
        "the edited digest",
    );
}

// A local skill and servers' skills with the same name stay apart, even
// when two server names make the same slug.
#[test]
fn local_and_server_skill_names_do_not_collide() {
    let mut env = Env::new("sd");
    let skills_dir = env.root.join("skills");
    write_skill(&skills_dir.join("acme-docs"), "acme-docs", "Local docs.", "local copy\n");
    env.write_registry_doc(json!({
        "servers": [
            env.fake_with("acme", &[], &["--skills", "acme-docs"]),
            env.fake_with("Acme", &[], &["--skills", "acme-docs"]),
        ],
        "skills": [skills_dir.display().to_string()],
    }));
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    let list = all_skills(&mut s);
    let all = uris(&list);
    assert_eq!(all.len(), 3, "{all:?}");
    assert_eq!(all.iter().collect::<HashSet<_>>().len(), 3);
    assert_eq!(all[0], "skill://acme-docs/SKILL.md");
    // "Acme" sorts first and gets the plain slug; "acme" gets a suffix.
    assert!(all.contains(&"skill://acme.connector/acme-docs/SKILL.md".to_string()));

    let r = s.request("resources/read", json!({"uri": "skill://acme-docs/SKILL.md"}));
    assert!(result(&r)["contents"][0]["text"].as_str().unwrap().contains("local copy"));
    for entry in list.as_array().unwrap().iter().skip(1) {
        let server = entry["_meta"][skills::META_KEY]["name"].as_str().unwrap();
        let uri = entry["uri"].as_str().unwrap();
        let r = s.request("resources/read", json!({"uri": uri}));
        let text = result(&r)["contents"][0]["text"].as_str().unwrap().to_string();
        assert!(text.contains(&format!("from {server}.")), "{uri} answered by the wrong server: {text}");
    }
}

// skills/list and directory reads page with laravel-style cursors, and the
// hub follows a server's own pages.
#[test]
fn skills_pagination() {
    let mut env = Env::new("se");
    env.write_registry(vec![env.fake_with(
        "acme",
        &[],
        &["--skills", "a1,a2,a3,a4,a5", "--skills-page", "2"],
    )]);
    env.start_daemon();
    let mut s = env.shim();
    s.initialize();
    // The hub followed the server's pages.
    assert_eq!(all_skills(&mut s).as_array().unwrap().len(), 5);

    let mut seen = Vec::new();
    let mut cursor: Option<Value> = None;
    let mut pages = 0;
    loop {
        let mut params = json!({"per_page": 2});
        if let Some(c) = &cursor {
            params["cursor"] = c.clone();
        }
        let r = s.request("skills/list", params);
        let res = result(&r).clone();
        assert_eq!(res["resultType"], "complete");
        if pages == 0 {
            assert_eq!(res["nextCursor"], "eyJvZmZzZXQiOjJ9");
        }
        seen.extend(uris(&res["skills"]));
        pages += 1;
        match res.get("nextCursor") {
            Some(c) => cursor = Some(c.clone()),
            None => break,
        }
    }
    assert_eq!(pages, 3);
    assert_eq!(seen.len(), 5);
    assert_eq!(seen.iter().collect::<HashSet<_>>().len(), 5);

    let mut kids = Vec::new();
    let mut cursor: Option<Value> = None;
    loop {
        let mut params = json!({"uri": "skill://acme.connector/a1", "per_page": 1});
        if let Some(c) = &cursor {
            params["cursor"] = c.clone();
        }
        let r = s.request("resources/directory/read", params);
        let res = result(&r).clone();
        kids.extend(names(&res["resources"]));
        match res.get("nextCursor") {
            Some(c) => cursor = Some(c.clone()),
            None => break,
        }
    }
    assert_eq!(kids, ["SKILL.md", "assets", "references"]);
}
