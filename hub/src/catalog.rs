//! The aggregated view the hub presents to every session: all enabled
//! servers' tools under prefixed names, a route from each exposed name back
//! to (server, tool), the servers' instructions merged into one text, and
//! the skills: the hub's own, then each server's under its own URI prefix.

use std::collections::HashMap;

use serde_json::{Value, json};

use crate::cache::Entry;
use crate::{names, skills};

#[derive(Debug, Default, PartialEq)]
pub struct Catalog {
    /// Tool definitions as sessions see them (renamed).
    pub tools: Vec<Value>,
    /// Exposed name → (server, original tool name).
    pub routes: HashMap<String, (String, String)>,
    /// The hub's `instructions` for `initialize`.
    pub instructions: String,
    /// `skills/list` as sessions see it: local skills, then servers'.
    pub skills: Vec<Value>,
    /// URI slug → server name, for servers' skill URIs.
    pub slugs: HashMap<String, String>,
    /// True when there's a skill source: a local skill, or a server that
    /// declares the skills extension. The hub only advertises the extension
    /// then.
    pub skills_enabled: bool,
}

impl Catalog {
    /// Build from each server's name and its tools entry. Servers are taken
    /// in name order so the listing is stable.
    pub fn build(sources: &[(String, Entry)], local_skills: &[Value]) -> Catalog {
        let mut sources: Vec<&(String, Entry)> = sources.iter().collect();
        sources.sort_by(|a, b| a.0.cmp(&b.0));
        let mut pairs = Vec::new();
        let mut defs = Vec::new();
        for (server, entry) in &sources {
            for tool in &entry.tools {
                let Some(name) = tool.get("name").and_then(Value::as_str) else {
                    continue;
                };
                pairs.push((server.clone(), name.to_string()));
                defs.push(tool.clone());
            }
        }
        let exposed = names::assign(&pairs);
        let mut tools = Vec::with_capacity(defs.len());
        let mut routes = HashMap::new();
        for ((pair, mut def), name) in pairs.into_iter().zip(defs).zip(exposed) {
            def["name"] = json!(name);
            tools.push(def);
            routes.insert(name, pair);
        }
        let server_names: Vec<String> = sources.iter().map(|(n, _)| n.clone()).collect();
        let slug_list = skills::assign_slugs(&server_names);
        let mut skill_list: Vec<Value> = local_skills.to_vec();
        let mut slugs = HashMap::new();
        for ((name, entry), slug) in sources.iter().zip(slug_list) {
            if let Some(list) = &entry.skills {
                skill_list.extend(list.iter().map(|e| skills::served(&slug, name, e)));
            }
            slugs.insert(slug, name.clone());
        }
        let skills_enabled =
            !local_skills.is_empty() || sources.iter().any(|(_, e)| e.offers_skills());
        Catalog {
            tools,
            routes,
            instructions: instructions(&sources),
            skills: skill_list,
            slugs,
            skills_enabled,
        }
    }

    pub fn route(&self, exposed: &str) -> Option<&(String, String)> {
        self.routes.get(exposed)
    }
}

fn instructions(sources: &[&(String, Entry)]) -> String {
    let mut text = String::from(
        "mcp-hub serves the tools of several MCP servers through one connection. \
         Each tool's name starts with its server's name and an underscore \
         (for example, a server named blender with a tool get_scene is blender_get_scene).",
    );
    if !sources.is_empty() {
        let list: Vec<&str> = sources.iter().map(|(n, _)| n.as_str()).collect();
        text.push_str(&format!(" Servers: {}.", list.join(", ")));
    }
    for (name, entry) in sources {
        if let Some(instr) = &entry.instructions {
            text.push_str(&format!(
                "\n\n## {name} (tools named {}_*)\n\n{instr}",
                names::sanitize(name)
            ));
        }
    }
    text
}

#[cfg(test)]
mod tests {
    use super::*;

    fn entry(tools: &[&str], instructions: Option<&str>) -> Entry {
        Entry {
            fingerprint: "f".into(),
            protocol_version: None,
            server_info: Value::Null,
            capabilities: json!({}),
            instructions: instructions.map(str::to_string),
            tools: tools
                .iter()
                .map(|t| json!({"name": t, "inputSchema": {"type": "object"}}))
                .collect(),
            skills: None,
            saved_at: 0,
        }
    }

    #[test]
    fn renames_and_routes() {
        let cat = Catalog::build(
            &[
                ("zeta".into(), entry(&["run"], None)),
                ("alpha".into(), entry(&["one", "two"], Some("Use alpha wisely."))),
            ],
            &[],
        );
        assert!(!cat.skills_enabled);
        assert!(cat.skills.is_empty());
        let names: Vec<&str> = cat
            .tools
            .iter()
            .map(|t| t["name"].as_str().unwrap())
            .collect();
        assert_eq!(names, ["alpha_one", "alpha_two", "zeta_run"]);
        assert_eq!(
            cat.route("zeta_run"),
            Some(&("zeta".to_string(), "run".to_string()))
        );
        assert_eq!(cat.tools[0]["inputSchema"]["type"], "object");
        assert!(cat.instructions.contains("## alpha (tools named alpha_*)\n\nUse alpha wisely."));
        assert!(!cat.instructions.contains("## zeta"));
        assert!(cat.instructions.contains("Servers: alpha, zeta."));
    }

    #[test]
    fn lists_local_then_server_skills() {
        let mut acme = entry(&[], None);
        acme.capabilities = json!({"extensions": {"io.modelcontextprotocol/skills": {}}});
        acme.skills = Some(vec![json!({
            "uri": "skill://acme-docs/SKILL.md",
            "frontmatter": {"name": "acme-docs"},
            "resources": "dynamic"
        })]);
        let local = vec![json!({"uri": "skill://acme-docs/SKILL.md"})];
        let cat = Catalog::build(&[("acme".into(), acme)], &local);
        assert!(cat.skills_enabled);
        let uris: Vec<&str> = cat.skills.iter().map(|s| s["uri"].as_str().unwrap()).collect();
        assert_eq!(
            uris,
            ["skill://acme-docs/SKILL.md", "skill://acme.connector/acme-docs/SKILL.md"]
        );
        assert_eq!(cat.slugs.get("acme").map(String::as_str), Some("acme"));
    }

    #[test]
    fn routes_collisions_to_the_right_server() {
        let cat = Catalog::build(
            &[
                ("a_b".into(), entry(&["c"], None)),
                ("a".into(), entry(&["b_c"], None)),
            ],
            &[],
        );
        assert_eq!(cat.route("a_b_c"), Some(&("a".to_string(), "b_c".to_string())));
        let other = cat
            .tools
            .iter()
            .map(|t| t["name"].as_str().unwrap().to_string())
            .find(|n| n != "a_b_c")
            .unwrap();
        assert_eq!(cat.route(&other), Some(&("a_b".to_string(), "c".to_string())));
    }
}
