//! The Settings window, laid out as a macOS Settings window (as Porthole's
//! is): toolbar tabs under the title, then grouped sections of label and
//! control rows. It shares the app's state, so it shows the same live
//! snapshot, and every action runs the CLI.

use std::path::PathBuf;
use std::thread;

use rune::{Align, Color, Cx, El, Icon, Key, KeyEvent, Shadow, Transition, Tx, col, el, icon, oklch, row, spacer, text};
use serde_json::Value;

use super::cli::{self, b, list, n, s};
use super::{
    Palette, State, act, args, button, check_agents, chip, copy, danger_button, font, glyphs, mono, palette,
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

/// Whether the window opens at launch (on unless turned off).
pub fn show_at_launch() -> bool {
    std::fs::read_to_string(prefs_path())
        .ok()
        .and_then(|t| serde_json::from_str::<Value>(&t).ok())
        .and_then(|v| v.get("showAtLaunch").and_then(Value::as_bool))
        .unwrap_or(true)
}

fn save_show_at_launch(on: bool) -> Result<(), String> {
    let path = prefs_path();
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    }
    std::fs::write(&path, serde_json::json!({"showAtLaunch": on}).to_string()).map_err(|e| e.to_string())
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
        Some("Otherwise MCP Hub waits in the menu bar until you click it."),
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
        .child(section(l, "Startup", startup))
        .child(section(l, "Hub", hub))
        .child(section(
            l,
            "Uninstall",
            vec![form_row(
                l,
                "Uninstall MCP Hub",
                Some("Stops the hub, removes its LaunchAgent and takes it out of Claude Code, then moves the app to the Trash and quits. Your config and installed skills stay."),
                uninstall,
            )],
        ))
}

/// Stop the hub, remove the LaunchAgent and the Claude Code entry, then
/// move this app to the Trash and quit.
fn uninstall(st: &mut State) {
    st.confirm_uninstall = false;
    if !st.busy.insert("uninstall".into()) {
        return;
    }
    let me = st.me.clone();
    thread::spawn(move || {
        let mut errors = Vec::new();
        for step in [&["uninstall"][..], &["stop"], &["agents", "remove", "claude-code"]] {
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

fn agents(l: Look, st: &State) -> El {
    let p = l.p;
    let claude = st.agents.as_ref().and_then(|a| list(a, &["agents"]).iter().find(|x| s(x, &["name"]) == "claude-code").cloned());
    let busy = st.busy.contains("agents") || st.busy.contains("add-claude") || st.busy.contains("remove-claude");
    let (caption, control) = match (&claude, busy) {
        (_, true) => ("Checking…".to_string(), spinner(p, 16.0)),
        (None, _) => ("Not checked yet".to_string(), button(p, "Check", false).on_press(check_agents)),
        (Some(c), _) if !b(c, &["installed"]) => ("Not installed".to_string(), el()),
        (Some(c), _) if b(c, &["configured"]) => (
            "Every Claude Code session uses the hub.".to_string(),
            row().gap(8.0).center_y().child(chip(p, "Added", p.green)).child(button(p, "Remove", false).on_press(|st: &mut State| {
                run(st, "remove-claude", args(&["agents", "remove", "claude-code"]), |st, tx, r| {
                    match r {
                        Ok(v) => toast(st, tx, cli::message(&v, "Removed"), false),
                        Err(e) => toast(st, tx, e, true),
                    }
                    check_agents(st);
                });
            })),
        ),
        (Some(_), _) => (
            "Adds the hub to Claude Code for all your projects.".to_string(),
            button(p, "Add", true).on_press(|st: &mut State| {
                run(st, "add-claude", args(&["agents", "add", "claude-code"]), |st, tx, r| {
                    match r {
                        Ok(v) => toast(st, tx, cli::message(&v, "Added"), false),
                        Err(e) => toast(st, tx, e, true),
                    }
                    check_agents(st);
                });
            }),
        ),
    };
    let command: Vec<String> = st
        .agents
        .as_ref()
        .map(|a| list(a, &["command"]).iter().filter_map(Value::as_str).map(cli::quote).collect())
        .unwrap_or_else(|| cli::binary().map(|b| vec![b.display().to_string()]).unwrap_or_default());
    let command = command.join(" ");
    let copy_cmd = command.clone();
    let mut sections = col()
        .w_full()
        .gap(20.0)
        .child(section(
            l,
            "Agents",
            vec![
                form_row(l, "Claude Code", Some(&caption), control),
                form_row(
                    l,
                    "Any other MCP client",
                    Some(&format!("Add a stdio server that runs {command}")),
                    button(p, "Copy", false).on_press_tx(move |st: &mut State, tx| copy(st, tx, &copy_cmd, "Copied the command for your agent's MCP config")),
                ),
            ],
        ));
    let import = if st.busy.contains("import") {
        spinner(p, 16.0)
    } else {
        button(p, "Import", true).on_press(|st: &mut State| {
            run(st, "import", args(&["import"]), |st, tx, r| match r {
                Ok(v) => {
                    let added = n(&v, &["added"]);
                    toast(st, tx, if added == 0 { "Nothing new to import".to_string() } else { format!("Imported {}", plural(added, "server", "servers")) }, false);
                    st.import = Some(v);
                }
                Err(e) => toast(st, tx, e, true),
            })
        })
    };
    let mut rows = vec![form_row(
        l,
        "Copy Claude Code's servers here",
        Some("Reads ~/.claude.json and never changes it. Servers that can't be shared yet (porthole, glab) stay in Claude Code."),
        import,
    )];
    if let Some(plan) = &st.import {
        let commands: Vec<&str> = list(plan, &["commands"]).iter().filter_map(Value::as_str).collect();
        if !commands.is_empty() {
            let all = commands.join("\n");
            rows.push(
                col()
                    .w_full()
                    .px(12.0)
                    .py(10.0)
                    .gap(8.0)
                    .child(text("To switch Claude Code over, run these in a terminal (back up ~/.claude.json first):").w_full().wrap().font(font(11.5, 450.0).lh(15.0)).color(p.secondary))
                    .child(text(all.clone()).w_full().wrap().selectable(true).font(mono(11.5, 450.0).lh(17.0)).color(p.text))
                    .child(row().w_full().child(spacer()).child(button(p, "Copy Commands", false).on_press_tx(move |st: &mut State, tx| copy(st, tx, &all, "Copied the commands")))),
            );
        }
    }
    sections = sections.child(section(l, "Import from Claude Code", rows));
    sections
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
                    if tab == Tab::Agents && st.agents.is_none() {
                        check_agents(st);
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
        .child(col().key(format!("settings-page-{}", st.settings_tab.title())).w_full().px(20.0).pt(18.0).pb(22.0).transition(Transition::opacity()).child(page));
    if let Some(t) = st.toast.as_ref().filter(|t| t.until > std::time::Instant::now()) {
        root = root.child(row().w_full().px(20.0).pb(16.0).child(spacer()).child(super::toast_view(l.p, t)).child(spacer()));
    }
    root
}
