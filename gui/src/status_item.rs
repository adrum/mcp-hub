//! The macOS menu bar icon. Rune draws the panel; the status item itself is
//! AppKit's, so it's a few lines of objc2. The icon fills in while servers
//! run (see `menu_icon`), and its tooltip says how many, and how many agent
//! sessions are connected.

use std::cell::RefCell;
use std::sync::OnceLock;

use objc2::rc::Retained;
use objc2::runtime::{AnyObject, NSObject};
use objc2::{MainThreadMarker, MainThreadOnly, define_class, msg_send, sel};
use objc2_app_kit::{NSApplication, NSApplicationActivationPolicy, NSImage, NSStatusBar, NSStatusItem, NSVariableStatusItemLength};
use objc2_foundation::{NSData, NSSize, NSString};

use crate::menu_icon::{self, State};

/// Called with whether the icon was clicked (false when it first appears).
type OnShow = Box<dyn Fn(bool) + Send + Sync>;
static ON_CLICK: OnceLock<OnShow> = OnceLock::new();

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
                f(true);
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
            "MCP Hub: {} running, {}",
            plural(servers, "server"),
            plural(sessions, "session")
        )
    } else {
        "MCP Hub: hub off".to_string()
    };
    let data = NSData::with_bytes(&menu_icon::pdf(state));
    match NSImage::initWithData(mtm.alloc(), &data) {
        Some(image) => {
            image.setSize(NSSize::new(menu_icon::SIZE, menu_icon::SIZE));
            image.setTemplate(true);
            image.setAccessibilityDescription(Some(&NSString::from_str(&tip)));
            button.setImage(Some(&image));
        }
        None => button.setTitle(&NSString::from_str("MCP Hub")),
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

/// Put the icon in the menu bar once the app's run loop is going. `on_show`
/// runs on the main thread when it's clicked (true), and once when the icon
/// first appears (false).
pub fn install(on_show: impl Fn(bool) + Send + Sync + 'static) {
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
            f(false);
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

/// Where the app shows itself: the menu bar icon, the Dock, or both. Hiding
/// the Dock icon makes it an accessory app (no main menu either), so the
/// app is brought forward again to keep its open windows in front.
pub fn set_presence(menu_bar: bool, dock: bool) {
    dispatch2::DispatchQueue::main().exec_async(move || {
        let Some(mtm) = MainThreadMarker::new() else {
            return;
        };
        ITEM.with(|slot| {
            if let Some(item) = slot.borrow().as_ref() {
                item.setVisible(menu_bar);
            }
        });
        let app = NSApplication::sharedApplication(mtm);
        let policy = if dock { NSApplicationActivationPolicy::Regular } else { NSApplicationActivationPolicy::Accessory };
        if app.activationPolicy() != policy {
            app.setActivationPolicy(policy);
            #[allow(deprecated)]
            app.activateIgnoringOtherApps(true);
        }
    });
}
