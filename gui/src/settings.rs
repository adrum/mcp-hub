//! The Settings window, laid out as a macOS Settings window (as Porthole's
//! is): toolbar tabs under the title, then grouped sections of label and
//! control rows. It shares the app's state, so it shows the same live
//! snapshot, and every action runs the CLI.

use std::path::PathBuf;
use std::thread;

use rune::{Align, Color, Cx, El, Icon, Key, KeyEvent, ScrollSpec, Shadow, TextEdit, Transition, Tx, col, el, icon, oklch, row, spacer, text};
use serde_json::Value;

use super::cli::{self, b, list, n, s};
use super::{
    Palette, State, act, args, button, chip, copy, danger_button, font, glyphs, mono, palette,
    plural, run, spinner, switch, tilde, toast,
};

pub const WIDTH: f32 = 600.0;
pub const TITLEBAR: f32 = 84.0;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Tab {
    General,
    Agents,
    About,
}

impl Tab {
    const ALL: [Tab; 3] = [Tab::General, Tab::Agents, Tab::About];

    fn title(self) -> &'static str {
        match self {
            Tab::General => "General",
            Tab::Agents => "Agents",
            Tab::About => "About",
        }
    }

    fn glyph(self) -> &'static Icon {
        match self {
            Tab::General => &glyphs::GEAR,
            Tab::Agents => &glyphs::TERMINAL,
            Tab::About => &glyphs::INFO,
        }
    }
}

// MARK: preferences (the app's own, not the hub's)

/// Where the app keeps its own preferences: next to the hub's folders.
fn prefs_path() -> PathBuf {
    let root = std::env::var_os("MCP_HUB_HOME").map(PathBuf::from).unwrap_or_else(|| {
        PathBuf::from(std::env::var_os("HOME").unwrap_or_default()).join("Library/Application Support/mcp-hub")
    });
    root.join("app.json")
}

fn prefs() -> serde_json::Map<String, Value> {
    std::fs::read_to_string(prefs_path())
        .ok()
        .and_then(|t| serde_json::from_str::<Value>(&t).ok())
        .and_then(|v| v.as_object().cloned())
        .unwrap_or_default()
}

/// Change one preference, keeping the others.
fn save_pref(key: &str, value: Value) -> Result<(), String> {
    let path = prefs_path();
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    }
    let mut all = prefs();
    all.insert(key.to_string(), value);
    std::fs::write(&path, Value::Object(all).to_string()).map_err(|e| e.to_string())
}

/// Whether the window opens at launch (on unless turned off).
pub fn show_at_launch() -> bool {
    prefs().get("showAtLaunch").and_then(Value::as_bool).unwrap_or(true)
}

fn save_show_at_launch(on: bool) -> Result<(), String> {
    save_pref("showAtLaunch", Value::Bool(on))
}

/// Where MCP Hub shows itself.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum ShowIn {
    Both,
    MenuBar,
    Dock,
}

impl ShowIn {
    const ALL: [ShowIn; 3] = [ShowIn::Both, ShowIn::MenuBar, ShowIn::Dock];

    fn id(self) -> &'static str {
        match self {
            ShowIn::Both => "both",
            ShowIn::MenuBar => "menuBar",
            ShowIn::Dock => "dock",
        }
    }

    fn label(self) -> &'static str {
        match self {
            ShowIn::Both => "Dock and menu bar",
            ShowIn::MenuBar => "Menu bar only",
            ShowIn::Dock => "Dock only",
        }
    }

    pub fn menu_bar(self) -> bool {
        self != ShowIn::Dock
    }

    pub fn dock(self) -> bool {
        self != ShowIn::MenuBar
    }
}

/// Where MCP Hub shows itself (the Dock and the menu bar unless changed).
pub fn show_in() -> ShowIn {
    let id = prefs().get("showIn").and_then(Value::as_str).unwrap_or_default().to_string();
    ShowIn::ALL.into_iter().find(|m| m.id() == id).unwrap_or(ShowIn::Both)
}

/// A small picture of the menu bar and the Dock, with MCP Hub in the
/// places this choice puts it.
fn presence_picture(l: Look, mode: ShowIn, on: bool) -> El {
    let p = l.p;
    let mark = if on { p.accent } else { p.secondary };
    let faint = p.ink.alpha(if p.dark { 0.18 } else { 0.12 });
    let mut bar = row().w_full().h(9.0).px(5.0).gap(3.0).center_y().fill(p.ink.alpha(if p.dark { 0.10 } else { 0.06 }));
    bar = bar.child(el().size(10.0, 3.0).radius(1.5).fill(faint)).child(spacer());
    if mode.menu_bar() {
        bar = bar.child(el().size(5.0, 5.0).radius(2.5).fill(mark));
    }
    bar = bar.child(el().size(5.0, 3.0).radius(1.5).fill(faint)).child(el().size(5.0, 3.0).radius(1.5).fill(faint));
    let mut dock = row().h(12.0).px(3.0).gap(3.0).center_y().radius(4.0).fill(p.ink.alpha(if p.dark { 0.12 } else { 0.08 }));
    for _ in 0..3 {
        dock = dock.child(el().size(7.0, 7.0).radius(2.0).fill(faint));
    }
    if mode.dock() {
        dock = dock.child(el().size(7.0, 7.0).radius(2.0).fill(mark));
    }
    col()
        .w_full()
        .h(58.0)
        .radius(6.0)
        .clip_rounded(6.0)
        .fill(if p.dark { rune::color::hex("#1d1d1f").unwrap_or(Color::BLACK) } else { rune::color::hex("#e9e9ee").unwrap_or(Color::WHITE) })
        .child(bar)
        .child(spacer())
        .child(row().w_full().pb(4.0).child(spacer()).child(dock).child(spacer()))
}

fn presence_choice(l: Look, current: ShowIn) -> El {
    let p = l.p;
    let mut choices = row().w_full().gap(10.0).equal_columns(ShowIn::ALL.len()).role("radiogroup").label("Show MCP Hub in");
    for mode in ShowIn::ALL {
        let on = current == mode;
        choices = choices.child(
            col()
                .key(format!("show-in-{}", mode.id()))
                .w_full()
                .gap(6.0)
                .items_center()
                .role("radio")
                .checked(on)
                .label(mode.label())
                .child(
                    col()
                        .w_full()
                        .padding(3.0)
                        .radius(9.0)
                        .border(if on { 2.0 } else { 0.5 }, if on { p.accent } else { p.hairline })
                        .child(presence_picture(l, mode, on)),
                )
                .child(text(mode.label()).font(font(11.5, if on { 600.0 } else { 450.0 })).color(if on { p.text } else { p.secondary }))
                .on_press(move |st: &mut State| {
                    st.show_in = mode;
                    #[cfg(target_os = "macos")]
                    super::status_item::set_presence(mode.menu_bar(), mode.dock());
                    if let Err(e) = save_pref("showIn", Value::String(mode.id().into())) {
                        st.toast_error(e);
                    }
                }),
        );
    }
    col()
        .w_full()
        .px(12.0)
        .py(10.0)
        .gap(8.0)
        .child(text("Show MCP Hub in").font(font(13.0, 450.0)).color(p.text))
        .child(choices)
}

// MARK: layout

#[derive(Clone, Copy)]
struct Look {
    p: Palette,
    chrome: Color,
    card: Color,
}

fn look(dark: bool) -> Look {
    let hex = |h: &str| rune::color::hex(h).unwrap_or(Color::BLACK);
    Look { p: palette(dark), chrome: hex(if dark { "#2a2a2a" } else { "#f6f6f6" }), card: hex(if dark { "#2b2b2b" } else { "#ffffff" }) }
}

/// A titled group of rows, as SwiftUI's grouped Form draws a Section.
fn section(l: Look, title: &str, rows: Vec<El>) -> El {
    let mut card = col().w_full().radius(10.0).continuous_corners().fill(l.card).border(0.5, l.p.hairline);
    let count = rows.len();
    for (i, r) in rows.into_iter().enumerate() {
        card = card.child(r);
        if i + 1 < count {
            card = card.child(row().w_full().px(12.0).child(el().h(0.5).grow(1.0).fill(l.p.hairline)));
        }
    }
    col()
        .w_full()
        .gap(6.0)
        .child(text(title.to_string()).font(font(13.0, 650.0)).color(l.p.text).role("heading").level(2).pl(2.0))
        .child(card)
}

/// One row: a label, an optional caption under it, and a control.
fn form_row(l: Look, label: &str, caption: Option<&str>, control: El) -> El {
    let mut words = col().grow(1.0).shrink().gap(2.0).child(text(label.to_string()).font(font(13.0, 450.0)).color(l.p.text));
    if let Some(c) = caption {
        words = words.child(text(c.to_string()).w_full().wrap().font(font(11.5, 450.0).lh(15.0)).color(l.p.secondary));
    }
    row().w_full().px(12.0).py(9.0).gap(16.0).center_y().child(words).child(control)
}

fn value_text(l: Look, v: &str) -> El {
    text(v.to_string()).font(mono(12.0, 450.0)).color(l.p.secondary).truncate_head().max_w(320.0)
}

// MARK: General

/// Where installed skills live: MCP Hub's store, or npx skills' folder.
fn skills_store_row(l: Look, st: &State) -> El {
    let p = l.p;
    let current = s(&st.snap, &["skills", "storeKind"]).to_string();
    let current = if current.is_empty() { "hub".to_string() } else { current };
    let control = if st.busy.contains("skills-store") {
        spinner(p, 16.0)
    } else {
        let seg = |id: &'static str, label: &'static str| {
            let on = current == id;
            row()
                .key(format!("skills-store-{id}"))
                .h(22.0)
                .px(10.0)
                .radius(6.0)
                .center()
                .fill(if on { l.card } else { Color::TRANSPARENT })
                .role("radio")
                .checked(on)
                .label(label)
                .child(text(label).font(font(11.5, if on { 620.0 } else { 520.0 })).color(if on { p.text } else { p.secondary }))
                .on_press(move |st: &mut State| {
                    if s(&st.snap, &["skills", "storeKind"]) == id || (id == "hub" && s(&st.snap, &["skills", "storeKind"]).is_empty()) {
                        return;
                    }
                    run(st, "skills-store", args(&["skills", "store", id]), |st, tx, r| match r {
                        Ok(v) => toast(st, tx, cli::message(&v, "Moved"), false),
                        Err(e) => toast(st, tx, e, true),
                    });
                })
        };
        row()
            .padding(2.0)
            .gap(2.0)
            .radius(8.0)
            .fill(p.ink.alpha(if p.dark { 0.08 } else { 0.05 }))
            .role("radiogroup")
            .label("Keep installed skills in")
            .child(seg("hub", "MCP Hub"))
            .child(seg("npx", "npx skills"))
    };
    form_row(
        l,
        "Keep installed skills in",
        Some(if current == "npx" {
            "~/.agents/skills, as npx skills keeps them, linked from ~/.claude/skills. The npx skills CLI and MCP Hub share the same copies."
        } else {
            "MCP Hub's own folder, linked into ~/.agents/skills and ~/.claude/skills, so each agent can be turned on or off per skill."
        }),
        control,
    )
}

/// Read `history` again (whether it's on, and what it holds).
pub fn load_history(st: &mut State) {
    run(st, "history-load", args(&["history"]), |st, _, r| {
        if let Ok(v) = r {
            st.history = Some(v);
        }
    });
}

/// A count with thousands separators.
fn thousands(n: u64) -> String {
    let digits = n.to_string();
    let mut out = String::new();
    for (i, c) in digits.chars().enumerate() {
        if i > 0 && (digits.len() - i) % 3 == 0 {
            out.push(',');
        }
        out.push(c);
    }
    out
}

fn megabytes(bytes: u64) -> String {
    if bytes >= 1 << 30 { format!("{:.1} GB", bytes as f64 / (1u64 << 30) as f64) } else { format!("{} MB", bytes.div_ceil(1 << 20)) }
}

fn ago(unix: u64) -> String {
    let now = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|d| d.as_secs()).unwrap_or(0);
    let secs = now.saturating_sub(unix);
    match secs {
        0..60 => "just now".into(),
        60..3600 => format!("{} min ago", secs / 60),
        3600..86400 => plural(secs / 3600, "hour ago", "hours ago"),
        _ => plural(secs / 86400, "day ago", "days ago"),
    }
}

/// Session history: off unless turned on; then what's kept, and Import Now.
fn history_rows(l: Look, st: &State) -> Vec<El> {
    let p = l.p;
    let Some(h) = st.history.as_ref() else {
        return vec![form_row(l, "Keep a searchable history of agent sessions", None, spinner(p, 16.0))];
    };
    let on = b(h, &["enabled"]);
    let toggle = if st.busy.contains("history-toggle") {
        spinner(p, 16.0)
    } else {
        switch(p, on).label("Keep a searchable history of agent sessions").on_press(move |st: &mut State| {
            run(st, "history-toggle", args(&["history", if on { "disable" } else { "enable" }]), |st, tx, r| match r {
                Ok(v) => {
                    toast(st, tx, cli::message(&v, "Changed"), false);
                    st.history = Some(v);
                }
                Err(e) => toast(st, tx, e, true),
            });
        })
    };
    let mut rows = vec![form_row(
        l,
        "Keep a searchable history of agent sessions",
        Some(
            "Copies Claude Code, Codex and OpenCode sessions into a database on this Mac, so any agent can find earlier work with the hub's history_search tool. Thinking isn't kept, and tool output is shortened.",
        ),
        toggle,
    )];
    let stats = h.get("stats").filter(|v| v.is_object());
    let importing = b(h, &["hub", "importing"]) || st.busy.contains("history-import");
    if on || stats.is_some() {
        let kept = match stats {
            Some(v) => format!(
                "{} · {} messages · {}",
                plural(n(v, &["sessions"]), "session", "sessions"),
                thousands(n(v, &["messages"])),
                megabytes(n(v, &["bytes"]))
            ),
            None => "Nothing yet".into(),
        };
        let mut caption = tilde(s(h, &["database"]));
        if importing {
            caption = format!("Importing… · {caption}");
        } else if n(h, &["hub", "lastImport"]) > 0 {
            caption = format!("Last import {} · {caption}", ago(n(h, &["hub", "lastImport"])));
        }
        let error = s(h, &["hub", "error"]);
        if !error.is_empty() {
            caption = format!("{error} · {caption}");
        }
        let excluded: Vec<&str> = list(h, &["exclude"]).iter().filter_map(Value::as_str).collect();
        if !excluded.is_empty() {
            caption = format!("{caption} · leaves out {}", excluded.iter().map(|e| tilde(e)).collect::<Vec<_>>().join(", "));
        }
        let action = if importing {
            spinner(p, 16.0)
        } else if on {
            button(p, "Import Now", false).on_press(|st: &mut State| {
                run(st, "history-import", args(&["history", "import"]), |st, tx, r| match r {
                    Ok(v) => {
                        toast(st, tx, cli::message(&v, "Imported"), false);
                        st.history = Some(v);
                    }
                    Err(e) => toast(st, tx, e, true),
                });
            })
        } else {
            el()
        };
        rows.push(form_row(l, &kept, Some(&caption), action));
    }
    if stats.is_some() {
        let delete = if st.confirm_history_delete {
            row()
                .gap(6.0)
                .child(button(p, "Cancel", false).on_press(|st: &mut State| st.confirm_history_delete = false))
                .child(danger_button(p, "Delete").on_press(|st: &mut State| {
                    st.confirm_history_delete = false;
                    run(st, "history-delete", args(&["history", "disable", "--delete"]), |st, tx, r| match r {
                        Ok(v) => {
                            toast(st, tx, cli::message(&v, "Deleted"), false);
                            st.history = Some(v);
                        }
                        Err(e) => toast(st, tx, e, true),
                    });
                }))
        } else if st.busy.contains("history-delete") {
            spinner(p, 16.0)
        } else {
            button(p, "Delete History…", false).on_press(|st: &mut State| st.confirm_history_delete = true)
        };
        rows.push(form_row(
            l,
            "Delete the history",
            Some("Turns session history off and deletes the database. Your agents' own transcripts aren't touched."),
            delete,
        ));
    }
    rows
}

fn general(l: Look, st: &State) -> El {
    let p = l.p;
    let status = &st.snap["status"];
    let running = b(status, &["running"]);

    // Startup
    let mut startup = Vec::new();
    match st.login {
        Some(on) => startup.push(form_row(
            l,
            "Open MCP Hub at login",
            None,
            switch(p, on).label("Open MCP Hub at login").on_press(move |st: &mut State| {
                let me = st.me.clone();
                thread::spawn(move || {
                    let r = super::login_item::set(!on);
                    me.update(move |st, tx| {
                        st.login = Some(super::login_item::status() == super::login_item::Status::On);
                        match r {
                            Ok(m) => toast(st, tx, m, false),
                            Err(e) => toast(st, tx, e, true),
                        }
                    });
                });
            }),
        )),
        None => startup.push(form_row(
            l,
            "Open MCP Hub at login",
            Some("Available when MCP Hub runs from its app bundle."),
            text("Unavailable").font(font(12.0, 500.0)).color(p.tertiary),
        )),
    }
    let show = st.show_at_launch;
    startup.push(form_row(
        l,
        "Open the MCP Hub window at launch",
        Some(if st.show_in.menu_bar() {
            "Otherwise MCP Hub waits in the menu bar until you click it."
        } else {
            "Otherwise MCP Hub waits in the Dock until you click it."
        }),
        switch(p, show).label("Open the window at launch").on_press(move |st: &mut State| {
            st.show_at_launch = !show;
            if let Err(e) = save_show_at_launch(!show) {
                st.toast_error(e);
            }
        }),
    ));

    // Hub
    let state = if running {
        row()
            .gap(6.0)
            .center_y()
            .child(el().size(7.0, 7.0).radius(3.5).fill(p.green))
            .child(
                text(format!(
                    "Running · {} · {}",
                    plural(n(status, &["up"]), "server", "servers"),
                    plural(n(status, &["sessions"]), "session", "sessions")
                ))
                .font(font(12.0, 500.0).features("tnum"))
                .color(p.secondary),
            )
    } else {
        row().gap(6.0).center_y().child(el().size(7.0, 7.0).radius(3.5).fill(p.tertiary)).child(text("Not running").font(font(12.0, 500.0)).color(p.secondary))
    };
    let start_stop = match (running, st.busy.contains("start") || st.busy.contains("stop")) {
        (_, true) => spinner(p, 16.0),
        (true, _) => button(p, "Stop", false).on_press(|st: &mut State| act(st, "stop", args(&["stop"]))),
        (false, _) => button(p, "Start", true).on_press(|st: &mut State| act(st, "start", args(&["start"]))),
    };
    let agent_state = s(status, &["launchAgent"]);
    let keep_on = agent_state == "installed";
    let keep = if agent_state == "unavailable" {
        text("Unavailable").font(font(12.0, 500.0)).color(p.tertiary)
    } else if st.busy.contains("launch-agent") {
        spinner(p, 16.0)
    } else {
        switch(p, keep_on).label("Keep the hub running").on_press(move |st: &mut State| {
            act(st, "launch-agent", args(&[if keep_on { "uninstall" } else { "install" }]))
        })
    };
    let (config, log) = (s(status, &["config"]).to_string(), s(status, &["log"]).to_string());
    let store = s(&st.snap, &["skills", "store"]).to_string();
    let reveal = |p: Palette, key: &str, path: String| {
        super::glyph_button(p, format!("reveal-{key}"), &glyphs::FINDER, "Show in Finder".to_string()).on_press_tx(move |st: &mut State, tx| {
            let full = if let Some(rest) = path.strip_prefix("~/") {
                format!("{}/{rest}", std::env::var("HOME").unwrap_or_default())
            } else {
                path.clone()
            };
            if let Err(e) = cli::reveal(&full) {
                toast(st, tx, e, true);
            }
        })
    };
    let (config2, log2) = (config.clone(), log.clone());
    let hub = vec![
        form_row(l, "Status", None, row().gap(10.0).center_y().child(state).child(start_stop)),
        form_row(
            l,
            "Keep the hub running",
            Some(if agent_state == "unavailable" {
                "Not available in a test setup."
            } else {
                "Starts at login and restarts if it stops. Otherwise agents start it when they need it."
            }),
            keep,
        ),
        form_row(l, "Socket", None, value_text(l, &tilde(s(status, &["socket"])))),
        form_row(
            l,
            "Config",
            Some(&tilde(&config)),
            row().gap(6.0).center_y().child(reveal(p, "config", config2)).child(button(p, "Open", false).on_press_tx(move |st: &mut State, tx| {
                if let Err(e) = cli::open(&config, false) {
                    toast(st, tx, e, true);
                }
            })),
        ),
        form_row(
            l,
            "Log",
            Some(&tilde(&log)),
            row().gap(6.0).center_y().child(reveal(p, "log", log2)).child(button(p, "Open in Console", false).on_press_tx(move |st: &mut State, tx| {
                if let Err(e) = cli::open(&log, true) {
                    toast(st, tx, e, true);
                }
            })),
        ),
        form_row(l, "Skills", Some(&format!("{store} — the skills MCP Hub manages")), reveal(p, "store", store.clone())),
    ];

    // Uninstall
    let uninstall = if st.confirm_uninstall {
        row()
            .gap(6.0)
            .child(button(p, "Cancel", false).on_press(|st: &mut State| st.confirm_uninstall = false))
            .child(danger_button(p, "Uninstall").on_press(uninstall))
    } else if st.busy.contains("uninstall") {
        spinner(p, 16.0)
    } else {
        button(p, "Uninstall…", false).on_press(|st: &mut State| st.confirm_uninstall = true)
    };
    col()
        .w_full()
        .gap(20.0)
        .child(section(l, "Appearance", vec![presence_choice(l, st.show_in)]))
        .child(section(l, "Startup", startup))
        .child(section(l, "Skills", vec![skills_store_row(l, st)]))
        .child(section(l, "Session History", history_rows(l, st)))
        .child(section(l, "Hub", hub))
        .child(section(
            l,
            "Uninstall",
            vec![form_row(
                l,
                "Uninstall MCP Hub",
                Some("Stops the hub, removes its LaunchAgent and takes it out of your agents, then moves the app to the Trash and quits. Your config and installed skills stay."),
                uninstall,
            )],
        ))
}

/// Stop the hub, remove the LaunchAgent and the hub's entry in every agent, then
/// move this app to the Trash and quit.
fn uninstall(st: &mut State) {
    st.confirm_uninstall = false;
    if !st.busy.insert("uninstall".into()) {
        return;
    }
    let me = st.me.clone();
    thread::spawn(move || {
        let mut errors = Vec::new();
        let steps: [&[&str]; 9] = [
            &["uninstall"],
            &["stop"],
            &["agents", "remove", "claude-code"],
            &["agents", "remove", "codex"],
            &["agents", "remove", "claude-desktop"],
            &["agents", "remove", "cursor"],
            &["agents", "remove", "vscode"],
            &["agents", "remove", "opencode"],
            &["agents", "remove", "grok"],
        ];
        for step in steps {
            let argv: Vec<String> = step.iter().map(|s| s.to_string()).collect();
            if let Err(e) = cli::run(&argv)
                && !e.contains("isn't installed")
            {
                errors.push(e);
            }
        }
        let bundle = std::env::current_exe()
            .ok()
            .and_then(|exe| exe.ancestors().find(|p| p.extension().is_some_and(|e| e == "app")).map(|p| p.to_path_buf()));
        if errors.is_empty()
            && let Some(app) = bundle
        {
            let trash = PathBuf::from(std::env::var_os("HOME").unwrap_or_default()).join(".Trash");
            let name = app.file_name().map(|n| n.to_owned()).unwrap_or_default();
            if std::fs::rename(&app, trash.join(&name)).is_ok() {
                std::process::exit(0);
            }
            errors.push(format!("Couldn't move {} to the Trash; drag it there yourself.", app.display()));
        }
        me.update(move |st, tx| {
            st.busy.remove("uninstall");
            if errors.is_empty() {
                toast(st, tx, "Removed the hub. This copy isn't in an app bundle, so delete it yourself.", false);
            } else {
                toast(st, tx, errors.join(" "), true);
            }
        });
    });
}

// MARK: Agents

/// Read every agent's own servers again.
pub fn load_agents(st: &mut State) {
    run(st, "agent-servers", args(&["agents", "servers"]), |st, tx, r| match r {
        Ok(v) => st.agent_servers = Some(v),
        Err(e) => toast(st, tx, e, true),
    });
}

/// Run an agent command, show its result, and reload the servers.
fn agent_act(st: &mut State, key: &str, argv: Vec<String>) {
    run(st, key, argv, |st, tx, r| {
        match r {
            Ok(v) => {
                let msg = match list(&v, &["results"]) {
                    [] => cli::message(&v, "Done"),
                    results => {
                        let moved: Vec<&str> = results.iter().filter(|r| s(r, &["status"]) == "moved").map(|r| s(r, &["name"])).collect();
                        format!("Moved {} to the hub", moved.join(", "))
                    }
                };
                toast(st, tx, msg, false);
            }
            Err(e) => toast(st, tx, e, true),
        }
        st.agents = None;
        load_agents(st);
    });
}

fn start_agent_edit(st: &mut State, agent: &str, server: Option<&Value>) {
    st.agent_removing = None;
    st.agent_edit = Some(match server {
        Some(sv) => {
            let mut words = vec![cli::quote(s(sv, &["command"]))];
            words.extend(list(sv, &["args"]).iter().filter_map(Value::as_str).map(cli::quote));
            let env = sv.get("env").and_then(Value::as_object).map(|m| {
                let mut keys: Vec<&String> = m.keys().collect();
                keys.sort();
                keys.iter().map(|k| format!("{k}={}", m[*k].as_str().unwrap_or(""))).collect::<Vec<_>>().join("\n")
            });
            super::AgentEdit {
                agent: agent.to_string(),
                original: Some(s(sv, &["name"]).to_string()),
                name: TextEdit::new(s(sv, &["name"])),
                command: TextEdit::new(if s(sv, &["transport"]) == "stdio" { words.join(" ") } else { String::new() }),
                url: TextEdit::new(s(sv, &["url"])),
                env: TextEdit::new(env.unwrap_or_default()),
                remote: s(sv, &["transport"]) != "stdio",
            }
        }
        None => super::AgentEdit {
            agent: agent.to_string(),
            original: None,
            name: TextEdit::new(""),
            command: TextEdit::new(""),
            url: TextEdit::new(""),
            env: TextEdit::new(""),
            remote: false,
        },
    });
}

fn save_agent_edit(st: &mut State, tx: &mut Tx) {
    let Some(e) = &st.agent_edit else { return };
    let name = e.name.text.trim().to_string();
    if name.is_empty() {
        return toast(st, tx, "Give the server a name", true);
    }
    let verb = if e.original.is_some() { "set" } else { "add" };
    let mut argv = args(&["agents", "servers", verb, &e.agent, &name]);
    if e.remote {
        argv.push("--url".into());
        argv.push(e.url.text.trim().to_string());
    } else {
        if let Err(msg) = super::pairs_args(&e.env.text, "--env", &mut argv) {
            return toast(st, tx, msg, true);
        }
        argv.push("--command-line".into());
        argv.push(e.command.text.trim().to_string());
    }
    let renamed = e.original.as_ref().filter(|o| **o != name).cloned();
    let agent = e.agent.clone();
    run(st, "agent-save", argv, move |st, tx, r| {
        match r {
            Ok(v) => {
                st.agent_edit = None;
                toast(st, tx, cli::message(&v, "Saved"), false);
            }
            Err(e) => toast(st, tx, e, true),
        }
        // A rename: the old entry goes once the new one is in.
        if let (Some(old), None) = (renamed, st.agent_edit.as_ref()) {
            agent_act(st, "agent-rename", args(&["agents", "servers", "remove", &agent, &old]));
        } else {
            load_agents(st);
        }
    });
}

fn agent_form(l: Look, st: &State, e: &super::AgentEdit) -> El {
    let p = l.p;
    let kind = |label: &'static str, remote: bool| {
        let on = e.remote == remote;
        row()
            .key(format!("agent-kind-{label}"))
            .h(22.0)
            .px(10.0)
            .radius(6.0)
            .center()
            .fill(if on { l.card } else { Color::TRANSPARENT })
            .role("tab")
            .checked(on)
            .label(label)
            .child(text(label).font(font(11.5, if on { 620.0 } else { 500.0 })).color(if on { p.text } else { p.secondary }))
            .on_press(move |st: &mut State| {
                if let Some(e) = st.agent_edit.as_mut() {
                    e.remote = remote;
                }
            })
    };
    let mut form = col()
        .key("agent-form")
        .w_full()
        .px(12.0)
        .py(12.0)
        .gap(10.0)
        .child(row().padding(2.0).gap(2.0).radius(8.0).fill(p.ink.alpha(if p.dark { 0.08 } else { 0.05 })).child(kind("Local (command)", false)).child(kind("Remote (URL)", true)))
        .child(super::labeled(p, "Name", super::field(p, &e.name, "agent-name", "sentry", |st| &mut st.agent_edit.as_mut().unwrap().name, None)));
    if e.remote {
        form = form.child(super::labeled(p, "URL", super::field(p, &e.url, "agent-url", "https://example.com/mcp", |st| &mut st.agent_edit.as_mut().unwrap().url, None)));
    } else {
        form = form
            .child(super::labeled(p, "Command", super::field(p, &e.command, "agent-command", "npx -y @sentry/mcp-server", |st| &mut st.agent_edit.as_mut().unwrap().command, None)))
            .child(super::labeled(p, "Environment (one KEY=VALUE per line)", super::area(p, &e.env, "agent-env", "API_KEY=...", |st| &mut st.agent_edit.as_mut().unwrap().env)));
    }
    form.child(
        row()
            .w_full()
            .gap(8.0)
            .child(spacer())
            .child(button(p, "Cancel", false).on_press(|st: &mut State| st.agent_edit = None))
            .child(if st.busy.contains("agent-save") {
                spinner(p, 16.0)
            } else {
                button(p, if e.original.is_some() { "Save" } else { "Add Server" }, true).on_press_tx(save_agent_edit)
            }),
    )
}

fn agent_server_row(l: Look, st: &State, agent: &str, sv: &Value) -> El {
    let p = l.p;
    let name = s(sv, &["name"]).to_string();
    let what = if s(sv, &["transport"]) == "stdio" {
        let mut w = vec![cli::quote(s(sv, &["command"]))];
        w.extend(list(sv, &["args"]).iter().filter_map(Value::as_str).map(cli::quote));
        w.join(" ")
    } else {
        format!("{} · {}", s(sv, &["transport"]), s(sv, &["url"]))
    };
    let mut title = row().gap(6.0).center_y().child(text(name.clone()).font(font(13.0, 600.0)).color(p.text));
    if b(sv, &["isHub"]) {
        title = title.child(chip(p, "MCP Hub", p.accent));
    } else if b(sv, &["sameAsHub"]) {
        title = title.child(chip(p, "Also in the hub", p.orange));
    } else if b(sv, &["inHub"]) {
        title = title.child(chip(p, "Hub has a different one", p.orange));
    }
    if !b(sv, &["enabled"]) {
        title = title.child(chip(p, "Off", p.secondary));
    }
    let mut info = col().grow(1.0).shrink().gap(2.0).child(title).child(text(what).font(mono(11.0, 450.0)).color(p.secondary).truncate());
    if b(sv, &["shareable"]) && !s(sv, &["caution"]).is_empty() {
        info = info.child(text(s(sv, &["caution"]).to_string()).w_full().wrap().font(font(11.0, 450.0).lh(14.0)).color(p.orange));
    }
    if !b(sv, &["shareable"]) && !b(sv, &["isHub"]) {
        info = info.child(text(format!("Stays in the agent: {}", s(sv, &["why"]))).w_full().wrap().font(font(11.0, 450.0).lh(14.0)).color(p.tertiary));
    }
    let key = format!("{agent}/{name}");
    let copied = if s(sv, &["transport"]) == "stdio" {
        let mut w = vec![cli::quote(s(sv, &["command"]))];
        w.extend(list(sv, &["args"]).iter().filter_map(Value::as_str).map(cli::quote));
        w.join(" ")
    } else {
        s(sv, &["url"]).to_string()
    };
    let what_label = if s(sv, &["transport"]) == "stdio" { "command" } else { "URL" };
    let copy_btn = super::glyph_button(p, format!("copy-{key}"), &glyphs::COPY, format!("Copy {name}'s {what_label}"))
        .on_press_tx(move |st: &mut State, tx| copy(st, tx, &copied, &format!("Copied the {what_label}")));
    let trailing = if st.agent_removing.as_ref().is_some_and(|(a, n)| a == agent && *n == name) {
        let (ag, n) = (agent.to_string(), name.clone());
        row()
            .gap(6.0)
            .child(button(p, "Keep", false).on_press(|st: &mut State| st.agent_removing = None))
            .child(danger_button(p, "Remove").on_press(move |st: &mut State| {
                st.agent_removing = None;
                agent_act(st, &format!("remove-{ag}/{n}"), args(&["agents", "servers", "remove", &ag, &n]));
            }))
    } else if st.busy.iter().any(|k| k.ends_with(&key)) {
        spinner(p, 16.0)
    } else if b(sv, &["isHub"]) {
        copy_btn
    } else {
        let mut r = row().gap(4.0).center_y();
        if b(sv, &["shareable"]) && (!b(sv, &["inHub"]) || b(sv, &["sameAsHub"])) {
            let (ag, n) = (agent.to_string(), name.clone());
            r = r.child(
                button(p, if b(sv, &["sameAsHub"]) { "Drop Duplicate" } else { "Move to Hub" }, true)
                    .help("Run it once in the hub for every session, and take it out of the agent")
                    .on_press(move |st: &mut State| agent_act(st, &format!("move-{ag}/{n}"), args(&["agents", "servers", "move", &ag, &n]))),
            );
        }
        let (ag, sv2, ag2, n2) = (agent.to_string(), sv.clone(), agent.to_string(), name.clone());
        r.child(copy_btn)
            .child(super::glyph_button(p, format!("edit-{key}"), &glyphs::GEAR, format!("Edit {name}")).on_press(move |st: &mut State| start_agent_edit(st, &ag, Some(&sv2))))
            .child(super::glyph_button(p, format!("remove-{key}"), &glyphs::TRASH, format!("Remove {name}")).on_press(move |st: &mut State| st.agent_removing = Some((ag2.clone(), n2.clone()))))
    };
    let mut card = col().w_full().child(row().key(format!("agent-server-{key}")).w_full().px(12.0).py(9.0).gap(12.0).center_y().child(info).child(trailing));
    if let Some(e) = st.agent_edit.as_ref().filter(|e| e.agent == agent && e.original.as_deref() == Some(name.as_str())) {
        card = card.child(agent_form(l, st, e));
    }
    card
}

fn agent_section(l: Look, st: &State, rep: &Value) -> El {
    let p = l.p;
    let id = s(rep, &["agent"]).to_string();
    let name = s(rep, &["name"]).to_string();
    if !b(rep, &["installed"]) {
        return section(l, &name, vec![form_row(l, &format!("{name} isn't installed"), None, el())]);
    }
    if !s(rep, &["error"]).is_empty() {
        let why = format!("{}", s(rep, &["error"]));
        return section(l, &name, vec![form_row(l, &format!("Can't read {name}'s servers"), Some(&why), el())]);
    }
    let added = b(rep, &["hubAdded"]);
    let hub_key = format!("hub-{id}");
    let hub_control = if st.busy.contains(&hub_key) {
        spinner(p, 16.0)
    } else if added {
        let ag = id.clone();
        row().gap(8.0).center_y().child(chip(p, "Added", p.green)).child(button(p, "Remove", false).on_press(move |st: &mut State| agent_act(st, &format!("hub-{ag}"), args(&["agents", "remove", &ag]))))
    } else {
        let ag = id.clone();
        button(p, "Add", true).on_press(move |st: &mut State| agent_act(st, &format!("hub-{ag}"), args(&["agents", "add", &ag])))
    };
    let mut rows = vec![form_row(
        l,
        "MCP Hub",
        Some(&if added { format!("Every {name} session gets the hub's servers.") } else { format!("Add the hub so {name} gets its servers.") }),
        hub_control,
    )];
    let servers: Vec<&Value> = list(rep, &["servers"]).iter().filter(|sv| !b(sv, &["isHub"])).collect();
    let movable = servers.iter().filter(|sv| b(sv, &["shareable"]) && (!b(sv, &["inHub"]) || b(sv, &["sameAsHub"]))).count();
    if movable > 0 {
        let ag = id.clone();
        let control = if st.confirm_move_all.as_deref() == Some(id.as_str()) {
            row().gap(6.0).child(button(p, "Cancel", false).on_press(|st: &mut State| st.confirm_move_all = None)).child(button(p, "Move All", true).on_press(move |st: &mut State| {
                st.confirm_move_all = None;
                agent_act(st, &format!("move-all-{ag}"), args(&["agents", "servers", "move", &ag, "--all"]));
            }))
        } else if st.busy.contains(&format!("move-all-{id}")) {
            spinner(p, 16.0)
        } else {
            let ag = id.clone();
            button(p, &format!("Move {movable} to the Hub…"), false).on_press(move |st: &mut State| st.confirm_move_all = Some(ag.clone()))
        };
        rows.push(form_row(
            l,
            &format!("{} {name} runs itself could run once in the hub", plural(movable as u64, "server", "servers")),
            Some(&format!("Moving copies each into the hub and takes it out of {name}; the hub is added if needed. {name}'s config is backed up first.")),
            control,
        ));
    }
    for sv in &servers {
        rows.push(agent_server_row(l, st, &id, sv));
    }
    if let Some(e) = st.agent_edit.as_ref().filter(|e| e.agent == id && e.original.is_none()) {
        rows.push(agent_form(l, st, e));
    } else {
        let ag = id.clone();
        rows.push(form_row(
            l,
            &format!("Add a server to {name}"),
            None,
            button(p, "Add Server…", false).on_press(move |st: &mut State| start_agent_edit(st, &ag, None)),
        ));
    }
    col().w_full().gap(6.0).child(section(l, &name, rows)).child(
        text(match id.as_str() {
            "claude-code" | "codex" | "grok" => format!("{name}'s servers are changed with its own CLI; {} is backed up before each change.", s(rep, &["config"])),
            "claude-desktop" => format!("Changes are made in {}, backed up first. Quit and reopen Claude Desktop to load them.", s(rep, &["config"])),
            _ => format!("Changes are made in {}, backed up first; its other settings are kept.", s(rep, &["config"])),
        })
            .w_full()
            .wrap()
            .pl(2.0)
            .font(font(11.0, 450.0))
            .color(p.tertiary),
    )
}

fn agents(l: Look, st: &State) -> El {
    let p = l.p;
    let command: Vec<String> = st
        .agents
        .as_ref()
        .map(|a| list(a, &["command"]).iter().filter_map(Value::as_str).map(cli::quote).collect())
        .unwrap_or_else(|| cli::binary().map(|b| vec![cli::quote(&b.display().to_string())]).unwrap_or_default());
    let command = command.join(" ");
    let copy_cmd = command.clone();
    let mut page = col().w_full().gap(20.0);
    match &st.agent_servers {
        None => page = page.child(row().w_full().center().py(20.0).child(spinner(p, 18.0))),
        Some(v) => {
            for rep in list(v, &["agents"]) {
                page = page.child(agent_section(l, st, rep));
            }
        }
    }
    page.child(section(
        l,
        "Other MCP clients",
        vec![form_row(
            l,
            "Any other MCP client",
            Some(&format!("Add a stdio server that runs {command}")),
            button(p, "Copy", false).on_press_tx(move |st: &mut State, tx| copy(st, tx, &copy_cmd, "Copied the command for your agent's MCP config")),
        )],
    ))
}

// MARK: About

fn about(l: Look, st: &State) -> El {
    let p = l.p;
    let status = &st.snap["status"];
    let mark = row()
        .size(96.0, 96.0)
        .radius(22.0)
        .continuous_corners()
        .center()
        .linear_gradient(160.0, [(0.0, oklch(0.46, 0.09, 275.0)), (1.0, oklch(0.26, 0.07, 285.0))])
        .border(0.5, Color::WHITE.alpha(0.14))
        .box_shadow(Shadow::core_animation(0.0, 6.0, 20.0, Color::BLACK.alpha(0.3)))
        .child(icon(&glyphs::HUB, 64.0).color(Color::WHITE.alpha(0.94)))
        .a11y_hidden();
    let version = if b(status, &["running"]) { s(status, &["version"]).to_string() } else { "hub not running".to_string() };
    let copy_version = format!("MCP Hub {} · hub {}", env!("CARGO_PKG_VERSION"), version);
    col()
        .w_full()
        .py(24.0)
        .gap(18.0)
        .center()
        .child(
            col()
                .gap(10.0)
                .center()
                .child(mark)
                .child(text("MCP Hub").font(font(22.0, 800.0)).color(p.text).role("heading").level(1))
                .child(text(format!("Version {} · hub {version}", env!("CARGO_PKG_VERSION"))).font(font(12.0, 450.0).features("tnum")).color(p.secondary)),
        )
        .child(
            text("One copy of every MCP server for all your agents, and one place to manage your servers and skills.")
                .w(440.0)
                .wrap()
                .font(font(13.0, 450.0).lh(18.0))
                .color(p.secondary)
                .align(Align::Center),
        )
        .child(button(p, "Copy Version", false).on_press_tx(move |st: &mut State, tx| copy(st, tx, &copy_version, "Copied the version")))
        .child(text("© 2026 Austin Drummond").font(font(11.0, 450.0)).color(p.tertiary))
}

// MARK: window

fn toolbar(l: Look, st: &State) -> El {
    let p = l.p;
    let mut tabs = row().gap(2.0).role("tablist");
    for tab in Tab::ALL {
        let on = tab == st.settings_tab;
        tabs = tabs.child(
            col()
                .key(format!("settings-tab-{}", tab.title()))
                .w(74.0)
                .h(50.0)
                .gap(3.0)
                .radius(8.0)
                .center()
                .fill(if on { p.ink.alpha(if p.dark { 0.1 } else { 0.07 }) } else { Color::TRANSPARENT })
                .hover(p.ink.alpha(0.04))
                .press(p.ink.alpha(0.08))
                .role("tab")
                .checked(on)
                .label(tab.title())
                .child(icon(tab.glyph(), 22.0).color(if on { p.accent } else { p.secondary }))
                .child(text(tab.title()).font(font(11.0, if on { 600.0 } else { 500.0 })).color(if on { p.text } else { p.secondary }))
                .on_press(move |st: &mut State| {
                    st.settings_tab = tab;
                    if tab == Tab::Agents {
                        load_agents(st);
                    }
                    if tab == Tab::General {
                        load_history(st);
                    }
                }),
        );
    }
    col()
        .w_full()
        .h(TITLEBAR)
        .fill(l.chrome)
        .window_drag()
        .center()
        .gap(2.0)
        .child(text(st.settings_tab.title()).font(font(13.0, 650.0)).color(p.text).role("heading"))
        .child(tabs)
}

pub fn view(st: &State, cx: &mut Cx<State>) -> El {
    let l = look(cx.system_dark());
    let page = match st.settings_tab {
        Tab::General => general(l, st),
        Tab::Agents => agents(l, st),
        Tab::About => about(l, st),
    };
    let ground = rune::color::hex(if l.p.dark { "#1e1e1e" } else { "#f6f6f6" }).unwrap_or(Color::BLACK);
    let mut root = col()
        .w_full()
        .h_full()
        .fill(ground)
        .on_key(|_: &mut State, ev: &KeyEvent, tx: &mut Tx| {
            if ev.mods.cmd && ev.key == Key::Text("w".into()) {
                tx.close_window();
                return true;
            }
            false
        })
        .child(toolbar(l, st))
        .child(el().h(0.5).w_full().fill(l.p.hairline))
        .child(
            col()
                .key(format!("settings-scroll-{}", st.settings_tab.title()))
                .w_full()
                .grow(1.0)
                .min_h(0.0)
                .scroll(ScrollSpec { stick_bottom: false })
                .child(col().key(format!("settings-page-{}", st.settings_tab.title())).w_full().px(20.0).pt(18.0).pb(22.0).transition(Transition::opacity()).child(page)),
        );
    if let Some(t) = st.toast.as_ref().filter(|t| t.until > std::time::Instant::now()) {
        root = root.child(row().w_full().px(20.0).pb(16.0).child(spacer()).child(super::toast_view(l.p, t)).child(spacer()));
    }
    root
}
