//! The hub's own skills, from the skill folders the registry lists: each
//! folder holds skill folders, each with a `SKILL.md`. They're served as
//! `skill://{name}/{path}` with ai-hub's entry shape and `sha256:<hex>`
//! digests.
//!
//! A skill's name comes from its frontmatter and must match its folder's
//! name (as the Agent Skills format asks). Files are read only from inside
//! the skill's folder: a symlink is followed only when its target resolves
//! inside the same skill folder, and hidden files (`.git`, `.DS_Store`) are
//! left out.

use std::collections::{BTreeMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use std::time::UNIX_EPOCH;

use serde_json::{Map, Value, json};

use crate::{frontmatter, hlog, names, sha256, skills};

/// Files per skill, and the largest file, the hub will serve.
pub const MAX_FILES: usize = 1000;
pub const MAX_FILE_BYTES: u64 = 10 * 1024 * 1024;
const MAX_DEPTH: usize = 16;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LocalFile {
    /// Relative to the skill's folder, with `/`.
    pub path: String,
    pub size: u64,
    pub sha256: String,
    pub mime: String,
}

#[derive(Clone, Debug, PartialEq)]
pub struct LocalSkill {
    pub name: String,
    /// Canonical path of the skill's folder.
    pub dir: PathBuf,
    pub frontmatter: Map<String, Value>,
    /// Sorted by path.
    pub files: Vec<LocalFile>,
}

impl LocalSkill {
    pub fn uri(&self, path: &str) -> String {
        format!("{}{}/{path}", skills::URI_SCHEME, self.name)
    }

    /// The SEP-2640 entry: frontmatter as written, and every file with the
    /// digest and size a host verifies before loading it.
    pub fn entry(&self) -> Value {
        json!({
            "uri": self.uri("SKILL.md"),
            "frontmatter": self.frontmatter,
            "resources": self.files.iter().map(|f| json!({
                "uri": self.uri(&f.path),
                "digest": format!("sha256:{}", f.sha256),
                "size": f.size,
            })).collect::<Vec<_>>(),
        })
    }
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct LocalSkills {
    pub skills: BTreeMap<String, LocalSkill>,
}

impl LocalSkills {
    pub fn entries(&self) -> Vec<Value> {
        self.skills.values().map(LocalSkill::entry).collect()
    }

    pub fn get(&self, name: &str) -> Option<&LocalSkill> {
        self.skills.get(name)
    }

    /// A listed file's URI, type and current bytes. None for anything not
    /// listed, or that now resolves outside the skill's folder.
    pub fn read(&self, name: &str, path: &str) -> Option<(String, String, Vec<u8>)> {
        let skill = self.skills.get(name)?;
        let file = skill.files.iter().find(|f| f.path == path)?;
        let full = fs::canonicalize(skill.dir.join(&file.path)).ok()?;
        if !full.starts_with(&skill.dir) || !full.is_file() {
            return None;
        }
        let bytes = fs::read(full).ok()?;
        Some((skill.uri(&file.path), file.mime.clone(), bytes))
    }

    /// The direct children of `folder` in a skill.
    pub fn children(&self, name: &str, folder: &str) -> Vec<Value> {
        let Some(skill) = self.skills.get(name) else {
            return Vec::new();
        };
        let files: Vec<(String, String)> = skill
            .files
            .iter()
            .map(|f| (f.path.clone(), f.mime.clone()))
            .collect();
        skills::children(
            &files,
            &format!("{}{}", skills::URI_SCHEME, skill.name),
            folder,
        )
    }
}

fn is_hidden(name: &str) -> bool {
    name.starts_with('.')
}

/// A path segment that can sit in a skill URI unescaped.
fn uri_safe(name: &str) -> bool {
    !name.is_empty() && !name.contains(['?', '#', '\\']) && !name.chars().any(char::is_control)
}

fn sorted_entries(dir: &Path) -> Vec<fs::DirEntry> {
    let mut entries: Vec<fs::DirEntry> = match fs::read_dir(dir) {
        Ok(rd) => rd.filter_map(Result::ok).collect(),
        Err(_) => Vec::new(),
    };
    entries.sort_by_key(|e| e.file_name());
    entries
}

/// Collect the files under `dir` (inside the skill folder `root`), relative
/// to `root`.
fn walk(
    root: &Path,
    dir: &Path,
    rel: &str,
    depth: usize,
    visited: &mut HashSet<PathBuf>,
    out: &mut Vec<(String, PathBuf, u64)>,
    skill: &str,
) {
    if depth > MAX_DEPTH {
        hlog!("mcp-hub: skill {skill}: {} is nested too deep; skipped", dir.display());
        return;
    }
    for entry in sorted_entries(dir) {
        let name = entry.file_name().to_string_lossy().to_string();
        if is_hidden(&name) {
            continue;
        }
        let rel_path = if rel.is_empty() {
            name.clone()
        } else {
            format!("{rel}/{name}")
        };
        if !uri_safe(&name) {
            hlog!("mcp-hub: skill {skill}: {rel_path} has a name a URI can't carry; skipped");
            continue;
        }
        let path = entry.path();
        let Ok(real) = fs::canonicalize(&path) else {
            hlog!("mcp-hub: skill {skill}: {rel_path} is a broken link; skipped");
            continue;
        };
        if !real.starts_with(root) {
            hlog!("mcp-hub: skill {skill}: {rel_path} points outside the skill's folder; skipped");
            continue;
        }
        let Ok(meta) = fs::metadata(&real) else { continue };
        if meta.is_dir() {
            if visited.insert(real.clone()) {
                walk(root, &real, &rel_path, depth + 1, visited, out, skill);
            }
        } else if meta.is_file() {
            if meta.len() > MAX_FILE_BYTES {
                hlog!("mcp-hub: skill {skill}: {rel_path} is larger than 10 MB; skipped");
                continue;
            }
            if out.len() >= MAX_FILES {
                hlog!("mcp-hub: skill {skill}: more than {MAX_FILES} files; the rest are skipped");
                return;
            }
            out.push((rel_path, real, meta.len()));
        }
    }
}

/// Read one skill folder. Errors say why it's skipped.
pub fn load_skill(dir: &Path) -> Result<LocalSkill, String> {
    let root = fs::canonicalize(dir).map_err(|e| format!("can't open it: {e}"))?;
    let skill_md = root.join("SKILL.md");
    let md_real = fs::canonicalize(&skill_md).map_err(|_| "it has no SKILL.md".to_string())?;
    if !md_real.starts_with(&root) || !md_real.is_file() {
        return Err("its SKILL.md is not a file inside the folder".into());
    }
    let text = fs::read_to_string(&md_real).map_err(|e| format!("can't read SKILL.md: {e}"))?;
    let fm = frontmatter::parse(&text)?;
    let name = fm["name"].as_str().unwrap_or_default().to_string();
    let folder = dir
        .file_name()
        .map(|n| n.to_string_lossy().to_string())
        .unwrap_or_default();
    if folder != name {
        return Err(format!(
            "its frontmatter names it {name:?}, but its folder is {folder:?}; they must match"
        ));
    }
    let mut found = Vec::new();
    let mut visited = HashSet::from([root.clone()]);
    walk(&root, &root, "", 0, &mut visited, &mut found, &name);
    let mut files = Vec::with_capacity(found.len());
    for (path, real, _) in found {
        let Ok(bytes) = fs::read(&real) else { continue };
        files.push(LocalFile {
            mime: skills::mime_for(&path).to_string(),
            size: bytes.len() as u64,
            sha256: sha256::hex(&bytes),
            path,
        });
    }
    files.sort_by(|a, b| a.path.cmp(&b.path));
    Ok(LocalSkill {
        name,
        dir: root,
        frontmatter: fm,
        files,
    })
}

/// Read every skill in `roots` (each a folder of skill folders). When two
/// skills share a name, the first (in root order, then folder order) wins.
pub fn scan(roots: &[PathBuf]) -> LocalSkills {
    let mut out = LocalSkills::default();
    for root in roots {
        if !root.is_dir() {
            hlog!("mcp-hub: skill folder {} doesn't exist", root.display());
            continue;
        }
        for entry in sorted_entries(root) {
            let name = entry.file_name().to_string_lossy().to_string();
            let path = entry.path();
            if is_hidden(&name) || !path.is_dir() || !path.join("SKILL.md").exists() {
                continue;
            }
            match load_skill(&path) {
                Ok(skill) => {
                    if out.skills.contains_key(&skill.name) {
                        hlog!(
                            "mcp-hub: skill {} in {} has the same name as one found earlier; skipped",
                            skill.name,
                            path.display()
                        );
                        continue;
                    }
                    out.skills.insert(skill.name.clone(), skill);
                }
                Err(why) => hlog!("mcp-hub: skipping skill {}: {why}", path.display()),
            }
        }
    }
    out
}

fn sign_tree(dir: &Path, depth: usize, acc: &mut Vec<u8>) {
    if depth > MAX_DEPTH {
        return;
    }
    for entry in sorted_entries(dir) {
        let path = entry.path();
        acc.extend_from_slice(path.as_os_str().as_encoded_bytes());
        if let Ok(meta) = fs::metadata(&path) {
            let mtime = meta
                .modified()
                .ok()
                .and_then(|t| t.duration_since(UNIX_EPOCH).ok())
                .map(|d| d.as_nanos())
                .unwrap_or(0);
            acc.extend_from_slice(&meta.len().to_le_bytes());
            acc.extend_from_slice(&mtime.to_le_bytes());
            if meta.is_dir() {
                sign_tree(&path, depth + 1, acc);
            }
        }
        acc.push(0);
    }
}

/// A cheap fingerprint of the folders' names, sizes and mtimes, to notice
/// changes without reading and hashing every file.
pub fn signature(roots: &[PathBuf]) -> u64 {
    let mut acc = Vec::new();
    for root in roots {
        acc.extend_from_slice(root.as_os_str().as_encoded_bytes());
        acc.push(1);
        sign_tree(root, 0, &mut acc);
    }
    names::fnv64(&acc)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn tmp(tag: &str) -> PathBuf {
        let d = std::env::temp_dir().join(format!("mcp-hub-local-{}-{tag}", std::process::id()));
        let _ = fs::remove_dir_all(&d);
        fs::create_dir_all(&d).unwrap();
        d
    }

    #[test]
    fn scans_skills_safely() {
        let root = tmp("scan");
        let outside = root.join("outside.txt");
        fs::write(&outside, "secret").unwrap();
        let skills_dir = root.join("skills");
        let notes = skills_dir.join("notes");
        fs::create_dir_all(notes.join("refs/deep")).unwrap();
        fs::write(notes.join("SKILL.md"), "---\nname: notes\ndescription: Notes.\n---\nbody\n").unwrap();
        fs::write(notes.join("refs/a.md"), "A").unwrap();
        fs::write(notes.join("refs/deep/b.md"), "B").unwrap();
        fs::write(notes.join(".DS_Store"), "x").unwrap();
        std::os::unix::fs::symlink(&outside, notes.join("escape.txt")).unwrap();
        std::os::unix::fs::symlink(notes.join("refs/a.md"), notes.join("alias.md")).unwrap();
        let mismatch = skills_dir.join("wrong-folder");
        fs::create_dir_all(&mismatch).unwrap();
        fs::write(mismatch.join("SKILL.md"), "---\nname: other\ndescription: d\n---\n").unwrap();

        let found = scan(std::slice::from_ref(&skills_dir));
        assert_eq!(found.skills.keys().collect::<Vec<_>>(), ["notes"]);
        let notes = found.get("notes").unwrap();
        let paths: Vec<&str> = notes.files.iter().map(|f| f.path.as_str()).collect();
        assert_eq!(paths, ["SKILL.md", "alias.md", "refs/a.md", "refs/deep/b.md"]);
        let entry = notes.entry();
        assert_eq!(entry["uri"], "skill://notes/SKILL.md");
        assert_eq!(
            entry["resources"][2]["digest"],
            format!("sha256:{}", sha256::hex(b"A"))
        );
        assert_eq!(entry["resources"][2]["size"], 1);
        assert_eq!(found.read("notes", "refs/a.md").unwrap().2, b"A");
        assert!(found.read("notes", "escape.txt").is_none());
        assert!(found.read("notes", "../outside.txt").is_none());
        let kids = found.children("notes", "refs");
        assert_eq!(kids.len(), 2);

        let before = signature(std::slice::from_ref(&skills_dir));
        fs::write(found.get("notes").unwrap().dir.join("refs/c.md"), "C").unwrap();
        assert_ne!(before, signature(&[skills_dir]));
        let _ = fs::remove_dir_all(&root);
    }
}
