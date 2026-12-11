//go:build windows

package daemon

import (
	"os"
	"syscall"
)

// checkPrivate: Windows keeps a user's profile folders private through
// ACLs, which Unix permission bits don't describe; there's nothing more to
// check here.
func checkPrivate(dir string, fi os.FileInfo) error { return nil }

// socketInode identifies the socket file by its creation time, so a hub
// notices another one replacing it.
func socketInode(path string) uint64 {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		return uint64(d.CreationTime.HighDateTime)<<32 | uint64(d.CreationTime.LowDateTime)
	}
	return uint64(fi.ModTime().UnixNano())
}
