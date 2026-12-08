//! mcp-hub's menu bar app: whether the hub runs, which servers it shares and
//! with how many agent sessions, and the registry (servers and skill
//! folders) to edit. A client of the hub and of servers.json: quitting it
//! stops nothing.

mod glyphs;
#[cfg(target_os = "macos")]
mod login_item;
#[cfg(target_os = "macos")]
mod menu_icon;
mod setup;
#[cfg(target_os = "macos")]
mod status_item;
mod watch;

use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use rune::{
    Align, App, AppHandle, AppSpec, Color, Cx, DisplayTarget, El, Icon, LoopSpec,
    OverlayPlacement, ScreenEdge, Shadow, SystemMaterial, TextEdit, TextStyle, Transition, Tx,
    WindowOptions, WindowSpec, col, el, icon, oklch, row, spacer, text, text_input,
};

const WIDTH: f32 = 380.0;
/// How long a confirmation stays up.
const TOAST_FOR: Duration = Duration::from_millis(3600);

/// A setup action that runs off the UI thread.
#[derive(Clone, Copy, PartialEq)]
enum Job {
    StartHub,
    Claude,
    Import,
    LaunchAgent,
    #[cfg_attr(not(target_os = "macos"), allow(dead_code))]
    Login,
}

struct Toast {
    text: String,
    failed: bool,
    seq: u64,
    until: Instant,
}

/// What a remove button is waiting to have confirmed.
#[derive(Clone, PartialEq)]
enum Removing {
    Server(String),
    Skills(String),
}

struct Panel {
    me: AppHandle<Panel>,
    hub: watch::HubStatus,
    reg: setup::Registry,
    launch_agent: bool,
    /// Opening this app at login; None outside an app bundle.
    login: Option<bool>,
    /// Claude Code's CLI was found (known right away, unlike `claude`).
    claude_code: bool,
    /// None until the first check finishes; then whether Claude Code is
    /// installed, and whether it has the hub.
    claude: Option<Option<bool>>,
    binary: bool,
    toast: Option<Toast>,
    toast_seq: u64,
    busy: Option<Job>,
    /// The add-server form.
    adding: bool,
    name_edit: TextEdit,
    command_edit: TextEdit,
    /// The add-skill-folder form.
    adding_skills: bool,
    skills_edit: TextEdit,
    removing: Option<Removing>,
    setup_open: bool,
}

impl Panel {
    /// Each setup step shown, and whether it's done.
    fn setup_steps(&self) -> Vec<bool> {
        let mut steps = vec![!self.reg.servers.is_empty()];
        if self.claude_code {
            steps.push(self.claude == Some(Some(true)));
        }
        steps.push(self.launch_agent);
        steps
    }
}

/// Re-read what's on disk: the registry, the LaunchAgent, the binary.
fn refresh_local(s: &mut Panel) {
    s.reg = setup::load_registry();
    s.launch_agent = setup::launch_agent_installed();
    s.binary = setup::hub_binary().is_some();
    s.claude_code = setup::claude_installed();
    #[cfg(target_os = "macos")]
    {
        s.login = setup::in_app_bundle().then(|| login_item::status() == login_item::Status::On);
    }
}

fn toast(s: &mut Panel, tx: &mut Tx, text: impl Into<String>, failed: bool) {
    s.toast_seq += 1;
    s.toast = Some(Toast {
        text: text.into(),
        failed,
        seq: s.toast_seq,
        until: Instant::now() + TOAST_FOR,
    });
    tx.wake_after(TOAST_FOR + Duration::from_millis(50));
}

/// Report a quick, synchronous action's result and re-read the registry.
fn report(s: &mut Panel, tx: &mut Tx, result: Result<String, String>) {
    refresh_local(s);
    match result {
        Ok(m) => toast(s, tx, m, false),
        Err(e) => toast(s, tx, e, true),
    }
}

/// Run a setup action off the UI thread, then show its result.
fn act(s: &mut Panel, job: Job, f: fn() -> Result<String, String>) {
    if s.busy.is_some() {
        return;
    }
    s.busy = Some(job);
    let me = s.me.clone();
    thread::spawn(move || {
        let result = f();
        me.update(move |s, tx| {
            s.busy = None;
            report(s, tx, result);
        });
        if job == Job::Claude {
            let claude = setup::claude_configured();
            me.update(move |s, _| s.claude = Some(claude));
        }
    });
}

// MARK: look

/// The panel's colors, in the system's light or dark appearance.
#[derive(Clone, Copy)]
struct Palette {
    dark: bool,
    ink: Color,
    text: Color,
    secondary: Color,
    tertiary: Color,
    /// Grouped rows sit on this.
    group: Color,
    hairline: Color,
    accent: Color,
    green: Color,
    orange: Color,
    red: Color,
}

fn palette(dark: bool) -> Palette {
    let ink = if dark { Color::WHITE } else { Color::BLACK };
    Palette {
        dark,
        ink,
        text: ink.alpha(0.86),
        secondary: ink.alpha(if dark { 0.56 } else { 0.52 }),
        tertiary: ink.alpha(if dark { 0.32 } else { 0.28 }),
        group: if dark {
            Color::WHITE.alpha(0.065)
        } else {
            Color::WHITE.alpha(0.62)
        },
        hairline: ink.alpha(if dark { 0.1 } else { 0.08 }),
        accent: rune::tok::accent(0, dark),
        green: if dark {
            oklch(0.76, 0.17, 150.0)
        } else {
            oklch(0.62, 0.17, 150.0)
        },
        orange: if dark {
            oklch(0.78, 0.15, 65.0)
        } else {
            oklch(0.66, 0.16, 60.0)
        },
        red: if dark {
            oklch(0.70, 0.19, 25.0)
        } else {
            oklch(0.58, 0.21, 27.0)
        },
    }
}

fn font(size: f32, weight: f32) -> TextStyle {
    TextStyle::new(size, weight)
}

fn mono(size: f32, weight: f32) -> TextStyle {
    font(size, weight).family(rune::tok::Family::SystemMono)
}

/// A rounded tile with a white glyph on a soft vertical gradient, as System
/// Settings draws its row icons.
fn tile(glyph: &'static Icon, hue: f32, chroma: f32, size: f32) -> El {
    let top = oklch(0.74, chroma, hue);
    let bottom = oklch(0.6, chroma, hue + 8.0);
    row()
        .size(size, size)
        .radius(size * 0.26)
        .continuous_corners()
        .gradient(top, bottom)
        .border(0.5, Color::BLACK.alpha(0.08))
        .center()
        .child(icon(glyph, size * 0.62).color(Color::WHITE))
        .a11y_hidden()
}

/// A steady hue for a server, from its name.
fn hue_of(name: &str) -> f32 {
    let h = name
        .bytes()
        .fold(7u32, |h, b| h.wrapping_mul(31).wrapping_add(b as u32));
    (h % 360) as f32
}

/// A dot with a soft halo that breathes, for something live.
fn live_dot(color: Color, live: bool) -> El {
    let dot = el()
        .absolute(3.0, 3.0)
        .size(7.0, 7.0)
        .radius(3.5)
        .fill(color);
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
        .child(
            icon(&glyphs::SPINNER, size)
                .color(p.secondary)
                .looping(LoopSpec::rotation(0.8)),
        )
        .label("Working")
}

/// A push button in the macOS 26 style: a capsule, filled with the accent
/// when it's the main action.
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
        .press_scale(0.97)
        .role("button")
        .label(label.to_string())
        .child(text(label.to_string()).font(font(12.0, 590.0)).color(Color::WHITE))
}

/// A small borderless glyph button.
fn glyph_button(p: Palette, key: String, glyph: &'static Icon, label: String) -> El {
    row()
        .key(key)
        .size(24.0, 24.0)
        .radius(6.0)
        .center()
        .hover(p.ink.alpha(0.06))
        .press(p.ink.alpha(0.1))
        .role("button")
        .label(label.clone())
        .help(label)
        .child(icon(glyph, 15.0).color(p.tertiary))
}

fn done_mark(p: Palette, label: &str) -> El {
    row()
        .gap(4.0)
        .center_y()
        .child(icon(&glyphs::CHECK, 14.0).color(p.green))
        .child(text(label.to_string()).font(font(12.0, 560.0)).color(p.secondary))
}

/// A switch drawn as an NSSwitch: a 32 × 18 capsule whose knob springs across.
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
        .fill(if on {
            p.accent
        } else {
            p.ink.alpha(if p.dark { 0.2 } else { 0.11 })
        })
        .role("switch")
        .checked(on);
    if on {
        track.justify_end().child(knob)
    } else {
        track.child(knob)
    }
}

fn section(p: Palette, title: &str, accessory: El) -> El {
    row()
        .w_full()
        .px(4.0)
        .center_y()
        .child(
            text(title.to_string())
                .font(font(12.0, 650.0))
                .color(p.secondary)
                .role("heading")
                .level(2),
        )
        .child(spacer())
        .child(accessory)
}

/// Rows on one rounded card, parted by hairlines that start after the icons.
fn group(p: Palette, rows: Vec<El>, inset: f32) -> El {
    let mut card = col()
        .w_full()
        .radius(12.0)
        .continuous_corners()
        .clip_rounded(12.0)
        .fill(p.group)
        .border(0.5, p.hairline);
    let n = rows.len();
    for (i, r) in rows.into_iter().enumerate() {
        card = card.child(r);
        if i + 1 < n {
            card = card.child(
                row()
                    .w_full()
                    .child(el().w(inset))
                    .child(el().h(0.5).grow(1.0).fill(p.hairline)),
            );
        }
    }
    card
}

fn count_badge(p: Palette, n: usize) -> El {
    row()
        .h(18.0)
        .px(7.0)
        .radius(9.0)
        .center()
        .fill(p.ink.alpha(0.07))
        .child(
            text(n.to_string())
                .font(font(11.0, 650.0).features("tnum"))
                .color(p.secondary),
        )
}

/// A "+ Add" link for a section header.
fn add_link(p: Palette, key: &str, label: &str) -> El {
    row()
        .key(key.to_string())
        .h(20.0)
        .px(6.0)
        .gap(3.0)
        .radius(6.0)
        .center_y()
        .hover(p.ink.alpha(0.06))
        .press(p.ink.alpha(0.1))
        .role("button")
        .label(label.to_string())
        .child(icon(&glyphs::PLUS, 12.0).color(p.accent))
        .child(text(label.to_string()).font(font(11.5, 600.0)).color(p.accent))
}

type EditOf = for<'a> fn(&'a mut Panel) -> &'a mut TextEdit;

/// A one-line text field in a well.
fn field(p: Palette, edit: &TextEdit, key: &str, label: &str, placeholder: &str, of: EditOf, submit: fn(&mut Panel, &mut Tx)) -> El {
    el().w_full()
        .h(26.0)
        .px(8.0)
        .radius(6.0)
        .fill(p.ink.alpha(if p.dark { 0.08 } else { 0.05 }))
        .border(0.5, p.hairline)
        .center_y()
        .child(
            text_input(edit, mono(12.0, 450.0))
                .single_line()
                .key(key.to_string())
                .label(label.to_string())
                .w_full()
                .color(p.text)
                .placeholder(placeholder.to_string(), p.tertiary)
                .caret(p.text, p.accent.alpha(0.3))
                .on_edit(of)
                .on_submit(submit),
        )
}

fn ago(unix: u64) -> String {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0);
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

fn plural(n: u64, one: &str, many: &str) -> String {
    if n == 1 {
        format!("1 {one}")
    } else {
        format!("{n} {many}")
    }
}

// MARK: servers

fn add_server(s: &mut Panel, tx: &mut Tx) {
    let result = setup::add_server(&s.name_edit.text, &s.command_edit.text);
    if result.is_ok() {
        s.adding = false;
        s.name_edit = TextEdit::new("");
        s.command_edit = TextEdit::new("");
    }
    report(s, tx, result);
}

fn add_form(p: Palette, s: &Panel) -> El {
    col()
        .key("add-form")
        .w_full()
        .padding(12.0)
        .gap(8.0)
        .radius(12.0)
        .continuous_corners()
        .fill(p.group)
        .border(0.5, p.hairline)
        .transition(Transition::opacity().combined(Transition::scale(0.98)))
        .child(text("Add a server").font(font(13.0, 600.0)).color(p.text))
        .child(field(p, &s.name_edit, "add-name", "Name", "name, e.g. sentry", |s| &mut s.name_edit, add_server))
        .child(field(
            p,
            &s.command_edit,
            "add-command",
            "Command",
            "command, e.g. npx -y @sentry/mcp-server",
            |s| &mut s.command_edit,
            add_server,
        ))
        .child(
            text("Starts on the first call and is shared by every session. Set env vars in servers.json.")
                .w_full()
                .wrap()
                .font(font(11.5, 450.0).lh(14.5))
                .color(p.secondary),
        )
        .child(
            row()
                .w_full()
                .gap(8.0)
                .child(spacer())
                .child(button(p, "Cancel", false).on_press(|s: &mut Panel| s.adding = false))
                .child(button(p, "Add Server", true).on_press_tx(add_server)),
        )
}

/// What a server is doing, in a word, and its color.
fn state_of(p: Palette, s: &Panel, enabled: bool, live: Option<&watch::ServerRow>) -> (String, Color) {
    if !enabled {
        return ("Off".into(), p.tertiary);
    }
    if !s.hub.running {
        return ("Hub off".into(), p.tertiary);
    }
    match live.map(|l| l.state.as_str()) {
        Some("running") => ("Running".into(), p.green),
        Some("starting") => ("Starting".into(), p.orange),
        Some("backoff") => ("Restarting".into(), p.orange),
        Some("failed") => ("Failed".into(), p.red),
        Some("stopped") => ("Idle".into(), p.secondary),
        Some(other) => (other.to_string(), p.secondary),
        None => ("Not loaded".into(), p.secondary),
    }
}

fn server_row(p: Palette, s: &Panel, spec: &mcp_hub::registry::ServerSpec) -> El {
    let live = s.hub.server(&spec.name);
    let (state, color) = state_of(p, s, spec.enabled, live);
    let running = live.is_some_and(|l| l.pid.is_some());
    let busy = live.is_some_and(|l| l.in_flight > 0);

    let mut meta = Vec::new();
    if let Some(l) = live {
        if let Some(kib) = l.rss_kib.filter(|_| running) {
            meta.push(memory(kib));
        }
        if running {
            meta.push(plural(l.sessions, "session", "sessions"));
        }
        match l.tools {
            Some(n) => meta.push(plural(n, "tool", "tools")),
            None if spec.enabled => meta.push("tools not known yet".into()),
            None => {}
        }
        if let Some(t) = l.last_call {
            meta.push(format!("used {}", ago(t)));
        }
    }

    let title = row()
        .gap(6.0)
        .center_y()
        .child(
            text(spec.name.clone())
                .font(font(13.0, 600.0))
                .color(if spec.enabled { p.text } else { p.secondary })
                .truncate(),
        )
        .child(
            row()
                .key("state")
                .gap(3.0)
                .center_y()
                .child(live_dot(color, busy))
                .child(text(state).font(font(11.0, 600.0)).color(color)),
        );
    let mut info = col().grow(1.0).shrink().gap(2.0).child(title);
    if !meta.is_empty() {
        info = info.child(
            text(meta.join(" · "))
                .font(font(11.5, 450.0).features("tnum"))
                .color(p.secondary)
                .truncate(),
        );
    }
    let command = spec.command_line();
    info = info.child(
        text(command.clone())
            .font(mono(10.5, 450.0))
            .color(p.tertiary)
            .truncate()
            .help(command),
    );
    if let Some(err) = live
        .filter(|l| l.state != "running")
        .and_then(|l| l.last_error.clone())
    {
        info = info.child(
            text(err.clone())
                .w_full()
                .wrap()
                .max_lines(2)
                .font(font(11.0, 500.0).lh(14.0))
                .color(p.red)
                .help(err),
        );
    }

    let name = spec.name.clone();
    let trailing = if s.removing == Some(Removing::Server(name.clone())) {
        let gone = name.clone();
        row()
            .gap(6.0)
            .center_y()
            .child(button(p, "Keep", false).on_press(|s: &mut Panel| s.removing = None))
            .child(danger_button(p, "Remove").on_press_tx(move |s: &mut Panel, tx| {
                s.removing = None;
                let result = setup::remove_server(&gone);
                report(s, tx, result);
            }))
    } else {
        let on = spec.enabled;
        let (ask, flip) = (name.clone(), name.clone());
        row()
            .gap(8.0)
            .center_y()
            .child(
                glyph_button(p, format!("remove-{name}"), &glyphs::TRASH, format!("Remove {name}"))
                    .on_press(move |s: &mut Panel| s.removing = Some(Removing::Server(ask.clone()))),
            )
            .child(
                switch(p, on)
                    .key(format!("enable-{name}"))
                    .label(format!("Enable {name}"))
                    .on_press_tx(move |s: &mut Panel, tx| {
                        let result = setup::set_enabled(&flip, !on).map(|()| {
                            if on {
                                format!("Turned off {flip}. Its tools leave every session.")
                            } else {
                                format!("Turned on {flip}")
                            }
                        });
                        report(s, tx, result);
                    }),
            )
    };

    row()
        .key(format!("server-{}", spec.name))
        .w_full()
        .px(12.0)
        .py(9.0)
        .gap(11.0)
        .center_y()
        .transition(Transition::opacity().combined(Transition::scale(0.98)))
        .child(tile(&glyphs::SERVER, hue_of(&spec.name), if spec.enabled { 0.13 } else { 0.0 }, 28.0))
        .child(info)
        .child(trailing)
}

fn empty_servers(p: Palette) -> El {
    col()
        .key("empty")
        .w_full()
        .padding(18.0)
        .gap(6.0)
        .center()
        .radius(12.0)
        .continuous_corners()
        .fill(p.group)
        .border(0.5, p.hairline)
        .child(icon(&glyphs::HUB, 30.0).color(p.tertiary))
        .child(text("No servers yet").font(font(13.0, 600.0)).color(p.text))
        .child(
            text("Import the ones Claude Code runs, or add one. Every agent session shares each server.")
                .w_full()
                .wrap()
                .align(Align::Center)
                .font(font(12.0, 450.0).lh(16.0))
                .color(p.secondary),
        )
}

fn servers_section(p: Palette, s: &Panel) -> El {
    let accessory = row()
        .gap(6.0)
        .center_y()
        .child(if s.reg.servers.is_empty() {
            el()
        } else {
            count_badge(p, s.reg.servers.len())
        })
        .child(if s.adding {
            el()
        } else {
            add_link(p, "add-server", "Add").on_press(|s: &mut Panel| {
                s.adding = true;
                s.removing = None;
            })
        });
    let mut out = col()
        .key("servers")
        .w_full()
        .gap(7.0)
        .child(section(p, "Servers", accessory));
    if s.adding {
        out = out.child(add_form(p, s));
    }
    if let Some(e) = &s.reg.error {
        out = out.child(notice(p, "servers.json", e));
    }
    if s.reg.servers.is_empty() {
        if !s.adding {
            out = out.child(empty_servers(p));
        }
    } else {
        out = out.child(group(
            p,
            s.reg.servers.iter().map(|spec| server_row(p, s, spec)).collect(),
            51.0,
        ));
    }
    for (name, why) in s.hub.skipped.iter().filter(|(n, _)| n != "skills") {
        out = out.child(notice(p, name, why));
    }
    out
}

fn notice(p: Palette, name: &str, why: &str) -> El {
    row()
        .key(format!("notice-{name}"))
        .w_full()
        .px(10.0)
        .py(7.0)
        .gap(7.0)
        .radius(9.0)
        .fill(p.orange.alpha(if p.dark { 0.14 } else { 0.1 }))
        .child(icon(&glyphs::ALERT, 14.0).color(p.orange))
        .child(
            text(format!("{name}: {why}"))
                .grow(1.0)
                .shrink()
                .wrap()
                .font(font(11.5, 500.0).lh(14.5))
                .color(p.text),
        )
}

// MARK: skills

fn add_skills(s: &mut Panel, tx: &mut Tx) {
    let result = setup::add_skill_dir(&s.skills_edit.text);
    if result.is_ok() {
        s.adding_skills = false;
        s.skills_edit = TextEdit::new("");
    }
    report(s, tx, result);
}

fn skills_section(p: Palette, s: &Panel) -> El {
    let accessory = if s.adding_skills {
        el()
    } else {
        add_link(p, "add-skills", "Add Folder").on_press(|s: &mut Panel| {
            s.adding_skills = true;
            s.removing = None;
        })
    };
    let mut rows: Vec<El> = s
        .reg
        .skills
        .iter()
        .map(|d| {
            let (detail, color) = match d.skills {
                None => ("Folder not found".to_string(), p.red),
                Some(n) => (plural(n as u64, "skill", "skills"), p.secondary),
            };
            let entry = d.entry.clone();
            let trailing = if s.removing == Some(Removing::Skills(entry.clone())) {
                let gone = entry.clone();
                row()
                    .gap(6.0)
                    .center_y()
                    .child(button(p, "Keep", false).on_press(|s: &mut Panel| s.removing = None))
                    .child(danger_button(p, "Remove").on_press_tx(move |s: &mut Panel, tx| {
                        s.removing = None;
                        let result = setup::remove_skill_dir(&gone);
                        report(s, tx, result);
                    }))
            } else {
                let ask = entry.clone();
                glyph_button(p, format!("remove-skills-{entry}"), &glyphs::TRASH, format!("Remove {entry}"))
                    .on_press(move |s: &mut Panel| s.removing = Some(Removing::Skills(ask.clone())))
            };
            row()
                .key(format!("skills-{entry}"))
                .w_full()
                .px(12.0)
                .py(8.0)
                .gap(11.0)
                .center_y()
                .child(tile(&glyphs::FOLDER, 220.0, 0.12, 26.0))
                .child(
                    col()
                        .grow(1.0)
                        .shrink()
                        .gap(1.0)
                        .child(text(entry.clone()).font(mono(12.0, 500.0)).color(p.text).truncate_head())
                        .child(text(detail).font(font(11.5, 450.0)).color(color)),
                )
                .child(trailing)
        })
        .collect();
    if s.adding_skills {
        rows.push(
            col()
                .key("skills-form")
                .w_full()
                .padding(12.0)
                .gap(8.0)
                .child(field(
                    p,
                    &s.skills_edit,
                    "skills-path",
                    "Skills folder",
                    "folder of skill folders, e.g. ~/skills",
                    |s| &mut s.skills_edit,
                    add_skills,
                ))
                .child(
                    row()
                        .w_full()
                        .gap(8.0)
                        .child(spacer())
                        .child(button(p, "Cancel", false).on_press(|s: &mut Panel| s.adding_skills = false))
                        .child(button(p, "Add Folder", true).on_press_tx(add_skills)),
                ),
        );
    }
    let mut out = col()
        .key("skills")
        .w_full()
        .gap(7.0)
        .child(section(p, "Skills", accessory));
    if rows.is_empty() {
        out = out.child(
            text("Add a folder of skills (each a folder with a SKILL.md) to serve them to every agent.")
                .w_full()
                .wrap()
                .px(4.0)
                .font(font(11.5, 450.0).lh(14.5))
                .color(p.tertiary),
        );
    } else {
        out = out.child(group(p, rows, 49.0));
    }
    out
}

// MARK: setup

fn setup_row(p: Palette, (glyph, hue, chroma): (&'static Icon, f32, f32), title: &str, detail: &str, trailing: El) -> El {
    row()
        .w_full()
        .px(12.0)
        .py(9.0)
        .gap(11.0)
        .center_y()
        .child(tile(glyph, hue, chroma, 26.0))
        .child(
            col()
                .grow(1.0)
                .shrink()
                .gap(1.0)
                .child(text(title.to_string()).font(font(13.0, 560.0)).color(p.text))
                .child(
                    text(detail.to_string())
                        .w_full()
                        .wrap()
                        .font(font(11.5, 450.0).lh(14.5))
                        .color(p.secondary),
                ),
        )
        .child(trailing)
}

fn setup_list(p: Palette, s: &Panel) -> El {
    let busy = |job: Job| s.busy == Some(job);
    let mut rows = Vec::new();
    if s.claude_code {
        let import = if busy(Job::Import) {
            spinner(p, 16.0)
        } else {
            button(p, "Import", s.reg.servers.is_empty())
                .on_press(|s: &mut Panel| act(s, Job::Import, setup::import_from_claude))
        };
        rows.push(setup_row(
            p,
            (&glyphs::IMPORT, 290.0, 0.14),
            "Import from Claude Code",
            "Copies its stdio servers here. Claude Code's settings aren't changed.",
            import,
        ));
        let (detail, trailing) = match (s.claude, busy(Job::Claude)) {
            (_, true) => ("Adding mcp-hub to Claude Code", spinner(p, 16.0)),
            (None, _) => ("Checking…", spinner(p, 16.0)),
            (Some(Some(true)), _) => ("Every session gets one shared server", done_mark(p, "Added")),
            (Some(_), _) => (
                "Adds mcp-hub for all your projects",
                button(p, "Add", true).on_press(|s: &mut Panel| act(s, Job::Claude, setup::add_to_claude)),
            ),
        };
        rows.push(setup_row(p, (&glyphs::TERMINAL, 45.0, 0.14), "Claude Code", detail, trailing));
    }
    rows.push(setup_row(
        p,
        (&glyphs::BRACES, 250.0, 0.02),
        "Other agents",
        "Any stdio MCP client: run mcp-hub with no arguments",
        button(p, "Copy Path", false).on_press_tx(|s: &mut Panel, tx| {
            let result = match setup::hub_binary() {
                Some(bin) => setup::copy_to_clipboard(&bin.display().to_string())
                    .map(|()| "Copied the mcp-hub path for your agent's MCP config".to_string()),
                None => Err("Can't find the mcp-hub binary".into()),
            };
            report(s, tx, result);
        }),
    ));
    let keep = if busy(Job::LaunchAgent) {
        spinner(p, 16.0)
    } else {
        let on = s.launch_agent;
        switch(p, on)
            .label("Keep the hub running")
            .on_press(move |s: &mut Panel| {
                if on {
                    act(s, Job::LaunchAgent, || setup::set_launch_agent(false))
                } else {
                    act(s, Job::LaunchAgent, || setup::set_launch_agent(true))
                }
            })
    };
    rows.push(setup_row(
        p,
        (&glyphs::POWER, 150.0, 0.15),
        "Keep the hub running",
        if s.launch_agent {
            "Starts at login, restarts if it stops"
        } else {
            "Off: agents start it on demand"
        },
        keep,
    ));
    #[cfg(target_os = "macos")]
    if let Some(on) = s.login {
        let trailing = if busy(Job::Login) {
            spinner(p, 16.0)
        } else {
            switch(p, on).label("Open at login").on_press(move |s: &mut Panel| {
                if on {
                    act(s, Job::Login, || login_item::set(false))
                } else {
                    act(s, Job::Login, || login_item::set(true))
                }
            })
        };
        rows.push(setup_row(
            p,
            (&glyphs::LOGIN, 210.0, 0.03),
            "Open at login",
            "Keeps this menu bar icon around",
            trailing,
        ));
    }
    group(p, rows, 49.0)
}

fn setup_section(p: Palette, s: &Panel) -> El {
    let steps = s.setup_steps();
    let (done, total) = (steps.iter().filter(|d| **d).count(), steps.len());
    let complete = done == total;
    let open = !complete || s.setup_open;
    let progress = if complete {
        row()
            .key("setup-toggle")
            .h(20.0)
            .px(6.0)
            .gap(4.0)
            .radius(6.0)
            .center_y()
            .hover(p.ink.alpha(0.06))
            .role("button")
            .expanded(open)
            .label(if open { "Hide setup" } else { "Show setup" })
            .child(icon(&glyphs::CHECK, 13.0).color(p.green))
            .child(text("All set").font(font(11.5, 600.0)).color(p.secondary))
            .child(
                icon(&glyphs::CHEVRON, 12.0)
                    .color(p.tertiary)
                    .icon_rotation(if open { 90.0 } else { 0.0 }),
            )
            .on_press(|s: &mut Panel| s.setup_open = !s.setup_open)
    } else {
        text(format!("{done} of {total} done"))
            .font(font(11.5, 550.0).features("tnum"))
            .color(p.tertiary)
    };
    let mut out = col()
        .key("setup")
        .w_full()
        .gap(7.0)
        .child(section(p, "Setup", progress));
    if open {
        out = out.child(
            el().key("setup-list")
                .w_full()
                .transition(Transition::opacity().combined(Transition::scale(0.98)))
                .child(setup_list(p, s)),
        );
    }
    out
}

// MARK: chrome

fn header(p: Palette, s: &Panel) -> El {
    let mark = row()
        .size(36.0, 36.0)
        .radius(9.5)
        .continuous_corners()
        .center()
        .linear_gradient(
            160.0,
            [
                (0.0, oklch(0.46, 0.09, 275.0)),
                (1.0, oklch(0.26, 0.07, 285.0)),
            ],
        )
        .border(0.5, Color::WHITE.alpha(0.14))
        .box_shadow(Shadow::core_animation(0.0, 1.0, 3.0, Color::BLACK.alpha(0.22)))
        .child(icon(&glyphs::HUB, 24.0).color(Color::WHITE.alpha(0.94)))
        .a11y_hidden();
    let running = s.hub.running;
    let headline = if !running {
        "Hub is off".to_string()
    } else {
        let up = s.hub.running_servers() as u64;
        let rss: u64 = s
            .hub
            .servers
            .iter()
            .filter(|r| r.pid.is_some())
            .filter_map(|r| r.rss_kib)
            .sum();
        let sessions = plural(s.hub.sessions, "session", "sessions");
        if up == 0 {
            format!("{sessions} · no servers running")
        } else {
            format!(
                "{} ({}) shared by {sessions}",
                plural(up, "server", "servers"),
                memory(rss)
            )
        }
    };
    let pill = {
        let (color, label) = if running {
            (p.green, "Live")
        } else {
            (p.secondary, "Off")
        };
        row()
            .key("pill")
            .h(22.0)
            .pl(5.0)
            .px(9.0)
            .gap(4.0)
            .radius(11.0)
            .center_y()
            .fill(color.alpha(if running { 0.14 } else { 0.1 }))
            .label(if running { "Hub running" } else { "Hub stopped" })
            .child(live_dot(color, running))
            .child(text(label).font(font(11.5, 650.0)).color(color))
    };
    row()
        .w_full()
        .gap(11.0)
        .center_y()
        .child(mark)
        .child(
            col()
                .grow(1.0)
                .shrink()
                .gap(1.0)
                .child(
                    text("mcp-hub")
                        .font(font(15.0, 680.0))
                        .color(p.text)
                        .role("heading")
                        .level(1),
                )
                .child(text(headline).font(font(12.0, 450.0).features("tnum")).color(p.secondary).truncate()),
        )
        .child(pill)
}

fn hub_off(p: Palette, s: &Panel) -> El {
    let action = if s.busy == Some(Job::StartHub) {
        spinner(p, 18.0)
    } else if s.binary {
        row()
            .key("start")
            .h(28.0)
            .px(14.0)
            .gap(6.0)
            .radius(14.0)
            .center()
            .fill(p.accent)
            .hover(Color::WHITE.alpha(0.14))
            .press(Color::BLACK.alpha(0.1))
            .press_scale(0.97)
            .role("button")
            .label("Start Hub")
            .child(icon(&glyphs::PLAY, 12.0).color(Color::WHITE))
            .child(text("Start Hub").font(font(12.5, 620.0)).color(Color::WHITE))
            .on_press(|s: &mut Panel| act(s, Job::StartHub, setup::start_hub))
    } else {
        text("Can't find the mcp-hub binary").font(font(12.0, 500.0)).color(p.red)
    };
    row()
        .key("hub-off")
        .w_full()
        .padding(14.0)
        .gap(12.0)
        .center_y()
        .radius(12.0)
        .continuous_corners()
        .fill(p.group)
        .border(0.5, p.hairline)
        .transition(Transition::opacity().combined(Transition::scale(0.98)))
        .child(
            col()
                .grow(1.0)
                .shrink()
                .gap(2.0)
                .child(text("The hub isn't running").font(font(13.0, 600.0)).color(p.text))
                .child(
                    text("Agents start it on demand. Start it now to see your servers live.")
                        .w_full()
                        .wrap()
                        .font(font(11.5, 450.0).lh(14.5))
                        .color(p.secondary),
                ),
        )
        .child(action)
}

fn toast_view(p: Palette, t: &Toast) -> El {
    let (glyph, color) = if t.failed {
        (&glyphs::ALERT, p.red)
    } else {
        (&glyphs::CHECK, p.green)
    };
    row()
        .key(format!("toast-{}", t.seq))
        .w_full()
        .px(12.0)
        .py(8.0)
        .gap(8.0)
        .center_y()
        .radius(10.0)
        .continuous_corners()
        .fill(color.alpha(if p.dark { 0.16 } else { 0.11 }))
        .transition(
            Transition::opacity()
                .combined(Transition::scale(0.96))
                .combined(Transition::blur(2.0)),
        )
        .role("status")
        .child(
            row()
                .size(18.0, 18.0)
                .radius(9.0)
                .center()
                .fill(color)
                .child(icon(glyph, 13.0).color(Color::WHITE)),
        )
        .child(
            text(t.text.clone())
                .grow(1.0)
                .shrink()
                .wrap()
                .font(font(12.0, 520.0).lh(15.0))
                .color(p.text),
        )
}

fn footer(p: Palette, s: &Panel) -> El {
    let link = |label: &'static str, glyph: &'static Icon| {
        row()
            .key(format!("footer-{label}"))
            .h(22.0)
            .px(7.0)
            .gap(4.0)
            .radius(6.0)
            .center_y()
            .hover(p.ink.alpha(0.06))
            .press(p.ink.alpha(0.1))
            .role("button")
            .label(label)
            .child(icon(glyph, 13.0).color(p.secondary))
            .child(text(label).font(font(12.0, 520.0)).color(p.secondary))
    };
    let version = if s.hub.running && !s.hub.version.is_empty() {
        format!("{} · pid {}", s.hub.version, s.hub.pid)
    } else {
        format!("mcp-hub {}", mcp_hub::VERSION)
    };
    row()
        .w_full()
        .px(12.0)
        .py(8.0)
        .gap(2.0)
        .center_y()
        .child(
            text(version)
                .font(font(11.0, 450.0).features("tnum"))
                .color(p.tertiary)
                .truncate(),
        )
        .child(spacer())
        .child(
            link("servers.json", &glyphs::BRACES)
                .help("Open the registry in your text editor")
                .on_press_tx(|s: &mut Panel, tx| match setup::open_registry() {
                    Ok(_) => tx.close_window(),
                    Err(e) => toast(s, tx, e, true),
                }),
        )
        .child(link("Hub Log", &glyphs::DOC).on_press_tx(|s: &mut Panel, tx| {
            match setup::open_hub_log() {
                Ok(_) => tx.close_window(),
                Err(e) => toast(s, tx, e, true),
            }
        }))
        .child(
            row()
                .key("footer-quit")
                .h(22.0)
                .px(7.0)
                .radius(6.0)
                .center_y()
                .hover(p.ink.alpha(0.06))
                .press(p.ink.alpha(0.1))
                .role("button")
                .label("Quit mcp-hub")
                .help("Quit the menu bar app. The hub and its servers keep running.")
                .child(text("Quit").font(font(12.0, 520.0)).color(p.secondary))
                .on_press(|_: &mut Panel| std::process::exit(0)),
        )
}

fn view(s: &Panel, cx: &mut Cx<Panel>) -> El {
    let p = palette(cx.system_dark());
    let mut body = col()
        .w_full()
        .px(14.0)
        .pt(14.0)
        .pb(12.0)
        .gap(14.0)
        .child(header(p, s));
    if !s.hub.running {
        body = body.child(hub_off(p, s));
    }
    body = body
        .child(servers_section(p, s))
        .child(skills_section(p, s))
        .child(setup_section(p, s));
    if let Some(t) = s.toast.as_ref().filter(|t| t.until > Instant::now()) {
        body = body.child(toast_view(p, t));
    }

    // sRGB hex: Rune's Color is linear, so hand-written values come out
    // far lighter than they read.
    let hex = |h: &str| rune::color::hex(h).unwrap_or(Color::BLACK);
    let frost = if p.dark {
        hex("#1c1c1e").alpha(0.55)
    } else {
        hex("#f7f7f9").alpha(0.5)
    };
    let ground = hex(if p.dark { "#1e1e1e" } else { "#f6f6f6" });
    col()
        .key("root")
        .on_key(keys)
        .w_full()
        .radius(18.0)
        .continuous_corners()
        .system_material(SystemMaterial::Glass)
        .fill(ground)
        .child(
            col()
                .w_full()
                .radius(18.0)
                .continuous_corners()
                .clip_rounded(18.0)
                .fill(frost)
                .border(0.5, p.ink.alpha(if p.dark { 0.14 } else { 0.1 }))
                .animate_layout()
                .child(body)
                .child(el().h(0.5).w_full().fill(p.hairline))
                .child(footer(p, s)),
        )
}

/// ⌘W closes the panel.
fn keys(_: &mut Panel, ev: &rune::KeyEvent, tx: &mut Tx) -> bool {
    if ev.mods.cmd && ev.key == rune::Key::Text("w".into()) {
        tx.close_window();
        return true;
    }
    false
}

/// Hang the panel from the menu bar, centered under the icon when we know
/// where it is, and never closer than 8 points to either edge of the screen.
fn place(me: &AppHandle<Panel>, display: DisplayTarget, anchor: Option<(f32, f32)>) {
    let inset = anchor.map_or(10.0, |(from_right, screen)| {
        (from_right - WIDTH / 2.0).min(screen - WIDTH - 8.0).max(8.0)
    });
    me.place(
        display,
        OverlayPlacement::Edge {
            edge: ScreenEdge::Top,
            margin: 6.0,
            align: Align::End,
            inset,
        },
    );
}

fn panel_app() -> (App<Panel>, AppHandle<Panel>) {
    let app = App::new(AppSpec::new("mcp-hub", (WIDTH, 480.0), || unreachable!(), view))
        .fit_content_height()
        .windowless()
        .keep_running();
    let me = app.handle();
    let init_handle = me.clone();
    let app = app
        .init(move || {
            let mut s = Panel {
                me: init_handle,
                hub: watch::HubStatus::default(),
                reg: setup::Registry::default(),
                launch_agent: false,
                login: None,
                claude_code: false,
                claude: None,
                binary: false,
                toast: None,
                toast_seq: 0,
                busy: None,
                adding: false,
                name_edit: TextEdit::new(""),
                command_edit: TextEdit::new(""),
                adding_skills: false,
                skills_edit: TextEdit::new(""),
                removing: None,
                setup_open: false,
            };
            refresh_local(&mut s);
            s
        })
        .on_focus(|s, focused, tx| {
            if focused {
                refresh_local(s);
            } else {
                // The panel is transient, as a menu is.
                s.removing = None;
                tx.close_window();
            }
        });
    (app, me)
}

fn main() {
    let (app, me) = panel_app();

    let watched = me.clone();
    watch::run(move |status| {
        #[cfg(target_os = "macos")]
        status_item::set_state(status.running, status.running_servers(), status.sessions as usize);
        watched.update(move |s, _| {
            s.hub = status;
            // The hub reports what it read from servers.json; read it too,
            // so the list matches.
            s.reg = setup::load_registry();
        });
    });

    let checked = me.clone();
    thread::spawn(move || {
        let configured = setup::claude_configured();
        checked.update(move |s, _| s.claude = Some(configured));
    });

    #[cfg(target_os = "macos")]
    {
        let me = me.clone();
        status_item::install(move |anchor: Option<status_item::Anchor>, focus: bool| {
            if !focus {
                // The icon just appeared; the panel opens only when clicked.
                return;
            }
            if me.is_visible() {
                me.hide();
                return;
            }
            let anchor = anchor.map(|a| (a.from_right, a.screen_width));
            place(&me, DisplayTarget::UnderPointer, anchor);
            me.show();
            me.focus();
        });
    }

    // Rune's own arguments (--tree, --snap, --script) run the panel headless.
    rune::run_windows_with_args(
        rune::RunOptions { accessory: true },
        std::env::args().skip(1),
        move |_| {
            let windows: Vec<rune::AnyWindowSpec> = vec![
                WindowSpec::from_app("panel", app)
                    .configured_options(
                        WindowOptions::launcher_panel()
                            .macos(|native| native.corner_radius(18.0).shadow(true)),
                    )
                    .into(),
            ];
            windows
        },
    );
}
