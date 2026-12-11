//go:build !windows

package proc

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// SignalGroup sends sig to the process group led by pid.
func SignalGroup(pid int, sig syscall.Signal) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(-pid, sig) == nil
}

// Alive is true when a process with this pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// NewGroup makes cmd's process lead its own process group, so stopping it
// stops what it started (npx, uv run) too.
func NewGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Detach starts cmd in a session of its own, so it outlives this process.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// Signal sends sig to one process.
func Signal(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

// GroupRSSKiB is the resident memory of each process group in leaders,
// summed over the group (a wrapper and what it started), from one ps call.
func GroupRSSKiB(leaders []int) map[int]int64 {
	out := map[int]int64{}
	if len(leaders) == 0 {
		return out
	}
	want := map[int]bool{}
	for _, l := range leaders {
		want[l] = true
	}
	b, err := exec.Command("/bin/ps", "-A", "-o", "pgid=,rss=").Output()
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pgid, err1 := strconv.Atoi(f[0])
		rss, err2 := strconv.ParseInt(f[1], 10, 64)
		if err1 == nil && err2 == nil && want[pgid] {
			out[pgid] += rss
		}
	}
	return out
}

// RSSKiB is one process's resident memory.
func RSSKiB(pid int) int64 {
	b, err := exec.Command("/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}
