//! Open the mcp-hub menu bar app at login, through `SMAppService.mainApp`: the system's login
//! items, listed in System Settings › General › Login Items, with no helper
//! or LaunchAgent of the app's own.

use objc2::msg_send;
use objc2::rc::Retained;
use objc2::runtime::{AnyClass, AnyObject};
use objc2_foundation::NSError;

#[link(name = "ServiceManagement", kind = "framework")]
unsafe extern "C" {}

/// Where the login item stands (`SMAppService.Status`).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Status {
    Off,
    On,
    /// Registered, but waiting for the user to allow it in System Settings.
    NeedsApproval,
    /// macOS can't find the app: it isn't a bundle, or isn't where it was.
    Unavailable,
}

fn service() -> Option<Retained<AnyObject>> {
    let class = AnyClass::get(c"SMAppService")?;
    unsafe { msg_send![class, mainAppService] }
}

pub fn status() -> Status {
    let Some(service) = service() else {
        return Status::Unavailable;
    };
    let status: isize = unsafe { msg_send![&*service, status] };
    match status {
        0 => Status::Off,
        1 => Status::On,
        2 => Status::NeedsApproval,
        // notFound (3) is what a freshly installed app gets until it first
        // registers: treat it as off, and let register() say if it can't.
        3 => Status::Off,
        _ => Status::Unavailable,
    }
}

/// Turn opening at login on or off.
pub fn set(on: bool) -> Result<String, String> {
    let service = service().ok_or("Login items need macOS 13 or later")?;
    let result: Result<(), Retained<NSError>> = unsafe {
        if on {
            msg_send![&*service, registerAndReturnError: _]
        } else {
            msg_send![&*service, unregisterAndReturnError: _]
        }
    };
    result.map_err(|e| e.localizedDescription().to_string())?;
    Ok(match (on, status()) {
        (true, Status::NeedsApproval) => "Allow MCP Hub in System Settings to finish".into(),
        (true, _) => "MCP Hub opens at login".into(),
        (false, _) => "MCP Hub no longer opens at login".into(),
    })
}
