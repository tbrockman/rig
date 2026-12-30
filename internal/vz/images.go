package vz

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Image is a guest image under its alias: what Incus keeps as an image and
// the alias pointing at it. Each alias holds one image; a new import replaces
// it, and VMs made from the old one keep their disks, which are clones.
type Image struct {
	Alias        string    `json:"alias"`
	Fingerprint  string    `json:"fingerprint"` // sha256 of the disk
	OS           string    `json:"os"`
	Architecture string    `json:"architecture"`
	Created      time.Time `json:"created"`
	Size         int64     `json:"size"`
	// Properties are what rig stamps on an Incus image: where it came from
	// and when it was built.
	Properties map[string]string `json:"properties,omitempty"`
}

const imageFile = "image.json"

// Short is the fingerprint's first twelve characters, as rig shows an
// Incus image's.
func (im *Image) Short() string {
	if len(im.Fingerprint) < 12 {
		return im.Fingerprint
	}
	return im.Fingerprint[:12]
}

// Image reads the image under alias.
func (s *Store) Image(alias string) (*Image, error) {
	if err := checkName("image", alias); err != nil {
		return nil, err
	}
	var im Image
	if err := readJSON(filepath.Join(s.ImageDir(alias), imageFile), &im); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("no such image: %s", alias)
		}
		return nil, err
	}
	return &im, nil
}

// ImageExists says whether alias names an image.
func (s *Store) ImageExists(alias string) bool {
	_, err := s.Image(alias)
	return err == nil
}

// Images lists the images, by alias.
func (s *Store) Images() ([]*Image, error) {
	ents, err := os.ReadDir(filepath.Join(s.Root, "images"))
	if err != nil {
		return nil, err
	}
	var out []*Image
	for _, e := range ents {
		if !e.IsDir() || !nameRE.MatchString(e.Name()) {
			continue
		}
		if im, err := s.Image(e.Name()); err == nil {
			out = append(out, im)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Alias < out[j].Alias })
	return out, nil
}

// ImportOpts is an image to import: its files, by the name each takes in the
// image (DiskFile, and AuxFile and HWFile for macOS), and what to record.
type ImportOpts struct {
	Alias        string
	OS           string
	Architecture string
	Files        map[string]string
	Properties   map[string]string
	// Move takes the files rather than copying them, for files made only
	// to be imported.
	Move bool
	// KeepPrevious keeps the image alias held before, as <alias>-<its
	// fingerprint's first 12>.
	KeepPrevious bool
	// Fingerprint is the disk's, when the caller has it already: a macOS
	// disk is tens of gigabytes to read.
	Fingerprint string
}

// Fingerprint is a disk's sha256, which says whether an import would change
// anything before it copies gigabytes.
func Fingerprint(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Import puts an image under its alias. The alias moves only once the new
// image is whole, so a failed import leaves the old one where it was. It
// returns the image, and the one the alias held before, if any.
func (s *Store) Import(o ImportOpts) (im *Image, previous *Image, err error) {
	if err := checkName("image", o.Alias); err != nil {
		return nil, nil, err
	}
	if o.OS != OSLinux && o.OS != OSMacOS {
		return nil, nil, fmt.Errorf("an image's system is %s or %s, not %q", OSLinux, OSMacOS, o.OS)
	}
	need := []string{DiskFile}
	if o.OS == OSMacOS {
		need = append(need, AuxFile, HWFile)
	}
	for _, n := range need {
		if o.Files[n] == "" {
			return nil, nil, fmt.Errorf("a %s image needs its %s", o.OS, n)
		}
	}
	fp := o.Fingerprint
	if fp == "" {
		if fp, err = Fingerprint(o.Files[DiskFile]); err != nil {
			return nil, nil, err
		}
	}
	st, err := os.Stat(o.Files[DiskFile])
	if err != nil {
		return nil, nil, err
	}
	im = &Image{Alias: o.Alias, Fingerprint: fp, OS: o.OS, Architecture: o.Architecture,
		Created: time.Now().UTC(), Size: st.Size(), Properties: o.Properties}

	tmp, err := os.MkdirTemp(filepath.Join(s.Root, "images"), ".import-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	for name, src := range o.Files {
		dst := filepath.Join(tmp, name)
		if o.Move {
			if err := os.Rename(src, dst); err == nil {
				continue
			}
		}
		if err := Clone(src, dst); err != nil {
			return nil, nil, err
		}
		// A file out of the Nix store is read-only; the image's copy is
		// only read, but its VMs' clones are written.
		if err := os.Chmod(dst, 0o600); err != nil {
			return nil, nil, err
		}
	}
	if err := writeJSON(filepath.Join(tmp, imageFile), im); err != nil {
		return nil, nil, err
	}

	unlock, err := lock(filepath.Join(s.Root, "images", ".lock"))
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	dir := s.ImageDir(o.Alias)
	if old, err := s.Image(o.Alias); err == nil {
		previous = old
		aside := filepath.Join(s.Root, "images", ".old-"+o.Alias)
		if o.KeepPrevious {
			aside = s.ImageDir(o.Alias + "-" + old.Short())
		}
		os.RemoveAll(aside)
		if err := os.Rename(dir, aside); err != nil {
			return nil, nil, err
		}
		if err := os.Rename(tmp, dir); err != nil {
			_ = os.Rename(aside, dir)
			return nil, nil, err
		}
		if o.KeepPrevious {
			old.Alias = filepath.Base(aside)
			_ = writeJSON(filepath.Join(aside, imageFile), old)
		} else {
			os.RemoveAll(aside)
		}
		return im, previous, nil
	}
	os.RemoveAll(dir) // a directory with no image.json is no image
	if err := os.Rename(tmp, dir); err != nil {
		return nil, nil, err
	}
	return im, nil, nil
}

// SetImageProperties replaces an image's properties.
func (s *Store) SetImageProperties(alias string, props map[string]string) error {
	im, err := s.Image(alias)
	if err != nil {
		return err
	}
	im.Properties = props
	return writeJSON(filepath.Join(s.ImageDir(alias), imageFile), im)
}

// DeleteImage removes an image. VMs made from it keep their disks.
func (s *Store) DeleteImage(alias string) error {
	if _, err := s.Image(alias); err != nil {
		return err
	}
	return os.RemoveAll(s.ImageDir(alias))
}
