//! The macOS menu bar icon. Rune draws the panel; the status item itself is
//! AppKit's, so it's a few lines of objc2. The icon fills in while servers
//! run (see `menu_icon`), and its tooltip says how many, and how many agent
//! sessions are connected.

use std::cell::RefCell;
use std::sync::OnceLock;

use objc2::rc::Retained;
use objc2::runtime::{AnyObject, NSObject};
use objc2::{MainThreadMarker, MainThreadOnly, define_class, msg_send, sel};
use objc2_app_kit::{NSImage, NSStatusBar, NSStatusItem, NSVariableStatusItemLength};
use objc2_foundation::{NSData, NSSize, NSString};

use crate::menu_icon::{self, State};

/// Called with where the icon is (see `Anchor`) and whether to take focus.
type OnShow = Box<dyn Fn(Option<Anchor>, bool) + Send + Sync>;
static ON_CLICK: OnceLock<OnShow> = OnceLock::new();

/// Where the icon sits on its screen, in points.
#[derive(Clone, Copy, Debug)]
pub struct Anchor {
    /// From the icon's center to the screen's right edge.
    pub from_right: f32,
    /// The width of the icon's screen.
    pub screen_width: f32,
}

thread_local! {
    /// The item, on the main thread, for the app's life.
    static ITEM: RefCell<Option<Retained<NSStatusItem>>> = const { RefCell::new(None) };
}

define_class!(
    #[unsafe(super(NSObject))]
    #[thread_kind = MainThreadOnly]
    #[name = "McpHubStatusTarget"]
    struct StatusTarget;

    impl StatusTarget {
        #[unsafe(method(clicked:))]
        fn clicked(&self, _sender: Option<&AnyObject>) {
            if let Some(f) = ON_CLICK.get() {
                f(anchor(self.mtm()), true);
            }
        }
    }
);

impl StatusTarget {
    fn new(mtm: MainThreadMarker) -> Retained<Self> {
        unsafe { msg_send![Self::alloc(mtm), init] }
    }
}

fn apply(item: &NSStatusItem, mtm: MainThreadMarker, running: bool, servers: usize, sessions: usize) {
    let Some(button) = item.button(mtm) else {
        return;
    };
    let state = match (running, servers) {
        (false, _) => State::Off,
        (true, 0) => State::Idle,
        (true, _) => State::Active,
    };
    let tip = if running {
        format!(
            "mcp-hub: {} running, {}",
            plural(servers, "server"),
            plural(sessions, "session")
        )
    } else {
        "mcp-hub: hub off".to_string()
    };
    let data = NSData::with_bytes(&menu_icon::pdf(state));
    match NSImage::initWithData(mtm.alloc(), &data) {
        Some(image) => {
            image.setSize(NSSize::new(menu_icon::SIZE, menu_icon::SIZE));
            image.setTemplate(true);
            image.setAccessibilityDescription(Some(&NSString::from_str(&tip)));
            button.setImage(Some(&image));
        }
        None => button.setTitle(&NSString::from_str("mcp-hub")),
    }
    button.setToolTip(Some(&NSString::from_str(&tip)));
}

fn plural(n: usize, what: &str) -> String {
    if n == 1 {
        format!("1 {what}")
    } else {
        format!("{n} {what}s")
    }
}

/// Where the icon is now: the menu bar can put it anywhere, and on any screen.
fn anchor(mtm: MainThreadMarker) -> Option<Anchor> {
    ITEM.with(|slot| {
        let slot = slot.borrow();
        let window = slot.as_ref()?.button(mtm)?.window()?;
        let icon = window.frame();
        let screen = window.screen()?.frame();
        // Right after the icon is created macOS hasn't placed it yet, and it
        // reads as sitting at the screen's left edge. Without a real position,
        // let the caller fall back to the right edge.
        if icon.size.width <= 0.0 || icon.origin.x <= screen.origin.x {
            return None;
        }
        let center = icon.origin.x + icon.size.width / 2.0;
        Some(Anchor {
            from_right: (screen.origin.x + screen.size.width - center) as f32,
            screen_width: screen.size.width as f32,
        })
    })
}

/// Put the icon in the menu bar once the app's run loop is going. `on_show`
/// runs on the main thread when it's clicked, and once without focus when
/// the icon first appears.
pub fn install(on_show: impl Fn(Option<Anchor>, bool) + Send + Sync + 'static) {
    let _ = ON_CLICK.set(Box::new(on_show));
    dispatch2::DispatchQueue::main().exec_async(|| {
        let Some(mtm) = MainThreadMarker::new() else {
            return;
        };
        let item = NSStatusBar::systemStatusBar().statusItemWithLength(NSVariableStatusItemLength);
        apply(&item, mtm, false, 0, 0);
        if let Some(button) = item.button(mtm) {
            let target = StatusTarget::new(mtm);
            unsafe {
                button.setTarget(Some(&target));
                button.setAction(Some(sel!(clicked:)));
            }
            // The button holds its target weakly; keep it for the app's life.
            std::mem::forget(target);
        }
        ITEM.with(|slot| *slot.borrow_mut() = Some(item));
        if let Some(f) = ON_CLICK.get() {
            f(anchor(mtm), false);
        }
    });
}

/// Show the hub's state on the icon: whether it runs, how many servers are
/// up and how many agent sessions are connected.
pub fn set_state(running: bool, servers: usize, sessions: usize) {
    dispatch2::DispatchQueue::main().exec_async(move || {
        let Some(mtm) = MainThreadMarker::new() else {
            return;
        };
        ITEM.with(|slot| {
            if let Some(item) = slot.borrow().as_ref() {
                apply(item, mtm, running, servers, sessions);
            }
        });
    });
}
