package main

import (
	"os"
	"strings"
)

// unmountArgv releases a FUSE mount as the user who made it.
var unmountArgv = []string{"fusermount", "-u"}

// isMounted answers from /proc/mounts rather than from a command's exit code.
// Both verbs care about the same thing — is this path a mount right now — and
// asking the kernel is more honest than inferring it from fusermount's opinion.
func isMounted(path string) bool {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	// /proc/mounts escapes spaces as \040; compare against the same encoding.
	want := strings.ReplaceAll(path, " ", `\040`)
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[1] == want {
			return true
		}
	}
	return false
}
