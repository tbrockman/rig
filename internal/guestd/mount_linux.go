package guestd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// mountVolume mounts a volume's disk at its target, giving it a filesystem
// first when it is blank. It reports whether it did. The disk is found by the
// serial the holder gave it, which udev links under /dev/disk/by-id.
func mountVolume(v Volume) (bool, error) {
	dev := filepath.Join("/dev/disk/by-id", "virtio-"+v.Serial)
	for i := 0; ; i++ {
		if _, err := os.Stat(dev); err == nil {
			break
		} else if i == 30 {
			return false, fmt.Errorf("no disk %s after 30s", dev)
		}
		time.Sleep(time.Second)
	}
	if mounted(v.Target) {
		return false, nil
	}
	formatted := false
	fsType, err := exec.Command("blkid", "-p", "-o", "value", "-s", "TYPE", dev).Output()
	if err != nil || strings.TrimSpace(string(fsType)) == "" {
		label := v.Name
		if len(label) > 16 {
			label = label[:16]
		}
		if out, err := exec.Command("mkfs.ext4", "-q", "-L", label, dev).CombinedOutput(); err != nil {
			return false, fmt.Errorf("mkfs.ext4: %v: %s", err, out)
		}
		formatted = true
	}
	if err := os.MkdirAll(v.Target, 0o755); err != nil {
		return formatted, err
	}
	if out, err := exec.Command("mount", dev, v.Target).CombinedOutput(); err != nil {
		return formatted, fmt.Errorf("mount: %v: %s", err, out)
	}
	if formatted && v.Owner != "" {
		if out, err := exec.Command("chown", v.Owner, v.Target).CombinedOutput(); err != nil {
			return formatted, fmt.Errorf("chown: %v: %s", err, out)
		}
	}
	return formatted, nil
}

func mounted(target string) bool {
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[1] == target {
			return true
		}
	}
	return false
}
