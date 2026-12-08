//! The menu bar icon: the app's mark (a hub with three servers on its spokes)
//! as an 18-point vector PDF, which AppKit draws as a template image tinted
//! for the menu bar. It shows the hub's state.

/// What the icon shows.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum State {
    /// The hub isn't running: everything hollow.
    Off,
    /// The hub runs, no server is up: a solid hub, hollow servers.
    Idle,
    /// Servers are running: everything solid.
    Active,
}

pub const SIZE: f64 = 18.0;

/// A circle as four Bézier quarters, in PDF path operators.
fn circle(cx: f64, cy: f64, r: f64) -> String {
    let k = 0.552_284_75 * r;
    format!(
        "{x0:.3} {cy:.3} m \
         {x0:.3} {a:.3} {b:.3} {y1:.3} {cx:.3} {y1:.3} c \
         {c:.3} {y1:.3} {x1:.3} {a:.3} {x1:.3} {cy:.3} c \
         {x1:.3} {d:.3} {c:.3} {y0:.3} {cx:.3} {y0:.3} c \
         {b:.3} {y0:.3} {x0:.3} {d:.3} {x0:.3} {cy:.3} c h ",
        x0 = cx - r,
        x1 = cx + r,
        y0 = cy - r,
        y1 = cy + r,
        a = cy + k,
        b = cx - k,
        c = cx + k,
        d = cy - k,
    )
}

/// The drawing, in PDF operators on an 18 × 18 point page (origin bottom left).
fn content(state: State) -> String {
    let c = SIZE / 2.0;
    let (hub_r, node_r, reach) = (2.5, 1.9, 6.4);
    let nodes: Vec<(f64, f64)> = [90.0f64, 210.0, 330.0]
        .iter()
        .map(|deg| {
            let a = deg.to_radians();
            (c + reach * a.cos(), c + reach * a.sin())
        })
        .collect();
    let mut s = String::from("0 0 0 rg 0 0 0 RG 1 J 1 j 1.4 w ");
    // Spokes, from the hub's edge to each server's.
    for &(x, y) in &nodes {
        let (dx, dy) = ((x - c) / reach, (y - c) / reach);
        s.push_str(&format!(
            "{:.3} {:.3} m {:.3} {:.3} l S ",
            c + dx * (hub_r + 0.6),
            c + dy * (hub_r + 0.6),
            x - dx * (node_r + 0.6),
            y - dy * (node_r + 0.6),
        ));
    }
    let hub = circle(c, c, hub_r);
    let servers: String = nodes.iter().map(|&(x, y)| circle(x, y, node_r)).collect();
    match state {
        State::Off => s.push_str(&format!("1.3 w {hub}S {servers}S ")),
        State::Idle => s.push_str(&format!("{hub}f 1.3 w {servers}S ")),
        State::Active => s.push_str(&format!("{hub}{servers}f ")),
    }
    s
}

/// A one-page PDF of the icon.
pub fn pdf(state: State) -> Vec<u8> {
    let stream = content(state);
    let objects = [
        "<< /Type /Catalog /Pages 2 0 R >>".to_string(),
        "<< /Type /Pages /Kids [3 0 R] /Count 1 >>".to_string(),
        format!("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 {SIZE} {SIZE}] /Contents 4 0 R >>"),
        format!("<< /Length {} >>\nstream\n{stream}\nendstream", stream.len() + 1),
    ];
    let mut out = String::from("%PDF-1.4\n");
    let mut offsets = Vec::new();
    for (i, body) in objects.iter().enumerate() {
        offsets.push(out.len());
        out.push_str(&format!("{} 0 obj\n{body}\nendobj\n", i + 1));
    }
    let xref = out.len();
    out.push_str(&format!("xref\n0 {}\n0000000000 65535 f \n", objects.len() + 1));
    for o in offsets {
        out.push_str(&format!("{o:010} 00000 n \n"));
    }
    out.push_str(&format!(
        "trailer\n<< /Size {} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n",
        objects.len() + 1
    ));
    out.into_bytes()
}
