//go:build !linux

package guestd

import "errors"

// mountVolume: volumes are disks with an ext4 filesystem, which only a Linux
// guest mounts. rig refuses them for other guests before a start.
func mountVolume(Volume) (bool, error) {
	return false, errors.New("volumes are mounted only in Linux guests")
}
