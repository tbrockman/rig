package vz

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
)

// Volume is a disk of its own that VMs mount by name, as an Incus custom
// volume is: it outlives them. Its file is raw and sparse, and blank until a
// guest first mounts it, which gives it a filesystem then.
type Volume struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	Owner   string    `json:"owner,omitempty"` // uid:gid its root gets when the guest makes its filesystem
	Created time.Time `json:"created"`
}

// DefaultVolumeSize is a volume's size when its manifest names none: what
// `rig new` gives a root disk. The file takes only what is written to it.
const DefaultVolumeSize = 40 << 30

func (s *Store) volumeMeta(name string) string {
	return strings.TrimSuffix(s.VolumePath(name), ".img") + ".json"
}

// Volume reads a volume.
func (s *Store) Volume(name string) (*Volume, error) {
	if err := checkName("volume", name); err != nil {
		return nil, err
	}
	var v Volume
	if err := readJSON(s.volumeMeta(name), &v); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("no such volume: %s", name)
		}
		return nil, err
	}
	return &v, nil
}

// VolumeExists says whether name is a volume.
func (s *Store) VolumeExists(name string) bool {
	_, err := s.Volume(name)
	return err == nil
}

// CreateVolume makes a blank volume of size bytes.
func (s *Store) CreateVolume(name string, size int64, owner string) error {
	if err := checkName("volume", name); err != nil {
		return err
	}
	if s.VolumeExists(name) {
		return fmt.Errorf("volume %s already exists", name)
	}
	if size <= 0 {
		size = DefaultVolumeSize
	}
	f, err := os.OpenFile(s.VolumePath(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return writeJSON(s.volumeMeta(name), Volume{Name: name, Size: size, Owner: owner, Created: time.Now().UTC()})
}

// DeleteVolume removes a volume and everything on it.
func (s *Store) DeleteVolume(name string) error {
	if _, err := s.Volume(name); err != nil {
		return err
	}
	if err := os.Remove(s.volumeMeta(name)); err != nil {
		return err
	}
	if err := os.Remove(s.VolumePath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
