//go:build !windows

package cli

import (
	"os"
	"syscall"
)

// execAgent becomes the agent, so it has the terminal to itself.
func execAgent(bin string, argv []string) error {
	return syscall.Exec(bin, argv, os.Environ())
}
