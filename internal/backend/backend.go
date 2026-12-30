// Package backend is what rig's verbs need of whatever runs the VMs: Incus on
// a Linux host (internal/incus), Virtualization.framework on a Mac
// (internal/vz). Both keep the record a manifest becomes, run commands and
// move files in a guest; what each grants beyond that, and how, is its own.
package backend

import (
	"fmt"
	"io"
	"io/fs"
	"time"
)

// Backend is the part of a VM host every verb can use without asking which
// one it is.
type Backend interface {
	// Kind names the backend in messages: "incus" or "vz".
	Kind() string

	Instances() ([]Instance, error)
	// Instance returns the VM and an ETag, which only Incus gives meaning.
	Instance(name string) (*Instance, string, error)
	Exists(name string) bool
	// SetConfigKey sets one key of the record; an empty value removes it.
	SetConfigKey(name, key, value string) error
	SetConfigKeys(name string, kv map[string]string) error

	Exec(name, command string, o ExecOpts) (string, error)
	// Shell is an interactive login shell on this terminal.
	Shell(name string) error
	WaitAgent(name string, timeout time.Duration) error
	WaitAddress(name string, timeout time.Duration) (string, error)
	GlobalIPv4(name string) (string, error)
	ConsoleLog(name string) (string, error)

	Files
}

// Files moves files in and out of a guest.
type Files interface {
	PushDir(name, hostDir, guestDir string) (int, error)
	PushFile(name, hostPath, guestPath string, mode fs.FileMode) error
	WriteFile(name, guestPath string, content []byte, mode fs.FileMode) error
	Mkdir(name, guestPath string, mode fs.FileMode) error
	Stat(name, guestPath string) (FileInfo, error)
	ReadDir(name, guestDir string) ([]string, error)
	PullTo(name, guestPath string, w io.Writer) (FileInfo, error)
	Pull(name, guestPath string) ([]byte, error)
	Tree(name, guestDir string) ([]GuestEntry, error)
}

// Device is Incus's untyped string map. Keys are things like "type", "pci",
// "security.acls".
type Device map[string]string

func (d Device) Type() string { return d["type"] }

// Instance is a VM and its record. Config is the record: every key rig
// writes, and on Incus the keys Incus keeps beside them.
type Instance struct {
	Name            string            `json:"name"`
	Status          string            `json:"status"`
	Architecture    string            `json:"architecture"`
	Description     string            `json:"description"`
	Ephemeral       bool              `json:"ephemeral"`
	Config          map[string]string `json:"config"`
	Devices         map[string]Device `json:"devices"`
	ExpandedDevices map[string]Device `json:"expanded_devices"`
	Profiles        []string          `json:"profiles"`
}

func (i *Instance) Running() bool { return i.Status == "Running" }
func (i *Instance) Stopped() bool { return i.Status == "Stopped" }

// GPUDevices returns GPU devices defined on the instance itself, not inherited.
func (i *Instance) GPUDevices() map[string]Device {
	out := map[string]Device{}
	for name, d := range i.Devices {
		if d.Type() == "gpu" {
			out[name] = d
		}
	}
	return out
}

// PassthroughDevices returns the host devices configured on the instance
// itself: GPUs, other PCI functions, and USB devices. Not inherited ones — a
// passthrough device in a profile is a misconfiguration reported separately.
func (i *Instance) PassthroughDevices() map[string]Device {
	out := map[string]Device{}
	for name, d := range i.Devices {
		switch d.Type() {
		case "gpu", "pci", "usb":
			out[name] = d
		}
	}
	return out
}

// NICs returns the instance's effective NICs. Expanded, because the isolation
// ACL is meant to come from a profile.
func (i *Instance) NICs() map[string]Device {
	out := map[string]Device{}
	for name, d := range i.ExpandedDevices {
		if d.Type() == "nic" {
			out[name] = d
		}
	}
	return out
}

// ExecOpts drives Exec.
//
// The defaults absorb two Incus behaviours that are easy to get wrong by hand:
//
//   - a bare `bash -c` in a guest runs with a stub PATH (/usr/bin:/bin and
//     friends), none of which exist on NixOS. Commands run through a *login*
//     shell so the system profile is on PATH.
//   - stdin is closed immediately unless asked for, so a command that reads it
//     gets EOF rather than hanging forever.
type ExecOpts struct {
	Dir       string            // cd here first
	Env       map[string]string // extra environment
	Stdin     bool              // forward our stdin
	Timeout   time.Duration     // 0 means no limit
	Streaming bool              // stream to our stdout/stderr instead of capturing
}

// ExitError reports a non-zero exit from the guest command. Separating it from
// transport failures lets callers tell "the command said no" from "the VM is
// unreachable".
type ExitError struct {
	Code   int
	Output string
}

func (e *ExitError) Error() string { return fmt.Sprintf("command exited %d", e.Code) }

// FileInfo is what the guest says about a path.
type FileInfo struct {
	Type     string // "file", "directory" or "symlink"
	Mode     fs.FileMode
	Size     int64 // a file's length; 0 for anything else
	Modified time.Time
}

// NotAFileError is a guest path that exists but is not a regular file. The
// endpoint answers a directory with its listing and a symlink with its target,
// and reading either as a file's content is a wrong answer that exits 0.
type NotAFileError struct {
	Path string
	Type string
}

func (e *NotAFileError) Error() string {
	return fmt.Sprintf("%s is a %s in the guest, not a file", e.Path, e.Type)
}

// GuestEntry is one path under a directory Tree walked, relative to it.
type GuestEntry struct {
	Rel string
	FileInfo
}
