//! The aggregated view the hub presents to every session: all enabled
//! servers' tools under prefixed names, a route from each exposed name back
//! to (server, tool), and the servers' instructions merged into one text.

use std::collections::HashMap;

use serde_json::{Value, json};

use crate::cache::Entry;
use crate::names;

#[derive(Debug, Default, PartialEq)]
pub struct Catalog {
    /// Tool definitions as sessions see them (renamed).
    pub tools: Vec<Value>,
    /// Exposed name → (server, original tool name).
    pub routes: HashMap<String, (String, String)>,
    /// The hub's `instructions` for `initialize`.
    pub instructions: String,
}

impl Catalog {
    /// Build from each server's name and its tools entry. Servers are taken
    /// in name order so the listing is stable.
    pub fn build(sources: &[(String, Entry)]) -> Catalog {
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
        Catalog {
            tools,
            routes,
            instructions: instructions(&sources),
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
            saved_at: 0,
        }
    }

    #[test]
    fn renames_and_routes() {
        let cat = Catalog::build(&[
            ("zeta".into(), entry(&["run"], None)),
            ("alpha".into(), entry(&["one", "two"], Some("Use alpha wisely."))),
        ]);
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
    fn routes_collisions_to_the_right_server() {
        let cat = Catalog::build(&[
            ("a_b".into(), entry(&["c"], None)),
            ("a".into(), entry(&["b_c"], None)),
        ]);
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
