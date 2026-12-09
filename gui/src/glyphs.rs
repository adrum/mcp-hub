//! The panel's glyphs, drawn on a 24-point grid with SF Symbols' proportions:
//! rounded 1.7-point strokes tinted by `.color()`.

use rune::Icon;

macro_rules! stroke {
    () => {
        r#" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round""#
    };
}

macro_rules! glyph {
    ($name:ident, $id:literal, $($part:expr),+ $(,)?) => {
        pub static $name: Icon = Icon { name: concat!("mcp-hub-", $id), view: 24.0, body: concat!($($part),+) };
    };
}

// The app's mark: one hub with three servers on its spokes.
glyph!(
    HUB,
    "hub",
    r#"<path d="M12 9.2V6.6M9.6 13.4l-2.3 1.3M14.4 13.4l2.3 1.3" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/><circle cx="12" cy="12" r="3" fill="currentColor"/><circle cx="12" cy="4.4" r="2.2""#,
    stroke!(),
    r#"/><circle cx="5.4" cy="15.8" r="2.2""#,
    stroke!(),
    r#"/><circle cx="18.6" cy="15.8" r="2.2""#,
    stroke!(),
    "/>",
);

// Rows.
glyph!(
    SERVER,
    "server",
    r#"<rect x="4" y="4.4" width="16" height="6.4" rx="1.8""#,
    stroke!(),
    r#"/><rect x="4" y="13.2" width="16" height="6.4" rx="1.8""#,
    stroke!(),
    r#"/><circle cx="7.6" cy="7.6" r="1" fill="currentColor"/><circle cx="7.6" cy="16.4" r="1" fill="currentColor"/>"#,
);
glyph!(
    FOLDER,
    "folder",
    r#"<path d="M3.8 7.2c0-1 .8-1.8 1.8-1.8h3.6l2 2.2h7.2c1 0 1.8.8 1.8 1.8v7.8c0 1-.8 1.8-1.8 1.8H5.6c-1 0-1.8-.8-1.8-1.8Z""#,
    stroke!(),
    "/>",
);

glyph!(
    BOOK,
    "book",
    r#"<path d="M5.2 5.6c0-.9.7-1.6 1.6-1.6h11.8v12.8H6.8c-.9 0-1.6.7-1.6 1.6V5.6ZM5.2 18.4c0 .9.7 1.6 1.6 1.6h11.8""#,
    stroke!(),
    "/>",
);
glyph!(
    GEAR,
    "gear",
    r#"<path d="M18.24 9.85 20.38 10.07 20.38 13.93 18.24 14.15 17.93 14.89 19.29 16.56 16.56 19.29 14.89 17.93 14.15 18.24 13.93 20.38 10.07 20.38 9.85 18.24 9.11 17.93 7.44 19.29 4.71 16.56 6.07 14.89 5.76 14.15 3.62 13.93 3.62 10.07 5.76 9.85 6.07 9.11 4.71 7.44 7.44 4.71 9.11 6.07 9.85 5.76 10.07 3.62 13.93 3.62 14.15 5.76 14.89 6.07 16.56 4.71 19.29 7.44 17.93 9.11Z""#,
    stroke!(),
    r#"/><circle cx="12" cy="12" r="2.8""#,
    stroke!(),
    "/>",
);

glyph!(
    SHIELD,
    "shield",
    r#"<path d="M12 3.6 5.2 6.2v5.2c0 4.2 2.9 7.6 6.8 9 3.9-1.4 6.8-4.8 6.8-9V6.2Z""#,
    stroke!(),
    r#"/><path d="m9.2 12 2 2 3.8-4""#,
    stroke!(),
    "/>",
);

// Setup.
glyph!(
    TERMINAL,
    "terminal",
    r#"<rect x="3.4" y="4.8" width="17.2" height="14.4" rx="2.2""#,
    stroke!(),
    r#"/><path d="M7.4 9.8 10 12l-2.6 2.2M12.4 14.6h4.2""#,
    stroke!(),
    "/>",
);
glyph!(
    IMPORT,
    "import",
    r#"<path d="M12 4v10.4M7.8 10.4 12 14.6l4.2-4.2M4.8 16.4v1.8c0 1 .8 1.8 1.8 1.8h10.8c1 0 1.8-.8 1.8-1.8v-1.8""#,
    stroke!(),
    "/>",
);
glyph!(
    POWER,
    "power",
    r#"<path d="M12 3.8v7.4M7.3 6.8a7 7 0 1 0 9.4 0""#,
    stroke!(),
    "/>",
);
glyph!(
    LOGIN,
    "login",
    r#"<rect x="3.6" y="4.6" width="16.8" height="12" rx="2""#,
    stroke!(),
    r#"/><path d="M9 20h6M12 16.6V20""#,
    stroke!(),
    "/>",
);

// Controls and states.
glyph!(
    CHECK,
    "check",
    r#"<path d="M6.6 12.6 10.2 16 17.4 8.4" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"/>"#,
);
glyph!(
    ALERT,
    "alert",
    r#"<path d="M12 7.6v5.2" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round"/><circle cx="12" cy="16.6" r="1.3" fill="currentColor"/>"#,
);
glyph!(
    TRASH,
    "trash",
    r#"<path d="M4.8 7h14.4M9.6 7V5.2c0-.6.4-1 1-1h2.8c.6 0 1 .4 1 1V7M6.8 7l.8 11.4c.1 1 .9 1.6 1.8 1.6h5.2c.9 0 1.7-.6 1.8-1.6L17.2 7M10.2 10.6v5.8M13.8 10.6v5.8""#,
    stroke!(),
    "/>",
);
glyph!(
    SPINNER,
    "spinner",
    r#"<path d="M12 4a8 8 0 0 1 8 8" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round"/>"#,
);
glyph!(
    DOC,
    "doc",
    r#"<path d="M6.8 3.6h7l4.4 4.4v12.4H6.8ZM13.6 3.6V8h4.4M9.4 12.4h6M9.4 15.8h6""#,
    stroke!(),
    "/>",
);
glyph!(
    BRACES,
    "braces",
    r#"<path d="M9 4.4c-1.9 0-2.6 1-2.6 2.6v2c0 1.5-.7 2.5-2 3 1.3.5 2 1.5 2 3v2c0 1.6.7 2.6 2.6 2.6M15 4.4c1.9 0 2.6 1 2.6 2.6v2c0 1.5.7 2.5 2 3-1.3.5-2 1.5-2 3v2c0 1.6-.7 2.6-2.6 2.6""#,
    stroke!(),
    "/>",
);
