package vz

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/tbrockman/rig/internal/backend"
)

// The guest systems the backend runs.
const (
	OSLinux = "linux"
	OSMacOS = "macos"
)

// Record is a VM: what Incus keeps as an instance. Config holds the keys rig
// records on an Incus instance, the same keys, so each verb reads a VM the
// same way on either backend; Devices holds the same shapes: the root disk,
// the NIC, the volumes.
type Record struct {
	Name         string                    `json:"name"`
	OS           string                    `json:"os"`
	Architecture string                    `json:"architecture"`
	Created      time.Time                 `json:"created"`
	Config       map[string]string         `json:"config"`
	Devices      map[string]backend.Device `json:"devices"`
}

// Files in a VM's directory.
const (
	DiskFile    = "disk.img"
	AuxFile     = "aux.img"    // macOS: the boot ROM's storage
	HWFile      = "hw.model"   // macOS: the hardware model it was installed for
	MachineFile = "machine.id" // the machine identifier, made at the first start
	EFIFile     = "efi.vars"   // Linux: the EFI variable store
	ConsoleFile = "console.log"
	HolderLog   = "holder.log"
	ShareDir    = "share"
	recordFile  = "record.json"
	lockFile    = ".lock"
)

// ErrNoVM is a name with no VM.
var ErrNoVM = errors.New("no such instance")

func (s *Store) recordPath(name string) string { return filepath.Join(s.VMDir(name), recordFile) }

// Record reads a VM's record.
func (s *Store) Record(name string) (*Record, error) {
	if err := checkName("instance", name); err != nil {
		return nil, err
	}
	var r Record
	if err := readJSON(s.recordPath(name), &r); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNoVM, name)
		}
		return nil, err
	}
	if r.Config == nil {
		r.Config = map[string]string{}
	}
	if r.Devices == nil {
		r.Devices = map[string]backend.Device{}
	}
	return &r, nil
}

// Records reads every VM's record, by name.
func (s *Store) Records() ([]*Record, error) {
	ents, err := os.ReadDir(filepath.Join(s.Root, "vms"))
	if err != nil {
		return nil, err
	}
	var out []*Record
	for _, e := range ents {
		if !e.IsDir() || !nameRE.MatchString(e.Name()) {
			continue
		}
		r, err := s.Record(e.Name())
		if errors.Is(err, ErrNoVM) {
			continue // a VM half made, or half deleted
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Update changes a VM's record under its lock, so two verbs never write one
// over the other.
func (s *Store) Update(name string, f func(*Record) error) error {
	if err := checkName("instance", name); err != nil {
		return err
	}
	unlock, err := lock(filepath.Join(s.VMDir(name), lockFile))
	if err != nil {
		return err
	}
	defer unlock()
	r, err := s.Record(name)
	if err != nil {
		return err
	}
	if err := f(r); err != nil {
		return err
	}
	return writeJSON(s.recordPath(name), r)
}

// SetConfig sets keys of a VM's config; an empty value removes its key, as
// it does on Incus.
func (s *Store) SetConfig(name string, kv map[string]string) error {
	return s.Update(name, func(r *Record) error {
		for k, v := range kv {
			if v == "" {
				delete(r.Config, k)
			} else {
				r.Config[k] = v
			}
		}
		return nil
	})
}

// SetDevices replaces a VM's devices.
func (s *Store) SetDevices(name string, devices map[string]backend.Device) error {
	return s.Update(name, func(r *Record) error {
		r.Devices = devices
		return nil
	})
}

// Exists says whether name is a VM, made in full.
func (s *Store) Exists(name string) bool {
	if checkName("instance", name) != nil {
		return false
	}
	_, err := os.Stat(s.recordPath(name))
	return err == nil
}

// createVM makes name's directory and fills it with fill, then writes its
// record last: a VM whose making failed has no record and is not a VM.
func (s *Store) createVM(r *Record, fill func(dir string) error) error {
	if err := checkName("instance", r.Name); err != nil {
		return err
	}
	dir := s.VMDir(r.Name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			if s.Exists(r.Name) {
				return fmt.Errorf("%s already exists", r.Name)
			}
			// What a failed create left behind; nothing refers to it.
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				return err
			}
		} else {
			return err
		}
	}
	if err := fill(dir); err != nil {
		os.RemoveAll(dir)
		return err
	}
	if r.Config == nil {
		r.Config = map[string]string{}
	}
	if r.Devices == nil {
		r.Devices = map[string]backend.Device{}
	}
	if err := writeJSON(s.recordPath(r.Name), r); err != nil {
		os.RemoveAll(dir)
		return err
	}
	return nil
}

// deleteVM removes a VM's directory: its disk and everything else of it.
// The record goes first, so a delete cut short leaves no half a VM behind.
func (s *Store) deleteVM(name string) error {
	if err := checkName("instance", name); err != nil {
		return err
	}
	if err := os.Remove(s.recordPath(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(s.VMDir(name))
}
