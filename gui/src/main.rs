//! MCP Hub, mcp-hub's Mac app: a window to manage the MCP servers the hub shares and
//! the skills it serves, plus a menu bar icon that shows the hub's state.
//!
//! It's a thin wrapper over the `mcp-hub` CLI (see `cli`): everything it
//! shows comes from `mcp-hub status --watch --json`, and everything it does
//! runs an `mcp-hub` command. Quitting it stops nothing.

mod cli;
mod glyphs;
#[cfg(target_os = "macos")]
mod login_item;
#[cfg(target_os = "macos")]
mod menu_icon;
mod settings;
#[cfg(target_os = "macos")]
mod status_item;

use std::collections::BTreeSet;
use std::sync::OnceLock;
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use rune::{
    Align, App, AppHandle, AppSpec, Color, Cx, DisplayTarget, El, Icon, LoopSpec, MenuItem,
    OverlayPlacement, ScreenEdge, ScrollSpec, Shadow, TextEdit, TextStyle, Titlebar, Transition,
    Tx, WindowOptions, WindowSpec, col, el, icon, oklch, row, spacer, text, text_input,
};
use serde_json::Value;

use cli::{b, list, n, s};

const SIDEBAR: f32 = 216.0;
const TITLEBAR: f32 = 52.0;
const TOAST_FOR: Duration = Duration::from_millis(4200);

/// Which installed skills the list shows.
#[derive(Clone, Copy, PartialEq, Eq)]
enum SkillView {
    All,
    Claude,
    Agents,
    Hub,
    Apps,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Tab {
    Servers,
    Skills,
}

struct Toast {
    text: String,
    failed: bool,
    seq: u64,
    until: Instant,
}

/// An agent's server being added or edited in Settings › Agents.
pub struct AgentEdit {
    pub agent: String,
    /// The server's name before the edit; None when adding.
    pub original: Option<String>,
    pub name: TextEdit,
    pub command: TextEdit,
    pub url: TextEdit,
    pub env: TextEdit,
    pub remote: bool,
}

/// The server being edited.
struct Editing {
    name: String,
    /// A remote server: a URL and headers instead of a command and env.
    remote: bool,
    /// shared, per-session or per-project, as it was and as chosen.
    mode: String,
    was_mode: String,
    url: TextEdit,
    command: TextEdit,
    env: TextEdit,
    idle: TextEdit,
    /// Env keys it had, to unset the ones taken out.
    keys: Vec<String>,
}

struct State {
    me: AppHandle<State>,
    /// The latest snapshot (status, servers, skills); Null until the first.
    snap: Value,
    tab: Tab,
    toast: Option<Toast>,
    toast_seq: u64,
    /// The action running, by key, so its button shows a spinner.
    busy: BTreeSet<String>,
    // Servers
    adding: bool,
    add_name: TextEdit,
    add_command: TextEdit,
    add_env: TextEdit,
    add_remote: bool,
    add_mode: String,
    add_url: TextEdit,
    editing: Option<Editing>,
    removing: Option<String>,
    /// The hub server being moved to an agent, and whether to keep it too.
    moving: Option<String>,
    moving_keep: bool,
    /// The skill shown in the viewer (`skills show`'s answer).
    viewing: Option<Value>,
    // Skills
    /// Searching skills.sh.
    browse: TextEdit,
    found: Option<Value>,
    /// Audits by skills.sh id, loaded when a result is opened.
    audits: std::collections::BTreeMap<String, Value>,
    open_audit: Option<String>,
    /// Filters installed and server skills.
    skill_filter: TextEdit,
    skill_view: SkillView,
    confirm_manage_all: bool,
    /// What `skills check` found, by name (available, unchanged, failed).
    /// What `skills check` found, by name: each result (status, from, to).
    checks: Option<std::collections::BTreeMap<String, Value>>,
    source: TextEdit,
    /// What `skills add --list` found in the source.
    preview: Option<Value>,
    picked: BTreeSet<String>,
    folder: TextEdit,
    // Settings
    settings_tab: settings::Tab,
    show_at_launch: bool,
    show_in: settings::ShowIn,
    confirm_uninstall: bool,
    agents: Option<Value>,
    login: Option<bool>,
    /// `history`: whether session history is on, and what it holds.
    history: Option<Value>,
    confirm_history_delete: bool,
    /// `agents servers`: each agent's own MCP servers.
    agent_servers: Option<Value>,
    agent_edit: Option<AgentEdit>,
    /// (agent, server) waiting for a remove to be confirmed.
    agent_removing: Option<(String, String)>,
    /// The agent whose Move All is waiting to be confirmed.
    confirm_move_all: Option<String>,
}

impl State {
    /// Show an error without a transaction (it clears on the next one).
    fn toast_error(&mut self, e: String) {
        self.toast_seq += 1;
        self.toast = Some(Toast { text: e, failed: true, seq: self.toast_seq, until: Instant::now() + TOAST_FOR });
    }
}

// MARK: actions

fn toast(st: &mut State, tx: &mut Tx, text: impl Into<String>, failed: bool) {
    st.toast_seq += 1;
    st.toast = Some(Toast { text: text.into(), failed, seq: st.toast_seq, until: Instant::now() + TOAST_FOR });
    tx.wake_after(TOAST_FOR + Duration::from_millis(50));
}

fn args(list: &[&str]) -> Vec<String> {
    list.iter().map(|s| s.to_string()).collect()
}

/// Run a CLI command off the UI thread, then hand its result to `done`.
fn run(st: &mut State, key: &str, argv: Vec<String>, done: impl FnOnce(&mut State, &mut Tx, Result<Value, String>) + Send + 'static) {
    if !st.busy.insert(key.to_string()) {
        return;
    }
    let me = st.me.clone();
    let key = key.to_string();
    thread::spawn(move || {
        let result = cli::run(&argv);
        me.update(move |st, tx| {
            st.busy.remove(&key);
            done(st, tx, result);
        });
        refresh(&me);
    });
}

/// Read the servers and skills again now: an action can change files the
/// hub doesn't report on (skill links, say), and the live feed would only
/// catch up on its next tick.
fn refresh(me: &AppHandle<State>) {
    let skills = cli::run(&args(&["skills"]));
    let servers = cli::run(&args(&["servers"]));
    me.update(move |st, _| {
        if st.snap.is_object() {
            if let Ok(v) = skills {
                st.snap["skills"] = v;
            }
            if let Ok(v) = servers {
                st.snap["servers"] = v;
            }
        }
    });
}

/// What a `skills manage` run did, for a toast.
fn managed_message(v: &Value) -> (String, bool) {
    let results = list(v, &["results"]);
    let moved: Vec<&str> = results.iter().filter(|r| s(r, &["status"]) == "managed").map(|r| s(r, &["name"])).collect();
    let failed: Vec<String> = results.iter().filter(|r| s(r, &["status"]) == "failed").map(|r| format!("{}: {}", s(r, &["name"]), s(r, &["error"]))).collect();
    if !failed.is_empty() {
        return (failed.join("; "), true);
    }
    match moved.len() {
        1 => (format!("Moved {} into MCP Hub", moved[0]), false),
        n => (format!("Moved {n} skills into MCP Hub"), false),
    }
}

fn manage(st: &mut State, key: String, argv: Vec<String>) {
    run(st, &key, argv, |st, tx, r| match r {
        Ok(v) => {
            let (msg, failed) = managed_message(&v);
            toast(st, tx, msg, failed);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

/// Run a command whose answer is a message to show.
fn act(st: &mut State, key: &str, argv: Vec<String>) {
    run(st, key, argv, |st, tx, r| match r {
        Ok(v) => toast(st, tx, cli::message(&v, "Done"), false),
        Err(e) => toast(st, tx, e, true),
    });
}

fn copy(st: &mut State, tx: &mut Tx, what: &str, done: &str) {
    match cli::copy_to_clipboard(what) {
        Ok(()) => toast(st, tx, done, false),
        Err(e) => toast(st, tx, e, true),
    }
}

/// KEY=VALUE lines as repeated flags (--env, --header); the keys given.
fn pairs_args(text: &str, flag: &str, out: &mut Vec<String>) -> Result<Vec<String>, String> {
    let mut keys = Vec::new();
    for line in text.lines().map(str::trim).filter(|l| !l.is_empty() && !l.starts_with('#')) {
        let Some((k, _)) = line.split_once('=') else {
            return Err(format!("Write one KEY=VALUE per line, not {line:?}"));
        };
        keys.push(k.trim().to_string());
        out.push(flag.into());
        out.push(line.to_string());
    }
    Ok(keys)
}

fn add_server(st: &mut State, _tx: &mut Tx) {
    let (mut argv, flag) = if st.add_remote {
        (args(&["servers", "add", st.add_name.text.trim(), "--url", st.add_url.text.trim()]), "--header")
    } else {
        (args(&["servers", "add", st.add_name.text.trim(), "--command-line", st.add_command.text.trim()]), "--env")
    };
    if st.add_mode != "shared" {
        argv.push("--mode".into());
        argv.push(st.add_mode.clone());
    }
    if let Err(e) = pairs_args(&st.add_env.text, flag, &mut argv) {
        st.toast = None;
        st.toast_seq += 1;
        st.toast = Some(Toast { text: e, failed: true, seq: st.toast_seq, until: Instant::now() + TOAST_FOR });
        return;
    }
    let (remote, added) = (st.add_remote, st.add_name.text.trim().to_string());
    run(st, "add-server", argv, move |st, tx, r| match r {
        Ok(v) => {
            if remote {
                // Sign in now if it asks for it; the browser opens.
                sign_in(st, added.clone());
            }
            st.adding = false;
            st.add_name = TextEdit::new("");
            st.add_command = TextEdit::new("");
            st.add_url = TextEdit::new("");
            st.add_env = TextEdit::new("");
            st.add_mode = "shared".into();
            toast(st, tx, cli::message(&v, "Added"), false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

/// Sign the hub in to a remote server: the browser opens its sign-in page.
fn sign_in(st: &mut State, name: String) {
    run(st, &format!("signin-{name}"), args(&["servers", "login", &name]), |st, tx, r| match r {
        Ok(v) => toast(st, tx, cli::message(&v, "Signed in"), false),
        Err(e) => toast(st, tx, e, true),
    });
}

fn start_edit(st: &mut State, name: String) {
    st.removing = None;
    run(st, &format!("edit-{name}"), args(&["servers", "show", &name]), move |st, tx, r| match r {
        Ok(v) => {
            let mut cmd = vec![cli::quote(s(&v, &["command"]))];
            cmd.extend(list(&v, &["args"]).iter().filter_map(Value::as_str).map(cli::quote));
            let remote = !s(&v, &["url"]).is_empty();
            let env = v.get(if remote { "headers" } else { "env" }).and_then(Value::as_object).cloned().unwrap_or_default();
            let mut keys: Vec<String> = env.keys().cloned().collect();
            keys.sort();
            let env_text = keys
                .iter()
                .map(|k| format!("{k}={}", env[k].as_str().unwrap_or("")))
                .collect::<Vec<_>>()
                .join("\n");
            let mode = match s(&v, &["mode"]) {
                "" => "shared".to_string(),
                m => m.to_string(),
            };
            st.editing = Some(Editing {
                name,
                remote,
                was_mode: mode.clone(),
                mode,
                url: TextEdit::new(s(&v, &["url"])),
                command: TextEdit::new(if remote { String::new() } else { cmd.join(" ") }),
                env: TextEdit::new(env_text),
                idle: TextEdit::new(n(&v, &["idleTimeoutSecs"]).to_string()),
                keys,
            });
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn save_edit(st: &mut State, tx: &mut Tx) {
    let Some(e) = &st.editing else { return };
    let (mut argv, flag, unset) = if e.remote {
        (args(&["servers", "set", &e.name, "--url", e.url.text.trim()]), "--header", "--unset-header")
    } else {
        (args(&["servers", "set", &e.name, "--command-line", e.command.text.trim()]), "--env", "--unset-env")
    };
    if let Ok(idle) = e.idle.text.trim().parse::<u64>() {
        argv.push("--idle-timeout".into());
        argv.push(idle.to_string());
    }
    if e.mode != e.was_mode {
        argv.push("--mode".into());
        argv.push(e.mode.clone());
    }
    let kept = match pairs_args(&e.env.text, flag, &mut argv) {
        Ok(k) => k,
        Err(msg) => return toast(st, tx, msg, true),
    };
    for k in &e.keys {
        if !kept.contains(k) {
            argv.push(unset.into());
            argv.push(k.clone());
        }
    }
    let key = format!("save-{}", e.name);
    run(st, &key, argv, |st, tx, r| match r {
        Ok(v) => {
            st.editing = None;
            toast(st, tx, cli::message(&v, "Saved"), false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn find_skills(st: &mut State, _tx: &mut Tx) {
    let source = st.source.text.trim().to_string();
    if source.is_empty() {
        return;
    }
    st.preview = None;
    run(st, "preview", args(&["skills", "add", &source, "--list"]), |st, tx, r| match r {
        Ok(v) => {
            st.picked = list(&v, &["found"])
                .iter()
                .filter(|f| !b(f, &["installed"]))
                .map(|f| s(f, &["name"]).to_string())
                .collect();
            st.preview = Some(v);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn search_skills(st: &mut State, _tx: &mut Tx) {
    let q = st.browse.text.trim().to_string();
    if q.chars().count() < 2 {
        return;
    }
    let mut argv = args(&["skills", "find"]);
    argv.extend(q.split_whitespace().map(str::to_string));
    run(st, "browse", argv, |st, tx, r| match r {
        Ok(v) => {
            st.open_audit = None;
            st.found = Some(v);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn toggle_audits(st: &mut State, id: String) {
    if st.open_audit.as_deref() == Some(id.as_str()) {
        st.open_audit = None;
        return;
    }
    st.open_audit = Some(id.clone());
    if st.audits.contains_key(&id) {
        return;
    }
    let key = format!("audit-{id}");
    run(st, &key, args(&["skills", "audit", &id]), move |st, tx, r| match r {
        Ok(v) => {
            st.audits.insert(id, v);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn install_found(st: &mut State, source: String, skill: String) {
    let key = format!("get-{source}/{skill}");
    run(st, &key, args(&["skills", "add", &source, "--skill", &skill, "-y"]), move |st, tx, r| match r {
        Ok(_) => {
            if let Some(found) = st.found.as_mut().and_then(|f| f.get_mut("skills")).and_then(Value::as_array_mut) {
                for f in found.iter_mut() {
                    if f["source"] == source.as_str() && f["skillId"] == skill.as_str() {
                        f["installed"] = Value::Bool(true);
                    }
                }
            }
            toast(st, tx, format!("Installed {skill}"), false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn installs(count: u64) -> String {
    match count {
        1_000_000.. => format!("{:.1}M installs", count as f64 / 1e6).replace(".0M", "M"),
        1_000.. => format!("{:.1}K installs", count as f64 / 1e3).replace(".0K", "K"),
        _ => plural(count, "install", "installs"),
    }
}

fn audit_color(p: Palette, status: &str) -> Color {
    match status {
        "pass" => p.green,
        "warn" => p.orange,
        "fail" => p.red,
        _ => p.secondary,
    }
}

fn found_row(p: Palette, st: &State, f: &Value) -> El {
    let id = s(f, &["id"]).to_string();
    let skill = s(f, &["skillId"]).to_string();
    let source = s(f, &["source"]).to_string();
    let get_key = format!("get-{source}/{skill}");
    let action = if b(f, &["installed"]) {
        chip(p, "Installed", p.green)
    } else if st.busy.contains(&get_key) {
        spinner(p, 16.0)
    } else {
        let (src, sk) = (source.clone(), skill.clone());
        button(p, "Install", true).on_press(move |st: &mut State| install_found(st, src.clone(), sk.clone()))
    };
    let open = st.open_audit.as_deref() == Some(id.as_str());
    let audit_id = id.clone();
    let audits_btn = if st.busy.contains(&format!("audit-{id}")) {
        spinner(p, 16.0)
    } else {
        glyph_button(p, format!("audits-{id}"), &glyphs::SHIELD, format!("Security audits of {skill}"))
            .on_press(move |st: &mut State| toggle_audits(st, audit_id.clone()))
    };
    let mut card = col().w_full().child(
        row()
            .key(format!("found-{id}"))
            .w_full()
            .px(14.0)
            .py(10.0)
            .gap(12.0)
            .center_y()
            .child(tile(&glyphs::BOOK, hue_of(&source), 0.13, 28.0))
            .child(
                col()
                    .grow(1.0)
                    .shrink()
                    .gap(2.0)
                    .child(text(s(f, &["name"]).to_string()).font(font(13.0, 600.0)).color(p.text))
                    .child(text(format!("{source} · {}", installs(n(f, &["installs"])))).font(font(11.5, 450.0).features("tnum")).color(p.secondary).truncate()),
            )
            .child(audits_btn)
            .child(action),
    );
    if open && let Some(a) = st.audits.get(&id) {
        let list = list(a, &["audits"]);
        let mut lines = col().w_full().px(14.0).pl(54.0).pb(12.0).gap(6.0);
        if list.is_empty() {
            lines = lines.child(note(p, "No security audits yet. skills.sh audits a skill after its first install."));
        }
        for au in list {
            let status = s(au, &["status"]);
            let risk = match s(au, &["riskLevel"]).to_lowercase().as_str() {
                "" => String::new(),
                "none" => " · no known risk".into(),
                "safe" => " · safe".into(),
                r => format!(" · {r} risk"),
            };
            lines = lines.child(
                row()
                    .w_full()
                    .gap(8.0)
                    .child(chip(p, status, audit_color(p, status)))
                    .child(
                        col()
                            .grow(1.0)
                            .shrink()
                            .gap(1.0)
                            .child(text(format!("{}{risk}", s(au, &["provider"]))).font(font(12.0, 600.0)).color(p.text))
                            .child(text(s(au, &["summary"]).to_string()).w_full().wrap().max_lines(3).font(font(11.5, 450.0).lh(15.0)).color(p.secondary)),
                    ),
            );
        }
        let url = s(f, &["url"]).to_string();
        lines = lines.child(
            row().w_full().child(spacer()).child(button(p, "Open on skills.sh", false).on_press_tx(move |st: &mut State, tx| {
                if std::process::Command::new("/usr/bin/open").arg(&url).status().map(|s| !s.success()).unwrap_or(true) {
                    toast(st, tx, "Can't open the browser", true);
                }
            })),
        );
        card = card.child(lines);
    }
    card
}

fn install_picked(st: &mut State, _tx: &mut Tx) {
    let source = st.source.text.trim().to_string();
    let mut argv = args(&["skills", "add", &source, "-y"]);
    for name in &st.picked {
        argv.push("--skill".into());
        argv.push(name.clone());
    }
    run(st, "install", argv, |st, tx, r| match r {
        Ok(v) => {
            let names: Vec<&str> = list(&v, &["results"]).iter().map(|r| s(r, &["name"])).collect();
            let msg = format!("Installed {}", names.join(", "));
            st.preview = None;
            st.picked.clear();
            st.source = TextEdit::new("");
            toast(st, tx, msg, false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn add_folder(st: &mut State, _tx: &mut Tx) {
    let path = st.folder.text.trim().to_string();
    run(st, "add-folder", args(&["skills", "folders", "add", &path]), |st, tx, r| match r {
        Ok(v) => {
            st.folder = TextEdit::new("");
            toast(st, tx, cli::message(&v, "Added"), false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}


// MARK: look

#[derive(Clone, Copy)]
struct Palette {
    dark: bool,
    ink: Color,
    text: Color,
    secondary: Color,
    tertiary: Color,
    group: Color,
    hairline: Color,
    accent: Color,
    green: Color,
    orange: Color,
    red: Color,
    ground: Color,
    sidebar: Color,
}

fn palette(dark: bool) -> Palette {
    let ink = if dark { Color::WHITE } else { Color::BLACK };
    let hex = |h: &str| rune::color::hex(h).unwrap_or(Color::BLACK);
    Palette {
        dark,
        ink,
        text: ink.alpha(0.86),
        secondary: ink.alpha(if dark { 0.56 } else { 0.52 }),
        tertiary: ink.alpha(if dark { 0.32 } else { 0.3 }),
        group: hex(if dark { "#2b2b2b" } else { "#ffffff" }),
        hairline: hex(if dark { "#383838" } else { "#e3e3e3" }),
        accent: rune::tok::accent(0, dark),
        green: if dark { oklch(0.76, 0.17, 150.0) } else { oklch(0.62, 0.17, 150.0) },
        orange: if dark { oklch(0.78, 0.15, 65.0) } else { oklch(0.66, 0.16, 60.0) },
        red: if dark { oklch(0.70, 0.19, 25.0) } else { oklch(0.58, 0.21, 27.0) },
        ground: hex(if dark { "#1e1e1e" } else { "#f5f5f5" }),
        sidebar: hex(if dark { "#262626" } else { "#ebebeb" }),
    }
}

fn font(size: f32, weight: f32) -> TextStyle {
    TextStyle::new(size, weight)
}

fn mono(size: f32, weight: f32) -> TextStyle {
    font(size, weight).family(rune::tok::Family::SystemMono)
}

fn tile(glyph: &'static Icon, hue: f32, chroma: f32, size: f32) -> El {
    row()
        .size(size, size)
        .radius(size * 0.26)
        .continuous_corners()
        .gradient(oklch(0.74, chroma, hue), oklch(0.6, chroma, hue + 8.0))
        .border(0.5, Color::BLACK.alpha(0.08))
        .center()
        .child(icon(glyph, size * 0.62).color(Color::WHITE))
        .a11y_hidden()
}

fn hue_of(name: &str) -> f32 {
    (name.bytes().fold(7u32, |h, b| h.wrapping_mul(31).wrapping_add(b as u32)) % 360) as f32
}

fn live_dot(color: Color, live: bool) -> El {
    let dot = el().absolute(3.0, 3.0).size(7.0, 7.0).radius(3.5).fill(color);
    let mut holder = el().size(13.0, 13.0).a11y_hidden();
    if live {
        holder = holder.child(
            el().key("halo")
                .absolute(0.0, 0.0)
                .size(13.0, 13.0)
                .radius(6.5)
                .fill(color.alpha(0.32))
                .looping(LoopSpec::opacity(1.8, 0.0, 0.0, 1.0)),
        );
    }
    holder.child(dot)
}

fn spinner(p: Palette, size: f32) -> El {
    row()
        .size(size, size)
        .center()
        .child(icon(&glyphs::SPINNER, size).color(p.secondary).looping(LoopSpec::rotation(0.8)))
        .label("Working")
}

fn button(p: Palette, label: &str, primary: bool) -> El {
    let (fill, ink) = if primary {
        (p.accent, Color::WHITE)
    } else {
        (p.ink.alpha(if p.dark { 0.12 } else { 0.07 }), p.text)
    };
    row()
        .key(format!("button-{label}"))
        .h(24.0)
        .px(12.0)
        .radius(12.0)
        .center()
        .fill(fill)
        .hover(Color::WHITE.alpha(if primary { 0.14 } else { 0.06 }))
        .press(Color::BLACK.alpha(0.1))
        .press_scale(0.97)
        .role("button")
        .label(label.to_string())
        .child(text(label.to_string()).font(font(12.0, 590.0)).color(ink))
}

/// A button that shows a spinner while its action runs.
fn busy_button(p: Palette, st: &State, key: &str, label: &str, primary: bool) -> Option<El> {
    if st.busy.contains(key) {
        None
    } else {
        Some(button(p, label, primary))
    }
}

fn danger_button(p: Palette, label: &str) -> El {
    row()
        .key(format!("danger-{label}"))
        .h(24.0)
        .px(12.0)
        .radius(12.0)
        .center()
        .fill(p.red)
        .hover(Color::WHITE.alpha(0.14))
        .press(Color::BLACK.alpha(0.1))
        .role("button")
        .label(label.to_string())
        .child(text(label.to_string()).font(font(12.0, 590.0)).color(Color::WHITE))
}

fn glyph_button(p: Palette, key: String, glyph: &'static Icon, label: String) -> El {
    row()
        .key(key)
        .size(26.0, 26.0)
        .radius(6.0)
        .center()
        .hover(p.ink.alpha(0.06))
        .press(p.ink.alpha(0.1))
        .role("button")
        .label(label.clone())
        .help(label)
        .child(icon(glyph, 15.0).color(p.secondary))
}

fn switch(p: Palette, on: bool) -> El {
    let knob = el()
        .key("knob")
        .size(16.0, 16.0)
        .radius(8.0)
        .fill(Color::WHITE)
        .box_shadow(Shadow::core_animation(0.0, 0.5, 1.5, Color::BLACK.alpha(0.3)))
        .animate_layout();
    let track = row()
        .w(32.0)
        .h(18.0)
        .radius(9.0)
        .px(1.0)
        .center_y()
        .fill(if on { p.accent } else { p.ink.alpha(if p.dark { 0.2 } else { 0.11 }) })
        .role("switch")
        .checked(on);
    if on { track.justify_end().child(knob) } else { track.child(knob) }
}

fn chip(p: Palette, label: &str, color: Color) -> El {
    row()
        .h(18.0)
        .px(7.0)
        .radius(9.0)
        .center()
        .fill(color.alpha(if p.dark { 0.18 } else { 0.12 }))
        .child(text(label.to_string()).font(font(10.5, 620.0)).color(color))
}

fn section(p: Palette, title: &str, accessory: El) -> El {
    row()
        .w_full()
        .px(4.0)
        .center_y()
        .child(text(title.to_string()).font(font(13.0, 680.0)).color(p.text).role("heading").level(2))
        .child(spacer())
        .child(accessory)
}

fn note(p: Palette, t: &str) -> El {
    text(t.to_string()).w_full().wrap().px(4.0).font(font(12.0, 450.0).lh(16.0)).color(p.secondary)
}

fn group(p: Palette, rows: Vec<El>, inset: f32) -> El {
    let mut card = col()
        .w_full()
        .radius(10.0)
        .continuous_corners()
        .clip_rounded(10.0)
        .fill(p.group)
        .border(0.5, p.hairline);
    let count = rows.len();
    for (i, r) in rows.into_iter().enumerate() {
        card = card.child(r);
        if i + 1 < count {
            card = card.child(row().w_full().child(el().w(inset)).child(el().h(0.5).grow(1.0).fill(p.hairline)));
        }
    }
    card
}

fn empty_card(p: Palette, glyph: &'static Icon, title: &str, body: &str) -> El {
    col()
        .w_full()
        .padding(22.0)
        .gap(6.0)
        .center()
        .radius(10.0)
        .fill(p.group)
        .border(0.5, p.hairline)
        .child(icon(glyph, 28.0).color(p.tertiary))
        .child(text(title.to_string()).font(font(13.0, 600.0)).color(p.text))
        .child(text(body.to_string()).w_full().wrap().align(Align::Center).font(font(12.0, 450.0).lh(16.0)).color(p.secondary))
}

type EditOf = for<'a> fn(&'a mut State) -> &'a mut TextEdit;

fn field(p: Palette, edit: &TextEdit, key: &str, placeholder: &str, of: EditOf, submit: Option<fn(&mut State, &mut Tx)>) -> El {
    let mut input = text_input(edit, mono(12.0, 450.0))
        .single_line()
        .key(key.to_string())
        .label(placeholder.to_string())
        .w_full()
        .color(p.text)
        .placeholder(placeholder.to_string(), p.tertiary)
        .caret(p.text, p.accent.alpha(0.3))
        .on_edit(of);
    if let Some(f) = submit {
        input = input.on_submit(f);
    }
    el().w_full()
        .h(28.0)
        .px(8.0)
        .radius(6.0)
        .fill(p.ink.alpha(if p.dark { 0.08 } else { 0.04 }))
        .border(0.5, p.hairline)
        .center_y()
        .child(input)
}

/// A multi-line field where Return adds a line.
fn area(p: Palette, edit: &TextEdit, key: &str, placeholder: &str, of: EditOf) -> El {
    el().w_full()
        .min_h(64.0)
        .px(8.0)
        .py(6.0)
        .radius(6.0)
        .fill(p.ink.alpha(if p.dark { 0.08 } else { 0.04 }))
        .border(0.5, p.hairline)
        .child(
            text_input(edit, mono(12.0, 450.0).lh(17.0))
                .key(key.to_string())
                .label(placeholder.to_string())
                .w_full()
                .color(p.text)
                .placeholder(placeholder.to_string(), p.tertiary)
                .caret(p.text, p.accent.alpha(0.3))
                .on_edit(of)
                .on_submit(move |st: &mut State, _| {
                    of(st).insert("\n");
                }),
        )
}

fn labeled(p: Palette, label: &str, child: El) -> El {
    col()
        .w_full()
        .gap(4.0)
        .child(text(label.to_string()).font(font(11.5, 600.0)).color(p.secondary))
        .child(child)
}

/// A path under the home folder as ~/...
fn tilde(path: &str) -> String {
    match std::env::var("HOME") {
        Ok(home) if !home.is_empty() && path.starts_with(&format!("{home}/")) => format!("~{}", &path[home.len()..]),
        _ => path.to_string(),
    }
}

fn ago(unix: u64) -> String {
    let now = SystemTime::now().duration_since(UNIX_EPOCH).map(|d| d.as_secs()).unwrap_or(0);
    match now.saturating_sub(unix) {
        0..60 => "just now".into(),
        s @ 60..3600 => format!("{} min ago", s / 60),
        s @ 3600..86400 => format!("{} hr ago", s / 3600),
        s => format!("{} d ago", s / 86400),
    }
}

fn memory(kib: u64) -> String {
    if kib >= 1024 * 1024 {
        format!("{:.1} GB", kib as f64 / (1024.0 * 1024.0))
    } else {
        format!("{} MB", kib.div_ceil(1024))
    }
}

fn plural(count: u64, one: &str, many: &str) -> String {
    if count == 1 { format!("1 {one}") } else { format!("{count} {many}") }
}

// MARK: servers

fn state_of(p: Palette, running_hub: bool, srv: &Value) -> (String, Color) {
    match s(srv, &["state"]) {
        "disabled" => ("Off".into(), p.tertiary),
        _ if !running_hub => ("Hub off".into(), p.tertiary),
        "running" => ("Running".into(), p.green),
        "starting" => ("Starting".into(), p.orange),
        "backoff" => ("Restarting".into(), p.orange),
        "failed" => ("Failed".into(), p.red),
        "stopped" => ("Idle".into(), p.secondary),
        other => (other.to_string(), p.secondary),
    }
}

fn server_row(p: Palette, st: &State, srv: &Value) -> El {
    let name = s(srv, &["name"]).to_string();
    let hub_running = b(&st.snap, &["status", "running"]);
    let needs_sign_in = s(srv, &["auth"]) == "needs-sign-in";
    let (state, color) = if needs_sign_in && hub_running { ("Signed out".into(), p.orange) } else { state_of(p, hub_running, srv) };
    let enabled = b(srv, &["enabled"]);
    let running = s(srv, &["state"]) == "running";
    let mut meta = Vec::new();
    if running {
        if n(srv, &["memoryKiB"]) > 0 {
            meta.push(memory(n(srv, &["memoryKiB"])));
        }
        meta.push(plural(n(srv, &["sessions"]), "session", "sessions"));
        let instances = list(srv, &["instances"]).iter().filter(|i| s(i, &["state"]) == "running").count();
        if instances > 0 {
            meta.push(plural(instances as u64, "process", "processes"));
        }
    }
    match srv.get("tools").and_then(Value::as_u64) {
        Some(t) => meta.push(plural(t, "tool", "tools")),
        None if enabled => meta.push("tools not known yet".into()),
        None => {}
    }
    if let Some(k) = srv.get("skills").and_then(Value::as_u64).filter(|k| *k > 0) {
        meta.push(plural(k, "skill", "skills"));
    }
    if n(srv, &["lastCall"]) > 0 {
        meta.push(format!("used {}", ago(n(srv, &["lastCall"]))));
    }
    let mut info = col()
        .grow(1.0)
        .shrink()
        .gap(2.0)
        .child(
            row()
                .gap(6.0)
                .center_y()
                .child(text(name.clone()).font(font(13.0, 600.0)).color(if enabled { p.text } else { p.secondary }))
                .child(live_dot(color, n(srv, &["inFlight"]) > 0))
                .child(text(state).font(font(11.0, 600.0)).color(color))
                .child(if b(srv, &["remote"]) { chip(p, "Remote", p.accent) } else { el() })
                .child(match s(srv, &["mode"]) {
                    "per-session" => chip(p, "Per session", p.secondary),
                    "per-project" => chip(p, "Per project", p.secondary),
                    _ => el(),
                })
                .child(if s(srv, &["auth"]) == "signed-in" { chip(p, "Signed in", p.green) } else { el() }),
        )
        .child(text(meta.join(" · ")).font(font(11.5, 450.0).features("tnum")).color(p.secondary).wrap());
    let command = s(srv, &["command"]).to_string();
    info = info.child(text(command.clone()).font(mono(10.5, 450.0)).color(p.tertiary).truncate().help(command));
    let err = s(srv, &["lastError"]);
    if !err.is_empty() && s(srv, &["state"]) != "running" && !needs_sign_in {
        info = info.child(text(err.to_string()).w_full().wrap().max_lines(2).font(font(11.0, 500.0).lh(14.0)).color(p.red));
    }

    let trailing = if st.removing.as_deref() == Some(name.as_str()) {
        let gone = name.clone();
        row()
            .gap(6.0)
            .center_y()
            .child(text(format!("Remove {name}?")).font(font(12.0, 500.0)).color(p.secondary))
            .child(button(p, "Keep", false).on_press(|st: &mut State| st.removing = None))
            .child(danger_button(p, "Remove").on_press(move |st: &mut State| {
                st.removing = None;
                act(st, &format!("remove-{gone}"), args(&["servers", "remove", &gone]));
            }))
    } else {
        let (edit, ask, flip, restart) = (name.clone(), name.clone(), name.clone(), name.clone());
        let mut r = row().gap(4.0).center_y();
        if s(srv, &["auth"]) == "needs-sign-in" {
            let who = name.clone();
            r = r.child(match busy_button(p, st, &format!("signin-{name}"), "Sign In", true) {
                None => spinner(p, 16.0),
                Some(b) => b.help("Open the server's sign-in page in your browser").on_press(move |st: &mut State| sign_in(st, who.clone())),
            });
            r = r.child(el().w(4.0));
        }
        if running {
            r = r.child(
                glyph_button(p, format!("restart-{name}"), &glyphs::POWER, format!("Restart {name}"))
                    .on_press(move |st: &mut State| act(st, &format!("restart-{restart}"), args(&["servers", "restart", &restart]))),
            );
        }
        r = r
            .child(match st.busy.contains(&format!("edit-{name}")) {
                true => spinner(p, 16.0),
                false => glyph_button(p, format!("edit-{name}"), &glyphs::GEAR, format!("Edit {name}"))
                    .on_press(move |st: &mut State| start_edit(st, edit.clone())),
            })
            .child({
                let mv = name.clone();
                glyph_button(p, format!("move-{name}"), &glyphs::MOVE_OUT, format!("Move {name} to an agent")).on_press(move |st: &mut State| {
                    if st.moving.as_deref() == Some(mv.as_str()) {
                        st.moving = None;
                        return;
                    }
                    st.moving = Some(mv.clone());
                    st.moving_keep = false;
                    st.editing = None;
                    if st.agent_servers.is_none() {
                        settings::load_agents(st);
                    }
                })
            })
            .child(
                glyph_button(p, format!("remove-{name}"), &glyphs::TRASH, format!("Remove {name}"))
                    .on_press(move |st: &mut State| st.removing = Some(ask.clone())),
            )
            .child(el().w(6.0))
            .child(
                switch(p, enabled)
                    .key(format!("enable-{name}"))
                    .label(format!("Turn {name} on or off"))
                    .on_press(move |st: &mut State| {
                        let verb = if enabled { "disable" } else { "enable" };
                        act(st, &format!("enable-{flip}"), args(&["servers", verb, &flip]));
                    }),
            );
        r
    };
    let mut card = col().w_full().child(
        row()
            .key(format!("server-{name}"))
            .w_full()
            .px(14.0)
            .py(10.0)
            .gap(12.0)
            .center_y()
            .child(tile(&glyphs::SERVER, hue_of(&name), if enabled { 0.13 } else { 0.0 }, 30.0))
            .child(info)
            .child(trailing),
    );
    if let Some(e) = st.editing.as_ref().filter(|e| e.name == name) {
        card = card.child(edit_form(p, st, e));
    }
    if st.moving.as_deref() == Some(name.as_str()) {
        card = card.child(move_panel(p, st, &name, b(srv, &["remote"])));
    }
    card
}

/// Move a hub server to one of the installed agents (or copy it, keeping
/// it in the hub too).
fn move_panel(p: Palette, st: &State, name: &str, remote: bool) -> El {
    let mut agents = row().gap(6.0).center_y().flex_wrap();
    let mut note_text = String::new();
    match st.agent_servers.as_ref() {
        None => agents = agents.child(spinner(p, 16.0)),
        Some(v) => {
            for rep in list(v, &["agents"]) {
                if !b(rep, &["installed"]) {
                    continue;
                }
                let (id, label) = (s(rep, &["agent"]).to_string(), s(rep, &["name"]).to_string());
                if remote && id == "claude-desktop" {
                    note_text = "Claude Desktop adds remote servers under Settings › Connectors.".into();
                    continue;
                }
                let key = format!("move-{name}-{id}");
                let (server, keep) = (name.to_string(), st.moving_keep);
                agents = agents.child(match busy_button(p, st, &key, &label, false) {
                    None => spinner(p, 16.0),
                    Some(btn) => btn.on_press(move |st: &mut State| {
                        let mut argv = args(&["servers", "move", &server, "--to", &id]);
                        if keep {
                            argv.push("--keep".into());
                        }
                        run(st, &format!("move-{server}-{id}"), argv, |st, tx, r| match r {
                            Ok(v) => {
                                st.moving = None;
                                settings::load_agents(st);
                                let done = list(&v, &["results"]).first().map(|r| s(r, &["status"]) == "copied").unwrap_or(false);
                                toast(st, tx, if done { "Copied to the agent; it stays in the hub too" } else { "Moved to the agent" }, false);
                            }
                            Err(e) => toast(st, tx, e, true),
                        });
                    }),
                });
            }
        }
    }
    let keep = st.moving_keep;
    let mut panel = col()
        .key(format!("move-panel-{name}"))
        .w_full()
        .px(14.0)
        .pb(12.0)
        .pl(56.0)
        .gap(8.0)
        .transition(Transition::opacity())
        .child(
            row()
                .w_full()
                .gap(8.0)
                .center_y()
                .child(text(format!("Run {name} in an agent instead")).font(font(12.0, 600.0)).color(p.text))
                .child(spacer())
                .child(text("Keep it in the hub too").font(font(11.5, 500.0)).color(p.secondary))
                .child(switch(p, keep).key(format!("move-keep-{name}")).label("Keep it in the hub too").on_press(move |st: &mut State| st.moving_keep = !keep)),
        )
        .child(agents);
    if !note_text.is_empty() {
        panel = panel.child(note(p, &note_text));
    }
    panel.child(note(
        p,
        if keep {
            "The agent gets its own copy; every other agent keeps getting it through the hub."
        } else {
            "The agent runs its own copy, and the hub stops serving it, so other agents lose it unless they have their own."
        },
    ))
}

fn edit_form(p: Palette, st: &State, e: &Editing) -> El {
    let save_key = format!("save-{}", e.name);
    col()
        .key(format!("edit-form-{}", e.name))
        .w_full()
        .px(14.0)
        .pb(14.0)
        .pl(56.0)
        .gap(10.0)
        .transition(Transition::opacity())
        .child(if e.remote {
            labeled(p, "URL", field(p, &e.url, "edit-url", "https://example.com/mcp", |st| &mut st.editing.as_mut().unwrap().url, None))
        } else {
            labeled(p, "Command", field(p, &e.command, "edit-command", "command and arguments", |st| &mut st.editing.as_mut().unwrap().command, None))
        })
        .child(labeled(
            p,
            if e.remote { "Headers (one KEY=VALUE per line)" } else { "Environment (one KEY=VALUE per line)" },
            area(p, &e.env, "edit-env", if e.remote { "Authorization=Bearer ..." } else { "API_KEY=..." }, |st| &mut st.editing.as_mut().unwrap().env),
        ))
        .child(labeled(
            p,
            "Runs",
            mode_picker(p, "edit", &e.mode, |st, m| {
                if let Some(e) = st.editing.as_mut() {
                    e.mode = m;
                }
            }),
        ))
        .child(labeled(p, "Stop after idle (seconds)", row().w(160.0).child(field(p, &e.idle, "edit-idle", "600", |st| &mut st.editing.as_mut().unwrap().idle, None))))
        .child(
            row()
                .w_full()
                .gap(8.0)
                .child(if e.remote {
                    let (who, key) = (e.name.clone(), format!("signout-{}", e.name));
                    busy_button(p, st, &key, "Sign Out", false).map_or_else(
                        || spinner(p, 16.0),
                        |b| b.help("Forget the hub's sign-in to this server").on_press(move |st: &mut State| act(st, &format!("signout-{who}"), args(&["servers", "logout", &who]))),
                    )
                } else {
                    el()
                })
                .child(spacer())
                .child(button(p, "Cancel", false).on_press(|st: &mut State| st.editing = None))
                .child(busy_button(p, st, &save_key, "Save", true).map_or_else(|| spinner(p, 16.0), |b| b.on_press_tx(save_edit))),
        )
}

/// How a server runs: one process for every session, one per session, or
/// one per project folder.
fn mode_picker(p: Palette, prefix: &str, current: &str, set: fn(&mut State, String)) -> El {
    let options = [
        ("shared", "One for all sessions", "One process every session shares (the default)"),
        ("per-session", "One per session", "For servers that keep state for whoever uses them, like an app they drive"),
        ("per-project", "One per project", "For servers that work on the folder a session runs in, like a repository"),
    ];
    let mut seg = row().padding(2.0).gap(2.0).radius(8.0).fill(p.ink.alpha(if p.dark { 0.08 } else { 0.05 })).role("radiogroup").label("Runs");
    for (id, label, help) in options {
        let on = current == id;
        seg = seg.child(
            row()
                .key(format!("{prefix}-mode-{id}"))
                .h(24.0)
                .px(10.0)
                .radius(6.0)
                .center()
                .fill(if on { p.group } else { Color::TRANSPARENT })
                .hover(p.ink.alpha(0.05))
                .role("radio")
                .checked(on)
                .label(label)
                .help(help)
                .child(text(label).font(font(11.5, if on { 620.0 } else { 520.0 })).color(if on { p.text } else { p.secondary }))
                .on_press(move |st: &mut State| set(st, id.to_string())),
        );
    }
    row().child(seg)
}

/// Local (a command) or Remote (a URL) for the add form.
fn kind_toggle(p: Palette, remote: bool) -> El {
    let seg = |label: &'static str, on: bool, value: bool| {
        row()
            .key(format!("add-kind-{label}"))
            .h(22.0)
            .px(10.0)
            .radius(6.0)
            .center()
            .fill(if on { p.group } else { Color::TRANSPARENT })
            .hover(p.ink.alpha(0.05))
            .role("tab")
            .checked(on)
            .label(label)
            .child(text(label).font(font(11.5, if on { 620.0 } else { 520.0 })).color(if on { p.text } else { p.secondary }))
            .on_press(move |st: &mut State| st.add_remote = value)
    };
    row()
        .padding(2.0)
        .gap(2.0)
        .radius(8.0)
        .fill(p.ink.alpha(if p.dark { 0.08 } else { 0.05 }))
        .role("tablist")
        .child(seg("Local", !remote, false))
        .child(seg("Remote", remote, true))
}

fn add_form(p: Palette, st: &State) -> El {
    col()
        .key("add-form")
        .w_full()
        .padding(16.0)
        .gap(10.0)
        .radius(10.0)
        .fill(p.group)
        .border(0.5, p.hairline)
        .transition(Transition::opacity().combined(Transition::scale(0.98)))
        .child(row().w_full().center_y().child(text("Add an MCP server").font(font(13.0, 650.0)).color(p.text)).child(spacer()).child(kind_toggle(p, st.add_remote)))
        .child(note(
            p,
            if st.add_remote {
                "The hub connects to it over Streamable HTTP the first time an agent calls it, and every session shares the connection. Put API keys in headers; if it needs a sign-in, your browser opens to sign the hub in once."
            } else {
                "It starts the first time an agent calls it, and every session shares the one process."
            },
        ))
        .child(labeled(p, "Name", field(p, &st.add_name, "add-name", "sentry", |st| &mut st.add_name, None)))
        .child(labeled(p, "Runs", mode_picker(p, "add", &st.add_mode, |st, m| st.add_mode = m)))
        .child(if st.add_remote {
            labeled(p, "URL", field(p, &st.add_url, "add-url", "https://example.com/mcp", |st| &mut st.add_url, Some(add_server)))
        } else {
            labeled(p, "Command", field(p, &st.add_command, "add-command", "npx -y @sentry/mcp-server", |st| &mut st.add_command, Some(add_server)))
        })
        .child(if st.add_remote {
            labeled(p, "Headers (optional, one KEY=VALUE per line)", area(p, &st.add_env, "add-env", "Authorization=Bearer ...", |st| &mut st.add_env))
        } else {
            labeled(p, "Environment (optional, one KEY=VALUE per line)", area(p, &st.add_env, "add-env", "SENTRY_ACCESS_TOKEN=...", |st| &mut st.add_env))
        })
        .child(
            row()
                .w_full()
                .gap(8.0)
                .child(spacer())
                .child(button(p, "Cancel", false).on_press(|st: &mut State| st.adding = false))
                .child(busy_button(p, st, "add-server", "Add Server", true).map_or_else(|| spinner(p, 16.0), |b| b.on_press_tx(add_server))),
        )
}

fn servers_page(p: Palette, st: &State) -> El {
    let servers = list(&st.snap, &["servers", "servers"]);
    let mut page = col().w_full().gap(14.0);
    if st.adding {
        page = page.child(add_form(p, st));
    }
    if servers.is_empty() {
        if !st.adding {
            page = page.child(empty_card(
                p,
                &glyphs::HUB,
                "No servers yet",
                "Add one, or import the servers Claude Code runs (Settings › Agents). Every agent session then shares one copy of each.",
            ));
        }
    } else {
        page = page.child(group(p, servers.iter().map(|srv| server_row(p, st, srv)).collect(), 56.0));
    }
    if offer_xcode_tools(servers, xcode_has_tools()) {
        page = page.child(xcode_card(p, st));
    }
    for sk in list(&st.snap, &["servers", "skipped"]) {
        page = page.child(warning(p, &format!("{}: {}", s(sk, &["name"]), s(sk, &["reason"]))));
    }
    page
}

/// Whether the selected Xcode has `mcpbridge`, its tools as an MCP server.
/// Read from the link `xcode-select` keeps: running `xcrun` on a Mac without
/// developer tools asks to install them.
fn xcode_has_tools() -> bool {
    cfg!(target_os = "macos") && std::path::Path::new("/var/db/xcode_select_link/usr/bin/mcpbridge").exists()
}

/// Offer Xcode's tools until a server runs them (or has taken the name).
fn offer_xcode_tools(servers: &[Value], has_tools: bool) -> bool {
    has_tools && !servers.iter().any(|srv| s(srv, &["name"]) == "xcode" || s(srv, &["command"]).contains("mcpbridge"))
}

fn xcode_card(p: Palette, st: &State) -> El {
    let add = match st.busy.contains("add-xcode") {
        true => spinner(p, 16.0),
        false => button(p, "Add Xcode Tools", false)
            .on_press(|st: &mut State| act(st, "add-xcode", args(&["servers", "add", "xcode", "--", "xcrun", "mcpbridge"]))),
    };
    col()
        .w_full()
        .gap(8.0)
        .child(section(p, "Xcode", add))
        .child(note(p, "Give your agents Xcode's own tools, which some of Apple's skills use. They work on the project open in Xcode and can change it, and Xcode may ask you to allow the connection."))
}

fn warning(p: Palette, t: &str) -> El {
    row()
        .w_full()
        .px(12.0)
        .py(8.0)
        .gap(8.0)
        .radius(8.0)
        .fill(p.orange.alpha(if p.dark { 0.14 } else { 0.1 }))
        .child(icon(&glyphs::ALERT, 14.0).color(p.orange))
        .child(text(t.to_string()).grow(1.0).shrink().wrap().font(font(12.0, 500.0).lh(15.0)).color(p.text))
}

// MARK: skills

fn skills_page(p: Palette, st: &State) -> El {
    let skills = &st.snap["skills"];
    let mut page = col().w_full().gap(18.0);

    // Browse skills.sh
    let search_btn = busy_button(p, st, "browse", "Search", true).map_or_else(|| spinner(p, 16.0), |b| b.on_press_tx(search_skills));
    let mut browse = col()
        .w_full()
        .gap(10.0)
        .child(section(p, "Browse skills.sh", el()))
        .child(note(p, "Search the open skills directory. Check a skill's security audits before you install it."))
        .child(
            row()
                .w_full()
                .gap(8.0)
                .center_y()
                .child(el().grow(1.0).child(field(p, &st.browse, "browse-query", "react native, deploy, testing…", |st| &mut st.browse, Some(search_skills))))
                .child(search_btn)
                .child(if st.found.is_some() {
                    button(p, "Clear", false).on_press(|st: &mut State| {
                        st.found = None;
                        st.open_audit = None;
                        st.browse = TextEdit::new("");
                    })
                } else {
                    el()
                }),
        );
    if let Some(found) = &st.found {
        let hits = list(found, &["skills"]);
        if hits.is_empty() {
            browse = browse.child(note(p, &format!("Nothing on skills.sh matches \u{201c}{}\u{201d}.", s(found, &["query"]))));
        } else {
            browse = browse.child(group(p, hits.iter().map(|f| found_row(p, st, f)).collect(), 54.0));
        }
    }
    page = page.child(browse);

    // Install
    let mut install = col().w_full().gap(10.0).child(section(p, "Install from a source", el()));
    let find_btn = busy_button(p, st, "preview", "Find Skills", true).map_or_else(|| spinner(p, 16.0), |b| b.on_press_tx(find_skills));
    install = install
        .child(note(p, "From a GitHub repo (owner/repo), any git URL, or a folder on this Mac. MCP Hub keeps the files and links them into ~/.claude/skills for Claude Code and ~/.agents/skills for Codex and npx skills; turn on Hub to serve one to every agent."))
        .child(
            row()
                .w_full()
                .gap(8.0)
                .center_y()
                .child(el().grow(1.0).child(field(p, &st.source, "skill-source", "owner/repo", |st| &mut st.source, Some(find_skills))))
                .child(find_btn),
        );
    if let Some(preview) = &st.preview {
        let found = list(preview, &["found"]);
        let rows: Vec<El> = found
            .iter()
            .map(|f| {
                let name = s(f, &["name"]).to_string();
                let installed = b(f, &["installed"]);
                let on = st.picked.contains(&name);
                let toggle = name.clone();
                let mut info = col()
                    .grow(1.0)
                    .shrink()
                    .gap(2.0)
                    .child(row().gap(6.0).center_y().child(text(name.clone()).font(font(13.0, 600.0)).color(p.text)).child(if installed { chip(p, "Installed", p.green) } else { el() }))
                    .child(text(s(f, &["description"]).to_string()).w_full().wrap().max_lines(3).font(font(11.5, 450.0).lh(15.0)).color(p.secondary));
                let scripts: Vec<&str> = list(f, &["scripts"]).iter().filter_map(Value::as_str).collect();
                if !scripts.is_empty() {
                    info = info.child(text(format!("Includes scripts your agent may run: {}", scripts.join(", "))).w_full().wrap().font(font(11.0, 500.0)).color(p.orange));
                }
                row()
                    .key(format!("found-{name}"))
                    .w_full()
                    .px(14.0)
                    .py(10.0)
                    .gap(12.0)
                    .center_y()
                    .child(tile(&glyphs::BOOK, 285.0, 0.13, 28.0))
                    .child(info)
                    .child(switch(p, on).label(format!("Install {name}")).on_press(move |st: &mut State| {
                        if !st.picked.remove(&toggle) {
                            st.picked.insert(toggle.clone());
                        }
                    }))
            })
            .collect();
        install = install.child(group(p, rows, 54.0));
        let count = st.picked.len();
        let label = if count == 1 { "Install 1 Skill".to_string() } else { format!("Install {count} Skills") };
        let mut actions = row().w_full().gap(8.0).child(spacer()).child(button(p, "Cancel", false).on_press(|st: &mut State| st.preview = None));
        if count > 0 {
            actions = actions.child(busy_button(p, st, "install", &label, true).map_or_else(|| spinner(p, 16.0), |b| b.on_press_tx(install_picked)));
        }
        install = install.child(actions);
    }
    page = page.child(install);

    // Installed
    let filter = st.skill_filter.text.trim().to_lowercase();
    let matches = |v: &Value| {
        filter.is_empty()
            || ["name", "description", "source", "server"].iter().any(|k| s(v, &[k]).to_lowercase().contains(&filter))
    };
    let all_installed = list(skills, &["installed"]);
    let in_view = |v: SkillView, i: &Value| match v {
        SkillView::All => true,
        SkillView::Claude => !s(i, &["claude"]).is_empty(),
        SkillView::Agents => !s(i, &["agentsFolder"]).is_empty(),
        SkillView::Hub => b(i, &["hub"]),
        SkillView::Apps => s(i, &["kind"]) == "app",
    };
    let installed: Vec<&Value> = all_installed.iter().filter(|i| matches(i) && in_view(st.skill_view, i)).collect();
    let unmanaged = all_installed
        .iter()
        .filter(|i| !b(i, &["managed"]) && i["copies"].is_null() && (s(i, &["claude"]) == "folder" || s(i, &["agentsFolder"]) == "folder"))
        .count();
    let available = st.checks.as_ref().map_or(0, |c| c.values().filter(|v| s(v, &["status"]) == "available").count());
    let updates = if st.busy.contains("check") || st.busy.contains("update-all") {
        spinner(p, 16.0)
    } else if available > 0 {
        button(p, &format!("Update {}", if available == 1 { "1 Skill".to_string() } else { format!("{available} Skills") }), true)
            .on_press(|st: &mut State| act_update(st, None))
    } else if all_installed.iter().any(|i| s(i, &["kind"]) == "source") {
        let label = if st.checks.is_some() { "Up to Date · Check Again" } else { "Check for Updates" };
        button(p, label, false).on_press(check_updates)
    } else {
        el()
    };
    let mut inst = col().w_full().gap(10.0).child(section(p, "Installed", updates));
    if all_installed.is_empty() {
        inst = inst.child(note(p, "No skills installed yet."));
    } else {
        let views = [(SkillView::All, "All"), (SkillView::Claude, "Claude Code"), (SkillView::Agents, "Agents"), (SkillView::Hub, "Hub"), (SkillView::Apps, "Apps")];
        let mut seg = row().padding(2.0).gap(2.0).radius(8.0).fill(p.ink.alpha(if p.dark { 0.08 } else { 0.05 })).role("tablist");
        for (v, label) in views {
            let on = st.skill_view == v;
            let count = all_installed.iter().filter(|i| in_view(v, i)).count();
            seg = seg.child(
                row()
                    .key(format!("skill-view-{label}"))
                    .h(24.0)
                    .px(10.0)
                    .gap(5.0)
                    .radius(6.0)
                    .center()
                    .fill(if on { p.group } else { Color::TRANSPARENT })
                    .hover(p.ink.alpha(0.05))
                    .role("tab")
                    .checked(on)
                    .label(label)
                    .child(text(label).font(font(12.0, if on { 620.0 } else { 520.0 })).color(if on { p.text } else { p.secondary }))
                    .child(text(count.to_string()).font(font(11.0, 560.0).features("tnum")).color(p.tertiary))
                    .on_press(move |st: &mut State| st.skill_view = v),
            );
        }
        let manage_all = if unmanaged == 0 || st.confirm_manage_all {
            el()
        } else if st.busy.contains("manage-all") {
            spinner(p, 16.0)
        } else {
            button(p, &format!("Manage {unmanaged} with MCP Hub…"), false).on_press(|st: &mut State| st.confirm_manage_all = true)
        };
        inst = inst.child(row().w_full().gap(10.0).center_y().child(seg).child(spacer()).child(manage_all));
        if st.confirm_manage_all && unmanaged > 0 {
            inst = inst.child(
                row()
                    .key("confirm-manage-all")
                    .w_full()
                    .px(14.0)
                    .py(10.0)
                    .gap(10.0)
                    .center_y()
                    .radius(10.0)
                    .fill(p.accent.alpha(if p.dark { 0.14 } else { 0.08 }))
                    .border(0.5, p.accent.alpha(0.4))
                    .child(
                        text(format!(
                            "Move {unmanaged} skills into MCP Hub? Each folder moves to MCP Hub's store and a symlink takes its place, so your agents see no change."
                        ))
                        .grow(1.0)
                        .shrink()
                        .wrap()
                        .font(font(12.0, 500.0).lh(16.0))
                        .color(p.text),
                    )
                    .child(button(p, "Cancel", false).on_press(|st: &mut State| st.confirm_manage_all = false))
                    .child(button(p, "Manage All", true).on_press(|st: &mut State| {
                        st.confirm_manage_all = false;
                        manage(st, "manage-all".into(), args(&["skills", "manage", "--all", "-y"]));
                    })),
            );
        }
        inst = inst
            .child(field(p, &st.skill_filter, "skill-filter", &format!("Filter {} installed skills…", all_installed.len()), |st| &mut st.skill_filter, None));
        if installed.is_empty() {
            inst = inst.child(note(p, "No installed skills match."));
        } else {
            inst = inst.child(group(p, installed.iter().map(|i| installed_row(p, st, i)).collect(), 54.0));
        }
    }
    page = page.child(inst);

    // From servers
    let server_skills: Vec<&Value> = list(skills, &["skills"]).iter().filter(|k| s(k, &["source"]) == "server" && matches(k)).collect();
    if !server_skills.is_empty() {
        let rows: Vec<El> = server_skills
            .iter()
            .map(|k| {
                let id = s(k, &["id"]).to_string();
                let on = b(k, &["enabled"]);
                let flip = id.clone();
                row()
                    .key(format!("server-skill-{id}"))
                    .w_full()
                    .px(14.0)
                    .py(10.0)
                    .gap(12.0)
                    .center_y()
                    .child(tile(&glyphs::SERVER, hue_of(s(k, &["server"])), 0.13, 28.0))
                    .child(
                        col()
                            .grow(1.0)
                            .shrink()
                            .gap(2.0)
                            .child(row().gap(6.0).center_y().child(text(s(k, &["name"]).to_string()).font(font(13.0, 600.0)).color(p.text)).child(chip(p, s(k, &["server"]), p.secondary)))
                            .child(text(s(k, &["description"]).to_string()).w_full().wrap().max_lines(2).font(font(11.5, 450.0).lh(15.0)).color(p.secondary)),
                    )
                    .child(switch(p, on).label(format!("Serve {id}")).on_press(move |st: &mut State| {
                        let verb = if on { "disable" } else { "enable" };
                        act(st, &format!("skill-{flip}"), args(&["skills", verb, &flip]));
                    }))
            })
            .collect();
        page = page.child(
            col()
                .w_full()
                .gap(10.0)
                .child(section(p, "From your MCP servers", el()))
                .child(note(p, "Skills your servers offer over MCP. The hub passes them through to every agent; turn off any you don't want."))
                .child(group(p, rows, 54.0)),
        );
    }

    // Folders
    let mut rows: Vec<El> = list(skills, &["folders"])
        .iter()
        .map(|f| {
            let path = s(f, &["path"]).to_string();
            let detail = if b(f, &["exists"]) { plural(n(f, &["skills"]), "skill", "skills") } else { "Folder not found".into() };
            let gone = path.clone();
            row()
                .key(format!("folder-{path}"))
                .w_full()
                .px(14.0)
                .py(8.0)
                .gap(12.0)
                .center_y()
                .child(tile(&glyphs::FOLDER, 220.0, 0.12, 26.0))
                .child(col().grow(1.0).shrink().gap(1.0).child(text(path.clone()).font(mono(12.0, 500.0)).color(p.text).truncate_head()).child(text(detail).font(font(11.5, 450.0)).color(p.secondary)))
                .child(glyph_button(p, format!("remove-folder-{path}"), &glyphs::TRASH, format!("Stop serving {path}")).on_press(move |st: &mut State| {
                    act(st, &format!("folder-{gone}"), args(&["skills", "folders", "remove", &gone]));
                }))
        })
        .collect();
    rows.push(
        row()
            .w_full()
            .px(14.0)
            .py(10.0)
            .gap(8.0)
            .center_y()
            .child(el().grow(1.0).child(field(p, &st.folder, "folder-path", "~/path/to/skills", |st| &mut st.folder, Some(add_folder))))
            .child(busy_button(p, st, "add-folder", "Add Folder", false).map_or_else(|| spinner(p, 16.0), |b| b.on_press_tx(add_folder))),
    );
    page.child(
        col()
            .w_full()
            .gap(10.0)
            .child(section(p, "Skill folders the hub serves", el()))
            .child(note(p, "Folders of skill folders (each with a SKILL.md), served to every agent over MCP."))
            .child(group(p, rows, 52.0)),
    )
}

fn check_updates(st: &mut State) {
    run(st, "check", args(&["skills", "check"]), |st, tx, r| match r {
        Ok(v) => {
            let checks: std::collections::BTreeMap<String, Value> =
                list(&v, &["results"]).iter().map(|r| (s(r, &["name"]).to_string(), r.clone())).collect();
            let n = checks.values().filter(|v| s(v, &["status"]) == "available").count();
            st.checks = Some(checks);
            toast(st, tx, if n == 0 { "Everything is up to date".to_string() } else { format!("{} with updates", plural(n as u64, "skill", "skills")) }, false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

fn act_update(st: &mut State, name: Option<String>) {
    let (key, mut argv) = match &name {
        Some(n) => (format!("update-{n}"), args(&["skills", "update", n])),
        None => ("update-all".to_string(), args(&["skills", "update"])),
    };
    argv.shrink_to_fit();
    run(st, &key, argv, |st, tx, r| match r {
        Ok(v) => {
            let results = list(&v, &["results"]);
            let updated: Vec<&str> = results.iter().filter(|r| s(r, &["status"]) == "updated").map(|r| s(r, &["name"])).collect();
            if let Some(checks) = st.checks.as_mut() {
                for r in results {
                    if matches!(s(r, &["status"]), "updated" | "unchanged") {
                        let mut done = r.clone();
                        done["status"] = Value::String("unchanged".into());
                        checks.insert(s(r, &["name"]).to_string(), done);
                    }
                }
            }
            let msg = if updated.is_empty() { "Everything is up to date".to_string() } else { format!("Updated {}", updated.join(", ")) };
            toast(st, tx, msg, false);
        }
        Err(e) => toast(st, tx, e, true),
    });
}

/// How a skill reaches the agents the selected filter shows: through a
/// symlink (and where it points), its own folder, or the hub.
fn how(p: Palette, view: SkillView, i: &Value) -> El {
    let (state, target) = match view {
        SkillView::Claude => (s(i, &["claude"]), s(i, &["claudeTarget"])),
        SkillView::Agents => (s(i, &["agentsFolder"]), s(i, &["agentsTarget"])),
        SkillView::Hub => return chip(p, "Served by the hub", p.green),
        SkillView::Apps => {
            let from = app_of(i).or_else(|| b(i, &["linkable"]).then(|| s(i, &["source"]).to_string()));
            return match from {
                Some(app) => chip(p, &format!("From {app}"), p.secondary),
                None => el(),
            };
        }
        SkillView::All => return el(),
    };
    let tag = match state {
        "link" => row()
            .h(18.0)
            .px(7.0)
            .gap(4.0)
            .radius(9.0)
            .center_y()
            .fill(p.accent.alpha(if p.dark { 0.18 } else { 0.12 }))
            .help(format!("A symlink to {target}"))
            .child(icon(&glyphs::LINK, 11.0).color(p.accent))
            .child(text(format!("Symlink → {target}")).font(font(10.5, 600.0)).color(p.accent).truncate()),
        "folder" => row()
            .h(18.0)
            .px(7.0)
            .gap(4.0)
            .radius(9.0)
            .center_y()
            .fill(p.ink.alpha(if p.dark { 0.1 } else { 0.06 }))
            .help("Its own folder, not a link")
            .child(icon(&glyphs::FOLDER, 11.0).color(p.secondary))
            .child(text("Folder").font(font(10.5, 600.0)).color(p.secondary)),
        _ => return el(),
    };
    tag.shrink()
}

/// The app whose bundle an app skill links into (Butler, say).
fn app_of(i: &Value) -> Option<String> {
    for key in ["agentsTarget", "claudeTarget", "path"] {
        let t = s(i, &[key]);
        if let Some(end) = t.find(".app/") {
            let name = t[..end].rsplit('/').next().unwrap_or("");
            if !name.is_empty() {
                return Some(name.to_string());
            }
        }
    }
    None
}

fn short(commit: &str) -> &str {
    &commit[..commit.len().min(7)]
}

/// Where a skill came from, its version (as its SKILL.md declares it, or
/// the commit it was installed from), when it was updated, and where it is.
fn version_line(i: &Value, from: &str, path: &str) -> String {
    let mut parts = vec![from.to_string()];
    let version = s(i, &["version"]);
    if !version.is_empty() {
        parts.push(if version.starts_with('v') { version.to_string() } else { format!("v{version}") });
    } else if !s(i, &["commit"]).is_empty() {
        parts.push(short(s(i, &["commit"])).to_string());
    }
    if let Some(day) = s(i, &["updatedAt"]).get(..10) {
        parts.push(format!("updated {day}"));
    }
    parts.push(tilde(path));
    parts.join(" · ")
}

/// What an available update changes: commits when the source is git.
fn update_line(c: &Value) -> String {
    match (s(c, &["from"]), s(c, &["to"])) {
        ("", "") => "Update available".to_string(),
        ("", to) => format!("Update available: {}", short(to)),
        (from, to) if from == to => "Update available (files changed)".to_string(),
        (from, to) => format!("Update available: {} → {}", short(from), short(to)),
    }
}

/// Load a skill's SKILL.md into the viewer.
fn view_skill(st: &mut State, name: String) {
    run(st, &format!("view-{name}"), args(&["skills", "show", &name]), |st, tx, r| match r {
        Ok(v) => st.viewing = Some(v),
        Err(e) => toast(st, tx, e, true),
    });
}

/// Write a skill to ~/Downloads as a .skill file and show it.
fn export_skill(st: &mut State, name: String) {
    run(st, &format!("export-{name}"), args(&["skills", "export", &name, "--output", "~/Downloads", "--keep-both"]), |st, tx, r| match r {
        Ok(v) => {
            let file = list(&v, &["results"]).first().map(|r| s(r, &["to"]).to_string()).unwrap_or_default();
            if let Err(e) = cli::reveal(&file) {
                toast(st, tx, e, true);
            } else {
                toast(st, tx, format!("Exported to {}", tilde(&file)), false);
            }
        }
        Err(e) => toast(st, tx, e, true),
    });
}

/// The skill viewer: its SKILL.md in full, selectable, and the files
/// beside it. Escape or a click outside closes it.
fn skill_viewer(p: Palette, v: &Value) -> El {
    let name = s(v, &["name"]).to_string();
    let path = s(v, &["path"]).to_string();
    let content = s(v, &["content"]).to_string();
    let files: Vec<String> = list(v, &["files"]).iter().filter_map(Value::as_str).map(String::from).collect();
    let (copy_text, reveal_path) = (content.clone(), path.clone());
    let export_name = name.clone();
    let mut body = col()
        .w_full()
        .gap(14.0)
        .padding(20.0)
        .child(text(content).w_full().wrap().selectable(true).font(mono(12.0, 450.0).lh(18.0)).color(p.text));
    if b(v, &["truncated"]) {
        body = body.child(note(p, "Only the first megabyte is shown."));
    }
    if !files.is_empty() {
        let mut box_ = col().w_full().gap(3.0).child(text(format!("Also in this folder ({})", files.len())).font(font(12.0, 650.0)).color(p.secondary));
        for f in files.iter().take(200) {
            box_ = box_.child(text(f.clone()).font(mono(11.0, 450.0)).color(p.tertiary).truncate());
        }
        if files.len() > 200 {
            box_ = box_.child(text(format!("and {} more", files.len() - 200)).font(font(11.0, 450.0)).color(p.tertiary));
        }
        body = body.child(el().w_full().h(0.5).fill(p.hairline)).child(box_);
    }
    let sheet = col()
        .key("skill-viewer")
        .w_full()
        .h_full()
        .radius(12.0)
        .continuous_corners()
        .fill(p.ground)
        .border(0.5, p.hairline)
        .clip_rounded(12.0)
        .role("dialog")
        .label(format!("{name} SKILL.md"))
        .modal(true, |st: &mut State| st.viewing = None)
        .child(
            row()
                .w_full()
                .px(20.0)
                .py(14.0)
                .gap(10.0)
                .center_y()
                .child(
                    col()
                        .grow(1.0)
                        .shrink()
                        .gap(2.0)
                        .child(text(name.clone()).font(font(15.0, 650.0)).color(p.text))
                        .child(text(format!("{path}/SKILL.md")).font(mono(11.0, 450.0)).color(p.secondary).truncate_head()),
                )
                .child(button(p, "Copy", false).on_press_tx(move |st: &mut State, tx| copy(st, tx, &copy_text, "Copied SKILL.md")))
                .child(button(p, "Export", false).help("Save it to Downloads as a .skill file").on_press(move |st: &mut State| export_skill(st, export_name.clone())))
                .child(button(p, "Show in Finder", false).on_press_tx(move |st: &mut State, tx| {
                    if let Err(e) = cli::reveal(&reveal_path) {
                        toast(st, tx, e, true);
                    }
                }))
                .child(button(p, "Close", true).on_press(|st: &mut State| st.viewing = None)),
        )
        .child(el().w_full().h(0.5).fill(p.hairline))
        .child(col().key("skill-viewer-scroll").w_full().grow(1.0).min_h(0.0).scroll(ScrollSpec { stick_bottom: false }).child(body));
    el().key("skill-viewer-scrim")
        .pin(Some(0.0), Some(0.0), Some(0.0), Some(0.0))
        .fill(Color::BLACK.alpha(if p.dark { 0.45 } else { 0.25 }))
        .px(48.0)
        .py(36.0)
        .transition(Transition::opacity())
        .child(sheet)
}

fn installed_row(p: Palette, st: &State, i: &Value) -> El {
    let name = s(i, &["name"]).to_string();
    let kind = s(i, &["kind"]);
    let from = match kind {
        "source" => s(i, &["source"]).to_string(),
        "app" if b(i, &["linkable"]) => format!("shipped with {}", s(i, &["source"])),
        "app" => "bundled with an app".to_string(),
        _ => "added by hand".to_string(),
    };
    let path = s(i, &["path"]).to_string();
    let reveal_path = path.clone();
    let shown = name.clone();
    let mut trailing = row()
        .gap(10.0)
        .center_y()
        .child(match st.busy.contains(&format!("view-{name}")) {
            true => spinner(p, 16.0),
            false => glyph_button(p, format!("view-{name}"), &glyphs::BOOK, format!("Read {name}'s SKILL.md")).on_press(move |st: &mut State| view_skill(st, shown.clone())),
        })
        .child(
            glyph_button(p, format!("reveal-{name}"), &glyphs::FINDER, format!("Show {name} in Finder")).on_press_tx(move |st: &mut State, tx| {
                if let Err(e) = cli::reveal(&reveal_path) {
                    toast(st, tx, e, true);
                }
            }),
        );
    let check = st.checks.as_ref().and_then(|c| c.get(&name)).filter(|v| s(v, &["status"]) == "available");
    let has_update = check.is_some();
    if kind == "source" {
        let (up, rm) = (name.clone(), name.clone());
        if has_update {
            trailing = trailing.child(match st.busy.contains(&format!("update-{name}")) {
                true => spinner(p, 16.0),
                false => button(p, "Update", true).on_press(move |st: &mut State| act_update(st, Some(up.clone()))),
            });
        }
        trailing = trailing.child(
            glyph_button(p, format!("uninstall-{name}"), &glyphs::TRASH, format!("Uninstall {name}"))
                .on_press(move |st: &mut State| act(st, &format!("uninstall-{rm}"), args(&["skills", "remove", &rm, "-y"]))),
        );
    }
    if b(i, &["managed"]) || b(i, &["linkable"]) {
        // In the npx skills layout ~/.agents/skills holds the skill itself.
        let npx = s(&st.snap, &["skills", "storeKind"]) == "npx" && !b(i, &["linkable"]);
        let pill = |label: &'static str, on: bool, flag: &'static str| {
            let target = name.clone();
            let key = format!("set-{name}-{flag}");
            if st.busy.contains(&key) {
                return spinner(p, 14.0);
            }
            let fixed = npx && flag == "agents";
            row()
                .key(key.clone())
                .h(22.0)
                .px(9.0)
                .radius(11.0)
                .center()
                .fill(if on { p.accent } else { p.ink.alpha(if p.dark { 0.1 } else { 0.06 }) })
                .hover(Color::WHITE.alpha(0.08))
                .role("switch")
                .checked(on)
                .label(format!("{label} for {target}"))
                .help(match flag {
                    "claude-code" => "A link in ~/.claude/skills, for Claude Code",
                    "agents" if fixed => "Kept in ~/.agents/skills itself (npx skills layout), so Codex and npx skills always have it",
                    "agents" => "A link in ~/.agents/skills, for Codex and npx skills",
                    _ => "Served over MCP to every agent connected to the hub",
                })
                .child(text(label).font(font(11.5, 600.0)).color(if on { Color::WHITE } else { p.secondary }))
                .on_press(move |st: &mut State| {
                    if fixed {
                        return;
                    }
                    act(st, &key, args(&["skills", "set", &target, &format!("--{flag}"), if on { "off" } else { "on" }]));
                })
        };
        trailing = trailing
            .child(pill("Claude Code", !s(i, &["claude"]).is_empty(), "claude-code"))
            .child(pill("Agents", !s(i, &["agentsFolder"]).is_empty(), "agents"))
            .child(pill("Hub", b(i, &["hub"]), "hub"));
    } else if !i["copies"].is_null() {
        let copies = &i["copies"];
        let newer = s(copies, &["newer"]);
        let busy = st.busy.contains(&format!("manage-{name}"));
        let keep = |label: String, which: &'static str| {
            let target = name.clone();
            button(p, &label, which == newer).on_press(move |st: &mut State| {
                manage(st, format!("manage-{target}"), args(&["skills", "manage", &target, "--keep", which, "-y"]))
            })
        };
        let day = |k: &str| s(copies, &[k]).get(..10).unwrap_or("").to_string();
        trailing = trailing.child(
            col()
                .gap(4.0)
                .child(
                    text("Two different copies")
                        .font(font(11.5, 600.0))
                        .color(p.orange)
                        .help(format!(
                            "~/.claude/skills changed {}, ~/.agents/skills changed {}. Keep one; the other goes to the Trash.",
                            day("claudeModified"),
                            day("agentsModified")
                        )),
                )
                .child(if busy {
                    spinner(p, 16.0)
                } else {
                    row()
                        .gap(6.0)
                        .child(keep(format!("Keep Claude's{}", if newer == "claude" { " (newer)" } else { "" }), "claude"))
                        .child(keep(format!("Keep ~/.agents'{}", if newer == "agents" { " (newer)" } else { "" }), "agents"))
                }),
        );
    } else if s(i, &["claude"]) == "folder" || s(i, &["agentsFolder"]) == "folder" {
        let target = name.clone();
        let place = if s(i, &["agentsFolder"]) == "folder" { "~/.agents/skills" } else { "~/.claude/skills" };
        trailing = trailing.child(text(format!("In {place}")).font(font(11.0, 500.0)).color(p.tertiary)).child(
            match st.busy.contains(&format!("manage-{name}")) {
                true => spinner(p, 16.0),
                false => button(p, "Manage", false)
                    .help("Move it into MCP Hub and leave a symlink, so you can choose where it goes")
                    .on_press(move |st: &mut State| manage(st, format!("manage-{target}"), args(&["skills", "manage", &target, "-y"]))),
            },
        );
    } else {
        let app = app_of(i).unwrap_or_else(|| "an app".into());
        trailing = trailing.child(text(format!("Comes with {app}")).font(font(11.0, 500.0)).color(p.tertiary).help(format!("A link into {app}'s bundle; it updates with {app}")));
    }
    row()
        .key(format!("installed-{name}"))
        .w_full()
        .px(14.0)
        .py(10.0)
        .gap(12.0)
        .center_y()
        .child(tile(&glyphs::BOOK, 285.0, 0.13, 28.0))
        .child(
            col()
                .grow(1.0)
                .shrink()
                .gap(2.0)
                .child(row().gap(6.0).center_y().child(text(name.clone()).font(font(13.0, 600.0)).color(p.text)).child(how(p, st.skill_view, i)))
                .child(text(s(i, &["description"]).to_string()).w_full().wrap().max_lines(2).font(font(11.5, 450.0).lh(15.0)).color(p.secondary))
                .child(text(version_line(i, &from, &path)).font(font(11.0, 450.0).features("tnum")).color(p.tertiary).truncate().help(path.clone()))
                .child(match check {
                    Some(c) => text(update_line(c)).font(font(11.0, 600.0).features("tnum")).color(p.accent),
                    None => el(),
                }),
        )
        .child(trailing)
}

// MARK: chrome

fn sidebar(p: Palette, st: &State) -> El {
    let status = &st.snap["status"];
    let running = b(status, &["running"]);
    let item = |tab: Tab, label: &'static str, glyph: &'static Icon, count: Option<usize>| {
        let on = st.tab == tab;
        let mut r = row()
            .key(format!("tab-{label}"))
            .w_full()
            .h(30.0)
            .px(10.0)
            .gap(8.0)
            .radius(7.0)
            .center_y()
            .role("tab")
            .checked(on)
            .label(label)
            .child(icon(glyph, 16.0).color(if on { p.accent } else { p.secondary }))
            .child(text(label).font(font(13.0, if on { 620.0 } else { 520.0 })).color(p.text))
            .child(spacer());
        if let Some(c) = count {
            r = r.child(text(c.to_string()).font(font(11.5, 560.0).features("tnum")).color(p.tertiary));
        }
        if on {
            r = r.fill(p.ink.alpha(if p.dark { 0.1 } else { 0.07 }));
        } else {
            r = r.hover(p.ink.alpha(0.05));
        }
        r.on_press(move |st: &mut State| st.tab = tab)
    };
    let servers = list(&st.snap, &["servers", "servers"]).len();
    let skills = list(&st.snap, &["skills", "installed"]).len() + list(&st.snap, &["skills", "skills"]).iter().filter(|k| s(k, &["source"]) == "server").count();
    let up = n(status, &["up"]);
    let mem = n(status, &["memoryKiB"]);
    let summary = if !running {
        "Hub is off".to_string()
    } else if up == 0 {
        format!("{} · nothing running", plural(n(status, &["sessions"]), "session", "sessions"))
    } else {
        format!("{} running ({}) for {}", plural(up, "server", "servers"), memory(mem), plural(n(status, &["sessions"]), "session", "sessions"))
    };
    let color = if running { p.green } else { p.tertiary };
    col()
        .w(SIDEBAR)
        .h_full()
        .fill(p.sidebar)
        .child(el().w_full().h(TITLEBAR).window_drag())
        .child(
            row()
                .w_full()
                .px(16.0)
                .pb(14.0)
                .gap(10.0)
                .center_y()
                .child(
                    row()
                        .size(34.0, 34.0)
                        .radius(9.0)
                        .continuous_corners()
                        .center()
                        .linear_gradient(160.0, [(0.0, oklch(0.46, 0.09, 275.0)), (1.0, oklch(0.26, 0.07, 285.0))])
                        .child(icon(&glyphs::HUB, 22.0).color(Color::WHITE.alpha(0.94))),
                )
                .child(
                    col()
                        .grow(1.0)
                        .shrink()
                        .gap(2.0)
                        .child(text("MCP Hub").font(font(14.0, 700.0)).color(p.text))
                        .child(row().gap(4.0).center_y().child(live_dot(color, running)).child(text(summary).w_full().wrap().font(font(11.0, 500.0).lh(14.0)).color(p.secondary))),
                ),
        )
        .child(
            col()
                .w_full()
                .px(8.0)
                .gap(2.0)
                .child(item(Tab::Servers, "Servers", &glyphs::SERVER, Some(servers)))
                .child(item(Tab::Skills, "Skills", &glyphs::BOOK, Some(skills))),
        )
        .child(spacer())
        .child(
            col().w_full().px(8.0).child(
                row()
                    .key("open-settings")
                    .w_full()
                    .h(30.0)
                    .px(10.0)
                    .gap(8.0)
                    .radius(7.0)
                    .center_y()
                    .hover(p.ink.alpha(0.05))
                    .role("button")
                    .label("Settings")
                    .help("Settings (⌘,)")
                    .child(icon(&glyphs::GEAR, 16.0).color(p.secondary))
                    .child(text("Settings").font(font(13.0, 520.0)).color(p.text))
                    .on_press(|_: &mut State| open_settings()),
            ),
        )
        .child(
            row()
                .w_full()
                .px(16.0)
                .py(12.0)
                .child(text(if running { s(status, &["version"]).to_string() } else { String::new() }).font(font(11.0, 450.0)).color(p.tertiary))
                .child(spacer())
                .child(
                    row()
                        .key("quit")
                        .h(22.0)
                        .px(8.0)
                        .radius(6.0)
                        .center_y()
                        .hover(p.ink.alpha(0.06))
                        .role("button")
                        .label("Quit")
                        .help("Quit the app. The hub and its servers keep running.")
                        .child(text("Quit").font(font(12.0, 520.0)).color(p.secondary))
                        .on_press(|_: &mut State| std::process::exit(0)),
                ),
        )
}

fn header(p: Palette, st: &State) -> El {
    let (title, subtitle, action) = match st.tab {
        Tab::Servers => (
            "Servers",
            "Each server runs once, when an agent first needs it, and every session shares it.",
            if st.adding { el() } else { button(p, "Add Server", true).on_press(|st: &mut State| { st.adding = true; st.editing = None; }) },
        ),
        Tab::Skills => ("Skills", "Install Agent Skills and choose which ones every agent gets.", el()),
    };
    row()
        .w_full()
        .h(TITLEBAR + 26.0)
        .px(28.0)
        .pt(18.0)
        .gap(12.0)
        .center_y()
        .window_drag()
        .child(
            col()
                .grow(1.0)
                .shrink()
                .gap(2.0)
                .child(text(title).font(font(20.0, 700.0)).color(p.text).role("heading").level(1))
                .child(text(subtitle).font(font(12.0, 450.0)).color(p.secondary).truncate()),
        )
        .child(action)
}

fn toast_view(p: Palette, t: &Toast) -> El {
    let (glyph, color) = if t.failed { (&glyphs::ALERT, p.red) } else { (&glyphs::CHECK, p.green) };
    row()
        .key(format!("toast-{}", t.seq))
        .max_w(520.0)
        .px(14.0)
        .py(10.0)
        .gap(10.0)
        .center_y()
        .radius(12.0)
        .continuous_corners()
        .fill(p.group)
        .border(0.5, color.alpha(0.5))
        .box_shadow(Shadow::core_animation(0.0, 4.0, 14.0, Color::BLACK.alpha(0.18)))
        .transition(Transition::opacity().combined(Transition::scale(0.96)))
        .role("status")
        .child(row().size(20.0, 20.0).radius(10.0).center().fill(color).child(icon(glyph, 13.0).color(Color::WHITE)))
        .child(text(t.text.clone()).grow(1.0).shrink().wrap().font(font(12.5, 520.0).lh(16.0)).color(p.text))
}

fn view(st: &State, cx: &mut Cx<State>) -> El {
    let p = palette(cx.system_dark());
    let body = match st.tab {
        Tab::Servers => servers_page(p, st),
        Tab::Skills => skills_page(p, st),
    };
    let mut content = col()
        .grow(1.0)
        .shrink()
        .h_full()
        .min_h(0.0)
        .fill(p.ground)
        .child(header(p, st))
        .child(
            col()
                .key(match st.tab {
                    Tab::Servers => "scroll-servers",
                    Tab::Skills => "scroll-skills",
                })
                .w_full()
                .grow(1.0)
                .min_h(0.0)
                .scroll(ScrollSpec { stick_bottom: false })
                .child(col().w_full().px(28.0).pt(8.0).pb(40.0).child(body)),
        );
    if let Some(t) = st.toast.as_ref().filter(|t| t.until > Instant::now()) {
        content = content.child(row().w_full().px(28.0).pb(16.0).child(spacer()).child(toast_view(p, t)).child(spacer()));
    }
    if b(&st.snap, &["status", "custom"]) {
        content = content.child(row().w_full().px(28.0).pb(16.0).child(warning(
            p,
            "Test setup: MCP_HUB_HOME, MCP_HUB_SOCKET_DIR or MCP_HUB_CONFIG points mcp-hub away from your real config.",
        )));
    }
    if cli::binary().is_none() {
        content = content.child(row().w_full().px(28.0).pb(16.0).child(warning(p, "Can't find the mcp-hub command. Put it on your PATH or next to this app.")));
    }
    row()
        .key("root")
        .on_key(keys)
        .w_full()
        .h_full()
        .fill(p.ground)
        .child(sidebar(p, st))
        .child(el().w(0.5).h_full().fill(p.hairline))
        .child(content)
        .children(st.viewing.as_ref().map(|v| skill_viewer(p, v)))
}

/// ⌘W closes the window; ⌘1 and ⌘2 switch tabs; ⌘N adds a server; ⌘,
/// opens Settings.
fn keys(st: &mut State, ev: &rune::KeyEvent, tx: &mut Tx) -> bool {
    if !ev.mods.cmd {
        return false;
    }
    let rune::Key::Text(k) = &ev.key else { return false };
    match k.as_str() {
        "w" => tx.close_window(),
        "1" => st.tab = Tab::Servers,
        "2" => st.tab = Tab::Skills,
        "," => open_settings(),
        "n" => {
            st.tab = Tab::Servers;
            st.adding = true;
        }
        _ => return false,
    }
    true
}

static WINDOW: OnceLock<AppHandle<State>> = OnceLock::new();
static SETTINGS: OnceLock<AppHandle<State>> = OnceLock::new();

/// Bring the Settings window forward.
fn open_settings() {
    if let Some(w) = SETTINGS.get() {
        if !w.is_visible() {
            w.place(DisplayTarget::Primary, OverlayPlacement::Edge { edge: ScreenEdge::Top, margin: 120.0, align: Align::Center, inset: 0.0 });
        }
        w.open();
        w.focus();
        w.update(|st, _| settings::load_history(st));
    }
}

/// Bring the window forward.
fn open_window() {
    if let Some(w) = WINDOW.get() {
        if !w.is_visible() {
            w.place(DisplayTarget::Primary, OverlayPlacement::Edge { edge: ScreenEdge::Top, margin: 90.0, align: Align::Center, inset: 0.0 });
        }
        w.open();
        w.focus();
    }
}

fn new_state(me: AppHandle<State>) -> State {
    State {
        me,
        snap: Value::Null,
        tab: Tab::Servers,
        toast: None,
        toast_seq: 0,
        busy: BTreeSet::new(),
        adding: false,
        add_name: TextEdit::new(""),
        add_command: TextEdit::new(""),
        add_env: TextEdit::new(""),
        add_remote: false,
        add_mode: "shared".into(),
        add_url: TextEdit::new(""),
        editing: None,
        removing: None,
        moving: None,
        moving_keep: false,
        viewing: None,
        browse: TextEdit::new(""),
        found: None,
        audits: std::collections::BTreeMap::new(),
        open_audit: None,
        skill_filter: TextEdit::new(""),
        skill_view: SkillView::All,
        confirm_manage_all: false,
        checks: None,
        source: TextEdit::new(""),
        preview: None,
        picked: BTreeSet::new(),
        folder: TextEdit::new(""),
        settings_tab: settings::Tab::General,
        show_at_launch: settings::show_at_launch(),
        show_in: settings::show_in(),
        confirm_uninstall: false,
        agents: None,
        history: None,
        confirm_history_delete: false,
        agent_servers: None,
        agent_edit: None,
        agent_removing: None,
        confirm_move_all: None,
        #[cfg(target_os = "macos")]
        login: std::env::current_exe()
            .is_ok_and(|p| p.to_string_lossy().contains(".app/Contents/MacOS/"))
            .then(|| login_item::status() == login_item::Status::On),
        #[cfg(not(target_os = "macos"))]
        login: None,
    }
}

fn main() {
    let app = App::new(AppSpec::new("MCP Hub", (900.0, 640.0), || unreachable!(), view))
        .titlebar(Titlebar::new(TITLEBAR).traffic_lights(18.0, 18.0))
        .windowless()
        .keep_running();
    let me = app.handle();
    let _ = WINDOW.set(me.clone());
    let init_me = me.clone();
    let app = app
        .init(move || new_state(init_me))
        // The app menu's Settings… item, with ⌘, as every Mac app has it.
        .menu_item(
            MenuItem::new("Settings…", |_: &mut State, _| open_settings())
                .id("settings")
                .key_equivalent("cmd+comma".parse().expect("a valid shortcut")),
        )
        // Opening the app again from Finder or Spotlight shows the window.
        .on_reopen(|_, _, _| {
            open_window();
            true
        });

    let settings_app = App::new(AppSpec::new("MCP Hub Settings", (settings::WIDTH, 720.0), || unreachable!(), settings::view))
        .titlebar(Titlebar::new(settings::TITLEBAR).traffic_lights(14.0, 14.0))
        .windowless()
        .keep_running();
    let settings_me = settings_app.handle();
    let _ = SETTINGS.set(settings_me.clone());
    let init_settings = settings_me.clone();
    let settings_app = settings_app.init(move || new_state(init_settings));

    let handles = [me.clone(), settings_me.clone()];
    cli::watch(move |snap| {
        #[cfg(target_os = "macos")]
        status_item::set_state(b(&snap, &["status", "running"]), n(&snap, &["status", "up"]) as usize, n(&snap, &["status", "sessions"]) as usize);
        for h in &handles {
            let snap = snap.clone();
            h.update(move |st, _| {
                // The hub's import moved on: read what history holds again.
                let changed = st.snap["status"]["history"] != snap["status"]["history"];
                st.snap = snap;
                if changed && st.history.is_some() {
                    settings::load_history(st);
                }
            });
        }
    });

    #[cfg(target_os = "macos")]
    status_item::install(|clicked| {
        if clicked {
            open_window();
        }
    });
    let show_in = settings::show_in();
    #[cfg(target_os = "macos")]
    if !show_in.menu_bar() {
        status_item::set_presence(false, true);
    }
    if settings::show_at_launch() {
        open_window();
    }

    // Rune's own arguments (--tree, --snap, --script) run the windows headless.
    rune::run_windows_with_args(rune::RunOptions { accessory: !show_in.dock() }, std::env::args().skip(1), move |_| {
        let windows: Vec<rune::AnyWindowSpec> = vec![
            WindowSpec::from_app("main", app)
                .options(WindowOptions { visible: false, resizable: true, min_size: Some((780.0, 520.0)), ..WindowOptions::default() })
                .into(),
            WindowSpec::from_app("settings", settings_app)
                .options(WindowOptions { visible: false, resizable: true, min_size: Some((settings::WIDTH, 420.0)), ..WindowOptions::default() })
                .into(),
        ];
        windows
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn xcode_tools_are_offered_until_a_server_has_them() {
        let server = |name: &str, command: &str| serde_json::json!({ "name": name, "command": command });
        assert!(offer_xcode_tools(&[server("docs", "npx docs")], true));
        assert!(!offer_xcode_tools(&[], false));
        assert!(!offer_xcode_tools(&[server("apple", "xcrun mcpbridge")], true));
        assert!(!offer_xcode_tools(&[server("xcode", "something else")], true));
    }
}
