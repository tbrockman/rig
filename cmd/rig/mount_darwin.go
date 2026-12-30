package main

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// unmountArgv releases a mount as the user who made it.
var unmountArgv = []string{"umount"}

// isMounted asks the kernel for its mount table, for the reason the Linux
// one reads /proc/mounts. The kernel names real paths, and /tmp and /var are
// symlinks on macOS, so the path is resolved first where it can be.
func isMounted(path string) bool {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return false
	}
	// Room for a few mounted since the count.
	table := make([]unix.Statfs_t, n+8)
	if n, err = unix.Getfsstat(table, unix.MNT_NOWAIT); err != nil {
		return false
	}
	for _, m := range table[:n] {
		if unix.ByteSliceToString(m.Mntonname[:]) == path {
			return true
		}
	}
	return false
}
