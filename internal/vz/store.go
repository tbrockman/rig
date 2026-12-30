// Package vz is rig's backend on a Mac: VMs run by Apple's
// Virtualization.framework, one holder process each. This package is the
// part every verb uses — where VMs, images and volumes live, the record a
// manifest becomes, and the client for a holder — and needs neither cgo nor
// a Mac; the holder itself is internal/vz/holder.
//
// What Incus keeps on a Linux host is a directory here:
//
//	images/<alias>/   image.json, disk.img (and aux.img, hw.model: macOS)
//	vms/<name>/       record.json, disk.img, efi.vars or the macOS platform
//	                  files, console.log, holder.log, the launchd plist, and
//	                  share/: what the guest mounts read-only (rig-guestd)
//	volumes/<name>.img
//	run/<hash>.sock   each running VM's holder
package vz

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"golang.org/x/sys/unix"
)

// Store is the backend's directory.
type Store struct {
	Root string
}

// DefaultRoot is $RIG_HOME/vz, or rig's directory under Application Support.
// Not Caches: macOS empties those when the disk runs low, and these are disks.
func DefaultRoot() (string, error) {
	if h := os.Getenv("RIG_HOME"); h != "" {
		return filepath.Join(h, "vz"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support", "rig", "vz"), nil
}

// Open returns the store at root, making its directories, private to this
// user, when they are missing.
func Open(root string) (*Store, error) {
	s := &Store{Root: root}
	// Every holder's socket is the same length here, so one that does not
	// fit is known now, before any VM is made that could not be run.
	if _, err := s.Socket("x"); err != nil {
		return nil, err
	}
	for _, d := range []string{"", "images", "vms", "volumes", "run"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	return s, nil
}

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

func checkName(kind, name string) error {
	if !nameRE.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("not a valid %s name: %q", kind, name)
	}
	return nil
}

func (s *Store) VMDir(name string) string    { return filepath.Join(s.Root, "vms", name) }
func (s *Store) ImageDir(name string) string { return filepath.Join(s.Root, "images", name) }
func (s *Store) VolumePath(name string) string {
	return filepath.Join(s.Root, "volumes", name+".img")
}

// maxSocketPath is what a unix socket's path may be on macOS, its NUL aside.
const maxSocketPath = 103

// Socket is where name's holder listens. A hash, not the name: the path has
// to fit in 104 bytes, and a VM's directory, with a name of 62, does not.
func (s *Store) Socket(name string) (string, error) {
	sum := sha256.Sum256([]byte(name))
	p := filepath.Join(s.Root, "run", hex.EncodeToString(sum[:8])+".sock")
	if len(p) > maxSocketPath {
		return "", fmt.Errorf("%s is too long a path for a unix socket (%d bytes; the limit is %d).\n"+
			"  Set RIG_HOME to a shorter directory", p, len(p), maxSocketPath)
	}
	return p, nil
}

// writeJSON replaces path with v, atomically.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(b, '\n'), 0o600)
}

func writeAtomic(path string, b []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// lock takes an exclusive lock on path, made if missing, until the returned
// function is called.
func lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

// Clone makes dst a copy of src that shares its blocks until either is
// written: an APFS clone, which costs nothing whatever the disk's size. On a
// filesystem without clones it copies, keeping the file sparse.
func Clone(src, dst string) error {
	if err := cloneFile(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("clone %s: %w", src, err)
	}
	return copySparse(src, dst)
}

func copySparse(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, st.Mode().Perm())
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	zero := make([]byte, len(buf))
	var off int64
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			if string(buf[:n]) != string(zero[:n]) {
				if _, err := out.WriteAt(buf[:n], off); err != nil {
					out.Close()
					os.Remove(dst)
					return err
				}
			}
			off += int64(n)
		}
		if rerr != nil {
			break
		}
	}
	if err := out.Truncate(st.Size()); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

// Grow makes path at least size bytes, as a hole: the guest grows its
// filesystem into it.
func Grow(path string, size int64) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Size() >= size {
		return nil
	}
	return os.Truncate(path, size)
}
