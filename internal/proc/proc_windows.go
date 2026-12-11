//go:build windows

package proc

import (
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

// On Windows there are no process groups to signal: a process tree is
// taken down with taskkill /T, and SIGTERM and SIGKILL both end it (a
// console program can't be asked to stop the way a Unix one can).

const stillActive = 259

// SignalGroup ends the process tree rooted at pid.
func SignalGroup(pid int, sig syscall.Signal) bool {
	if pid <= 0 {
		return false
	}
	return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run() == nil
}

// Alive is true when a process with this pid is running.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code == stillActive
}

// NewGroup gives cmd's process a process group of its own.
func NewGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// Detach starts cmd with no console, in a group of its own, so it outlives
// this process.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
}

// Signal ends one process.
func Signal(pid int, sig syscall.Signal) error {
	p, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(p)
	return windows.TerminateProcess(p, 1)
}

// GroupRSSKiB isn't measured on Windows yet.
func GroupRSSKiB(leaders []int) map[int]int64 { return map[int]int64{} }

// RSSKiB isn't measured on Windows yet.
func RSSKiB(pid int) int64 { return 0 }
