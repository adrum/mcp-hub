//! Tool names the hub exposes: `<server>_<tool>`, made to fit MCP's
//! `^[a-zA-Z0-9_-]{1,64}$`.
//!
//! - Characters outside `[a-zA-Z0-9_-]` become `_`.
//! - A name longer than 64 characters is cut to 55 and given `_` plus 8
//!   hex digits of a hash of the server and tool names.
//! - When two pairs end up with the same name (server `a_b` tool `c` and
//!   server `a` tool `b_c` are both `a_b_c`), pairs are taken in
//!   (server, tool) order: the first keeps the plain name, later ones get
//!   the hashed form. So the result depends only on the set of pairs, not
//!   on registry or listing order.

use std::collections::HashSet;

pub const MAX_LEN: usize = 64;
const HASH_LEN: usize = 8;

/// FNV-1a, 64-bit: stable across builds and platforms (std's hashers
/// aren't guaranteed to be).
pub fn fnv64(bytes: &[u8]) -> u64 {
    let mut h: u64 = 0xcbf2_9ce4_8422_2325;
    for b in bytes {
        h ^= u64::from(*b);
        h = h.wrapping_mul(0x0000_0100_0000_01b3);
    }
    h
}

/// Characters outside `[a-zA-Z0-9_-]` become `_`; empty becomes `_`.
pub fn sanitize(s: &str) -> String {
    let out: String = s
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || matches!(c, '_' | '-') {
                c
            } else {
                '_'
            }
        })
        .collect();
    if out.is_empty() { "_".into() } else { out }
}

fn hashed(base: &str, key: &str) -> String {
    let keep = MAX_LEN - HASH_LEN - 1;
    let head: String = base.chars().take(keep).collect();
    let h = fnv64(key.as_bytes()) as u32;
    format!("{head}_{h:0width$x}", width = HASH_LEN)
}

/// Exposed names for `(server, tool)` pairs, in the same order as `pairs`.
pub fn assign(pairs: &[(String, String)]) -> Vec<String> {
    let mut order: Vec<usize> = (0..pairs.len()).collect();
    order.sort_by(|&a, &b| pairs[a].cmp(&pairs[b]));
    let mut used: HashSet<String> = HashSet::new();
    let mut out = vec![String::new(); pairs.len()];
    for i in order {
        let (server, tool) = &pairs[i];
        let base = format!("{}_{}", sanitize(server), sanitize(tool));
        let key = format!("{server}\0{tool}");
        let mut name = if base.len() <= MAX_LEN {
            base.clone()
        } else {
            hashed(&base, &key)
        };
        if used.contains(&name) {
            name = hashed(&base, &key);
        }
        let mut n = 1u32;
        while used.contains(&name) {
            name = hashed(&base, &format!("{key}\0{n}"));
            n += 1;
        }
        used.insert(name.clone());
        out[i] = name;
    }
    out
}

/// True when `name` matches `^[a-zA-Z0-9_-]{1,64}$`.
pub fn is_valid(name: &str) -> bool {
    (1..=MAX_LEN).contains(&name.len())
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-'))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn p(pairs: &[(&str, &str)]) -> Vec<(String, String)> {
        pairs
            .iter()
            .map(|(s, t)| (s.to_string(), t.to_string()))
            .collect()
    }

    #[test]
    fn prefixes_with_the_server_name() {
        assert_eq!(
            assign(&p(&[("blender", "get_scene"), ("glab", "mr-list")])),
            ["blender_get_scene", "glab_mr-list"]
        );
    }

    #[test]
    fn sanitizes_characters() {
        let names = assign(&p(&[("my.server", "do thing/now")]));
        assert_eq!(names, ["my_server_do_thing_now"]);
    }

    #[test]
    fn resolves_collisions_deterministically() {
        let a = assign(&p(&[("a_b", "c"), ("a", "b_c")]));
        let b = assign(&p(&[("a", "b_c"), ("a_b", "c")]));
        // ("a", "b_c") sorts first and keeps the plain name.
        assert_eq!(a[1], "a_b_c");
        assert_ne!(a[0], "a_b_c");
        assert!(a[0].starts_with("a_b_c_"));
        assert_eq!(a[0], b[1]);
        assert_eq!(a[1], b[0]);
        assert!(a.iter().all(|n| is_valid(n)));
    }

    #[test]
    fn duplicate_pairs_still_get_unique_names() {
        let names = assign(&p(&[("s", "t"), ("s", "t"), ("s", "t")]));
        let unique: HashSet<_> = names.iter().collect();
        assert_eq!(unique.len(), 3);
        assert!(names.iter().all(|n| is_valid(n)));
    }

    #[test]
    fn long_names_fit_and_stay_distinct() {
        let long_a = format!("{}_alpha", "x".repeat(70));
        let long_b = format!("{}_beta", "x".repeat(70));
        let names = assign(&p(&[("server", &long_a), ("server", &long_b)]));
        assert!(names.iter().all(|n| is_valid(n)), "{names:?}");
        assert_eq!(names[0].len(), MAX_LEN);
        assert_ne!(names[0], names[1]);
        // Stable across calls.
        assert_eq!(names, assign(&p(&[("server", &long_a), ("server", &long_b)])));
    }

    #[test]
    fn fnv_is_stable() {
        assert_eq!(fnv64(b""), 0xcbf2_9ce4_8422_2325);
        assert_eq!(fnv64(b"a"), 0xaf63_dc4c_8601_ec8c);
    }
}
