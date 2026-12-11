//go:build !windows

package daemon

import (
	"fmt"
	"os"
	"syscall"
)

// checkPrivate: the socket's folder is the user's and nobody else's.
func checkPrivate(dir string, fi os.FileInfo) error {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is owned by uid %d, not %d; refusing to use it", dir, st.Uid, os.Getuid())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s has mode %o; it must not be group or world accessible (chmod 700 it)", dir, fi.Mode().Perm())
	}
	return nil
}

// socketInode identifies the socket file, so a hub notices another one
// replacing it.
func socketInode(path string) uint64 {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}
