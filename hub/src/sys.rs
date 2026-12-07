//! The few libc calls we need, declared directly to avoid a dependency.

use std::io;
use std::sync::atomic::{AtomicBool, Ordering};

unsafe extern "C" {
    fn getuid() -> u32;
    fn getppid() -> i32;
    fn kill(pid: i32, sig: i32) -> i32;
    fn setsid() -> i32;
    fn signal(sig: i32, handler: usize) -> usize;
}

const ESRCH: i32 = 3;
pub const SIGINT: i32 = 2;
pub const SIGKILL: i32 = 9;
pub const SIGTERM: i32 = 15;

/// Numeric user id of this process.
pub fn uid() -> u32 {
    // SAFETY: getuid has no preconditions and cannot fail.
    unsafe { getuid() }
}

/// Pid of this process's parent (the agent, for the shim).
pub fn parent_pid() -> u32 {
    // SAFETY: getppid has no preconditions and cannot fail.
    unsafe { getppid() as u32 }
}

/// True when a process with this pid exists (even if owned by someone else).
pub fn pid_alive(pid: u32) -> bool {
    let Ok(pid) = i32::try_from(pid) else {
        return false;
    };
    if pid <= 0 {
        return false;
    }
    // SAFETY: signal 0 only checks for existence and permission.
    if unsafe { kill(pid, 0) } == 0 {
        return true;
    }
    io::Error::last_os_error().raw_os_error() != Some(ESRCH)
}

/// Send `sig` to a process.
pub fn signal_pid(pid: u32, sig: i32) -> bool {
    let Ok(pid) = i32::try_from(pid) else {
        return false;
    };
    if pid <= 0 {
        return false;
    }
    // SAFETY: kill has no memory-safety preconditions.
    unsafe { kill(pid, sig) == 0 }
}

/// Send `sig` to every process in the group led by `pid` (a child spawned
/// with `process_group(0)`), so wrappers like `npx` or `uv run` take their
/// own children down with them.
pub fn signal_group(pid: u32, sig: i32) -> bool {
    let Ok(pid) = i32::try_from(pid) else {
        return false;
    };
    if pid <= 0 {
        return false;
    }
    // SAFETY: kill has no memory-safety preconditions.
    unsafe { kill(-pid, sig) == 0 }
}

/// Start a new session so a spawned child outlives us and gets no signals
/// meant for our process group. Call only between fork and exec.
pub fn detach_session() -> io::Result<()> {
    // SAFETY: setsid is async-signal-safe and valid in a forked child.
    if unsafe { setsid() } == -1 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

static TERMINATE: AtomicBool = AtomicBool::new(false);

extern "C" fn on_terminate(_sig: i32) {
    // Only an atomic store: async-signal-safe.
    TERMINATE.store(true, Ordering::SeqCst);
}

/// Turn SIGTERM and SIGINT into a flag the daemon polls (see `terminating`),
/// so it can stop its children before it exits.
pub fn trap_termination() {
    let handler = on_terminate as extern "C" fn(i32) as usize;
    // SAFETY: the handler only stores to an atomic.
    unsafe {
        signal(SIGTERM, handler);
        signal(SIGINT, handler);
    }
}

/// True once SIGTERM or SIGINT arrived (after `trap_termination`).
pub fn terminating() -> bool {
    TERMINATE.load(Ordering::SeqCst)
}

/// Resident memory in KiB of each process group in `leaders`, summed over
/// the group (a wrapper and what it started), from one `ps` call.
pub fn group_rss_kib(leaders: &[u32]) -> std::collections::HashMap<u32, u64> {
    let mut out = std::collections::HashMap::new();
    if leaders.is_empty() {
        return out;
    }
    let Ok(output) = std::process::Command::new("/bin/ps")
        .args(["-A", "-o", "pgid=,rss="])
        .stderr(std::process::Stdio::null())
        .output()
    else {
        return out;
    };
    let text = String::from_utf8_lossy(&output.stdout);
    for line in text.lines() {
        let mut it = line.split_whitespace();
        let (Some(pgid), Some(rss)) = (it.next(), it.next()) else {
            continue;
        };
        let (Ok(pgid), Ok(rss)) = (pgid.parse::<u32>(), rss.parse::<u64>()) else {
            continue;
        };
        if leaders.contains(&pgid) {
            *out.entry(pgid).or_insert(0) += rss;
        }
    }
    out
}
