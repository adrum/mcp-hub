//! A SKILL.md's YAML frontmatter, checked against the Agent Skills rules the
//! way Reusser's ai-hub checks it: `name` is 1-64 lowercase letters, digits
//! and single hyphens, and `description` is 1-1024 characters.
//!
//! The parser covers the YAML that frontmatter uses: `key: value` scalars
//! (plain, single- or double-quoted, booleans, null, numbers), `|` and `>`
//! block scalars, nested mappings, `- item` lists and `[a, b]` flow lists.
//! Anything else is reported as invalid YAML, so a skill using it is
//! skipped (and logged) rather than misread.

use serde_json::{Map, Number, Value};

/// The frontmatter is copied into every skills/list entry; keep it small.
pub const MAX_BYTES: usize = 8 * 1024;

const INVALID: &str = "SKILL.md frontmatter is not valid YAML.";

/// `^(?=.{1,64}$)[a-z0-9]+(?:-[a-z0-9]+)*$`
pub fn valid_name(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .split('-')
            .all(|part| !part.is_empty() && part.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit()))
}

/// The YAML between the leading `---` lines, if there is one.
pub fn block(markdown: &str) -> Option<&str> {
    let rest = markdown
        .strip_prefix("---\n")
        .or_else(|| markdown.strip_prefix("---\r\n"))?;
    let mut offset = 0;
    for line in rest.split_inclusive('\n') {
        let bare = line.trim_end_matches('\n').trim_end_matches('\r');
        if bare == "---" {
            let body = &rest[..offset];
            return Some(
                body.strip_suffix("\r\n")
                    .or_else(|| body.strip_suffix('\n'))
                    .unwrap_or(body),
            );
        }
        offset += line.len();
    }
    None
}

/// Parse and check a SKILL.md's frontmatter. Errors are the messages a
/// person fixing the file needs.
pub fn parse(markdown: &str) -> Result<Map<String, Value>, String> {
    let yaml = block(markdown)
        .ok_or("SKILL.md must start with YAML frontmatter between --- lines.")?;
    if yaml.len() > MAX_BYTES {
        return Err("SKILL.md frontmatter is larger than 8 KB.".into());
    }
    let data = parse_yaml(yaml)?;
    let name = data.get("name").and_then(Value::as_str);
    let Some(name) = name.filter(|n| valid_name(n)) else {
        return Err(
            "The skill name must be 1-64 lowercase letters, numbers and single hyphens.".into(),
        );
    };
    let description = data.get("description").and_then(Value::as_str);
    match description {
        Some(d) if !d.trim().is_empty() => {
            if d.chars().count() > 1024 {
                return Err(format!(
                    "Skill [{name}] description is longer than 1024 characters."
                ));
            }
        }
        _ => return Err(format!("Skill [{name}] needs a description in its frontmatter.")),
    }
    Ok(data)
}

struct Line<'a> {
    indent: usize,
    /// The line without its indentation.
    text: &'a str,
    /// The whole line, for block scalars.
    raw: &'a str,
}

fn is_blank_or_comment(text: &str) -> bool {
    let t = text.trim();
    t.is_empty() || t.starts_with('#')
}

/// Parse a YAML document that must be a mapping.
pub fn parse_yaml(yaml: &str) -> Result<Map<String, Value>, String> {
    let lines: Vec<Line> = yaml
        .lines()
        .map(|raw| {
            let raw = raw.trim_end_matches('\r');
            let text = raw.trim_start_matches(' ');
            Line {
                indent: raw.len() - text.len(),
                text,
                raw,
            }
        })
        .collect();
    if lines.iter().any(|l| l.raw.starts_with('\t') || l.text.starts_with('\t')) {
        return Err(INVALID.into());
    }
    let mut i = 0;
    skip_blank(&lines, &mut i);
    if i >= lines.len() {
        return Err(
            "SKILL.md frontmatter is not valid YAML: it must be a mapping of keys to values.".into(),
        );
    }
    let indent = lines[i].indent;
    if indent != 0 || lines[i].text.starts_with("- ") || lines[i].text == "-" {
        return Err(
            "SKILL.md frontmatter is not valid YAML: it must be a mapping of keys to values.".into(),
        );
    }
    let map = mapping(&lines, &mut i, 0)?;
    skip_blank(&lines, &mut i);
    if i < lines.len() {
        return Err(INVALID.into());
    }
    Ok(map)
}

fn skip_blank(lines: &[Line], i: &mut usize) {
    while *i < lines.len() && is_blank_or_comment(lines[*i].text) {
        *i += 1;
    }
}

/// Split `key: rest` (or `key:`), with an optionally quoted key.
fn split_key(text: &str) -> Option<(String, &str)> {
    if let Some(q) = text.chars().next().filter(|c| *c == '"' || *c == '\'') {
        let end = text[1..].find(q)? + 1;
        let key = text[1..end].to_string();
        let after = text[end + 1..].strip_prefix(':')?;
        if !after.is_empty() && !after.starts_with(' ') {
            return None;
        }
        return Some((key, after.trim()));
    }
    let mut search = 0;
    loop {
        let pos = text[search..].find(':')? + search;
        let after = &text[pos + 1..];
        if after.is_empty() || after.starts_with(' ') {
            let key = text[..pos].trim_end();
            if key.is_empty() {
                return None;
            }
            return Some((key.to_string(), after.trim()));
        }
        search = pos + 1;
    }
}

fn mapping(lines: &[Line], i: &mut usize, indent: usize) -> Result<Map<String, Value>, String> {
    let mut map = Map::new();
    loop {
        skip_blank(lines, i);
        if *i >= lines.len() || lines[*i].indent < indent {
            return Ok(map);
        }
        let line = &lines[*i];
        if line.indent > indent || line.text.starts_with("- ") || line.text == "-" {
            return Err(INVALID.into());
        }
        let (key, rest) = split_key(line.text).ok_or(INVALID)?;
        *i += 1;
        let value = if rest.is_empty() || rest.starts_with('#') {
            nested(lines, i, indent)?
        } else if rest.starts_with('|') || rest.starts_with('>') {
            block_scalar(lines, i, indent, rest)?
        } else {
            scalar(rest)?
        };
        if map.insert(key, value).is_some() {
            return Err(INVALID.into());
        }
    }
}

/// The value under a `key:` with nothing after it: a nested mapping, a
/// list, or null.
fn nested(lines: &[Line], i: &mut usize, indent: usize) -> Result<Value, String> {
    skip_blank(lines, i);
    if *i >= lines.len() {
        return Ok(Value::Null);
    }
    let next = &lines[*i];
    let is_item = next.text.starts_with("- ") || next.text == "-";
    // YAML lets a list sit at the key's own indentation.
    if is_item && next.indent >= indent {
        return list(lines, i, next.indent);
    }
    if next.indent > indent {
        return mapping(lines, i, next.indent).map(Value::Object);
    }
    Ok(Value::Null)
}

fn list(lines: &[Line], i: &mut usize, indent: usize) -> Result<Value, String> {
    let mut items = Vec::new();
    loop {
        skip_blank(lines, i);
        if *i >= lines.len() || lines[*i].indent != indent {
            break;
        }
        let text = lines[*i].text;
        let Some(item) = text.strip_prefix("- ").or(if text == "-" { Some("") } else { None }) else {
            break;
        };
        *i += 1;
        let item = item.trim();
        if item.is_empty() {
            items.push(nested(lines, i, indent)?);
        } else if split_key(item).is_some() && !item.starts_with('"') && !item.starts_with('\'') {
            // Mappings inside lists aren't needed for frontmatter.
            return Err(INVALID.into());
        } else {
            items.push(scalar(item)?);
        }
    }
    if *i < lines.len() && !is_blank_or_comment(lines[*i].text) && lines[*i].indent > indent {
        return Err(INVALID.into());
    }
    Ok(Value::Array(items))
}

fn block_scalar(lines: &[Line], i: &mut usize, indent: usize, header: &str) -> Result<Value, String> {
    let header = header.split(" #").next().unwrap_or(header).trim();
    let folded = header.starts_with('>');
    let chomp = &header[1..];
    if !matches!(chomp, "" | "-" | "+") {
        return Err(INVALID.into());
    }
    let mut body: Vec<&str> = Vec::new();
    let mut content_indent: Option<usize> = None;
    while *i < lines.len() {
        let line = &lines[*i];
        if line.text.trim().is_empty() {
            body.push("");
            *i += 1;
            continue;
        }
        if line.indent <= indent {
            break;
        }
        let ci = *content_indent.get_or_insert(line.indent);
        if line.indent < ci {
            return Err(INVALID.into());
        }
        body.push(&line.raw[ci..]);
        *i += 1;
    }
    let trailing_blank = body.iter().rev().take_while(|l| l.is_empty()).count();
    let content = &body[..body.len() - trailing_blank];
    let mut text = String::new();
    if folded {
        let mut prev_blank = true;
        for line in content {
            if line.is_empty() {
                text.push('\n');
                prev_blank = true;
            } else {
                if !prev_blank && !text.ends_with('\n') {
                    text.push(' ');
                }
                text.push_str(line);
                prev_blank = false;
            }
        }
    } else {
        text = content.join("\n");
    }
    match chomp {
        "-" => {}
        "+" => {
            text.push('\n');
            for _ in 0..trailing_blank {
                text.push('\n');
            }
        }
        _ => {
            if !content.is_empty() {
                text.push('\n');
            }
        }
    }
    Ok(Value::String(text))
}

fn scalar(text: &str) -> Result<Value, String> {
    let text = text.trim();
    if let Some(body) = text.strip_prefix('"') {
        let (s, rest) = double_quoted(body)?;
        return after_quote(rest).map(|_| Value::String(s));
    }
    if let Some(body) = text.strip_prefix('\'') {
        let mut out = String::new();
        let mut chars = body.char_indices().peekable();
        while let Some((pos, c)) = chars.next() {
            if c == '\'' {
                if chars.peek().map(|(_, c)| *c) == Some('\'') {
                    chars.next();
                    out.push('\'');
                    continue;
                }
                return after_quote(&body[pos + 1..]).map(|_| Value::String(out));
            }
            out.push(c);
        }
        return Err(INVALID.into());
    }
    if let Some(inner) = text.strip_prefix('[') {
        let inner = inner.strip_suffix(']').ok_or(INVALID)?;
        return flow_list(inner);
    }
    if text.starts_with('{') || text.starts_with('&') || text.starts_with('*') || text.starts_with('!') {
        // Flow mappings, anchors, aliases and tags aren't supported.
        return Err(INVALID.into());
    }
    let plain = match text.find(" #") {
        Some(pos) => text[..pos].trim_end(),
        None => text,
    };
    Ok(plain_value(plain))
}

fn after_quote(rest: &str) -> Result<(), String> {
    let rest = rest.trim();
    if rest.is_empty() || rest.starts_with('#') {
        Ok(())
    } else {
        Err(INVALID.into())
    }
}

/// A double-quoted string body (after the opening quote): the string and
/// what follows the closing quote.
fn double_quoted(body: &str) -> Result<(String, &str), String> {
    let mut out = String::new();
    let mut chars = body.char_indices();
    while let Some((pos, c)) = chars.next() {
        match c {
            '"' => return Ok((out, &body[pos + 1..])),
            '\\' => {
                let (_, e) = chars.next().ok_or(INVALID)?;
                match e {
                    'n' => out.push('\n'),
                    't' => out.push('\t'),
                    'r' => out.push('\r'),
                    '0' => out.push('\0'),
                    '"' => out.push('"'),
                    '\\' => out.push('\\'),
                    '/' => out.push('/'),
                    ' ' => out.push(' '),
                    'u' => {
                        let hex: String = (0..4).filter_map(|_| chars.next().map(|(_, c)| c)).collect();
                        let code = u32::from_str_radix(&hex, 16).map_err(|_| INVALID)?;
                        out.push(char::from_u32(code).ok_or(INVALID)?);
                    }
                    _ => return Err(INVALID.into()),
                }
            }
            c => out.push(c),
        }
    }
    Err(INVALID.into())
}

fn flow_list(inner: &str) -> Result<Value, String> {
    let mut items = Vec::new();
    let mut current = String::new();
    let mut quote: Option<char> = None;
    for c in inner.chars() {
        match (quote, c) {
            (None, '"' | '\'') => {
                quote = Some(c);
                current.push(c);
            }
            (Some(q), c) if c == q => {
                quote = None;
                current.push(c);
            }
            (None, ',') => {
                items.push(std::mem::take(&mut current));
            }
            (None, '[' | ']' | '{' | '}') => return Err(INVALID.into()),
            _ => current.push(c),
        }
    }
    if quote.is_some() {
        return Err(INVALID.into());
    }
    items.push(current);
    let items: Vec<&String> = items.iter().filter(|s| !s.trim().is_empty()).collect();
    items
        .into_iter()
        .map(|s| scalar(s))
        .collect::<Result<Vec<_>, _>>()
        .map(Value::Array)
}

fn plain_value(text: &str) -> Value {
    match text {
        "" | "~" | "null" | "Null" | "NULL" => return Value::Null,
        "true" | "True" | "TRUE" => return Value::Bool(true),
        "false" | "False" | "FALSE" => return Value::Bool(false),
        _ => {}
    }
    let digits = text.strip_prefix(['-', '+']).unwrap_or(text);
    if !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit()) {
        if let Ok(n) = text.parse::<i64>() {
            return Value::Number(n.into());
        }
    }
    let looks_float = !digits.is_empty()
        && digits.bytes().all(|b| b.is_ascii_digit() || matches!(b, b'.' | b'e' | b'E' | b'-' | b'+'))
        && digits.bytes().next().is_some_and(|b| b.is_ascii_digit() || b == b'.')
        && digits.contains('.');
    if looks_float
        && let Ok(f) = text.parse::<f64>()
        && let Some(n) = Number::from_f64(f)
    {
        return Value::Number(n);
    }
    Value::String(text.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn parses_the_usual_frontmatter() {
        let md = "---\nname: pdf-tools\ndescription: >\n  Work with PDFs:\n  merge and split.\nlicense: \"MIT\"\nallowed-tools: [Read, 'Bash(git:*)']\nmetadata:\n  version: 1.2\n  internal: true\n  tags:\n    - a\n    - b\n---\n# Body\n";
        let fm = parse(md).unwrap();
        assert_eq!(
            Value::Object(fm),
            json!({
                "name": "pdf-tools",
                "description": "Work with PDFs: merge and split.\n",
                "license": "MIT",
                "allowed-tools": ["Read", "Bash(git:*)"],
                "metadata": {"version": 1.2, "internal": true, "tags": ["a", "b"]}
            })
        );
    }

    #[test]
    fn literal_blocks_and_chomping() {
        let fm = parse_yaml("a: |\n  one\n  two\n\nb: |-\n  x\nc: plain # comment\nd: 'it''s'\ne: \"q\\\"\\n\"\nf: ~\ng: 12\n").unwrap();
        assert_eq!(fm["a"], "one\ntwo\n");
        assert_eq!(fm["b"], "x");
        assert_eq!(fm["c"], "plain");
        assert_eq!(fm["d"], "it's");
        assert_eq!(fm["e"], "q\"\n");
        assert_eq!(fm["f"], Value::Null);
        assert_eq!(fm["g"], 12);
    }

    #[test]
    fn lists_at_the_key_indentation() {
        let fm = parse_yaml("tools:\n- a\n- b\nnext: 1\n").unwrap();
        assert_eq!(fm["tools"], json!(["a", "b"]));
        assert_eq!(fm["next"], 1);
    }

    #[test]
    fn checks_name_and_description() {
        let err = |md: &str| parse(md).unwrap_err();
        assert!(err("# no frontmatter").contains("must start with YAML frontmatter"));
        assert!(err("---\nname: Bad_Name\ndescription: x\n---\n").contains("lowercase"));
        assert!(err("---\nname: a--b\ndescription: x\n---\n").contains("lowercase"));
        assert!(err("---\nname: ok\n---\n").contains("needs a description"));
        assert!(err("---\nname: ok\ndescription: '   '\n---\n").contains("needs a description"));
        let long = format!("---\nname: ok\ndescription: {}\n---\n", "x".repeat(1025));
        assert!(err(&long).contains("longer than 1024"));
        assert!(err("---\n- a\n- b\n---\n").contains("mapping"));
        assert!(err("---\nname: ok\ndescription: {a: 1}\n---\n").contains("not valid YAML"));
        assert!(err("---\nname: ok\nname: again\ndescription: d\n---\n").contains("not valid YAML"));
    }

    #[test]
    fn names() {
        assert!(valid_name("a"));
        assert!(valid_name("pdf-tools-2"));
        assert!(!valid_name(""));
        assert!(!valid_name("-a"));
        assert!(!valid_name("a-"));
        assert!(!valid_name("a.b"));
        assert!(!valid_name(&"a".repeat(65)));
    }

    #[test]
    fn crlf_frontmatter() {
        let fm = parse("---\r\nname: win\r\ndescription: d\r\n---\r\nbody").unwrap();
        assert_eq!(fm["name"], "win");
    }
}
