//go:build darwin && arm64

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tbrockman/rig/internal/vz"
	"github.com/tbrockman/rig/internal/vz/macos"
)

// vzBuildMacOS is rig image build --macos: a restore image installed onto
// a new disk, the disk prepared for rig, and the three files a macOS VM is
// made from imported under alias.
func (a *app) vzBuildMacOS(ipsw, alias, disk string, keepPrevious bool) error {
	if !a.onMac() {
		return errNotMac("--macos")
	}
	size, err := vz.ParseSize(disk)
	if err != nil {
		return err
	}
	if size < macos.MinDisk {
		return fmt.Errorf("--disk %s: macOS installs into no less than %s", disk, vz.FormatSize(macos.MinDisk))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	cache = filepath.Join(cache, "rig", "restore")
	source := ipsw
	if ipsw == "" {
		url, err := macos.Latest()
		if err != nil {
			return err
		}
		// What is left to fetch, and the install, before any of it.
		need := macos.InstallRoom + macos.Remaining(url, cache)
		if err := roomFor(a.vz.S.Root, need, "fetch macOS and install it"); err != nil {
			return err
		}
		if ipsw, err = macos.Download(ctx, url, cache, note); err != nil {
			return err
		}
		source = url
	} else {
		if ipsw, err = filepath.Abs(ipsw); err != nil {
			return err
		}
		if err := roomFor(a.vz.S.Root, macos.InstallRoom, "install macOS"); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(filepath.Join(a.vz.S.Root, "images"), ".build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := macos.Install(ctx, ipsw, dir, size, note); err != nil {
		return err
	}
	if err := a.vzPrepareAndImport(dir, alias, keepPrevious, map[string]string{
		sourceProp: source,
		builtProp:  time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	if source != ipsw {
		note("the restore image stays in %s (%s) for the next build; delete it for the space", ipsw, byteSize(fileSize(ipsw)))
	}
	return nil
}

// roomFor refuses when the volume holding dir has less than need free.
func roomFor(dir string, need int64, what string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if free := int64(st.Bavail) * int64(st.Bsize); free < need {
		return fmt.Errorf("to %s takes about %s free here, and there is %s; nothing was fetched or made", what, vz.FormatSize(need), vz.FormatSize(free))
	}
	return nil
}

// vzImportMacOS is rig image import --os macos: an installed disk, with its
// auxiliary storage and hardware model, cloned (APFS: no space taken until
// it changes), prepared for rig, and imported.
func (a *app) vzImportMacOS(disk, aux, hw, alias string, keepPrevious bool) error {
	dir, err := os.MkdirTemp(filepath.Join(a.vz.S.Root, "images"), ".import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for name, src := range map[string]string{vz.DiskFile: disk, vz.AuxFile: aux, vz.HWFile: hw} {
		if err := vz.Clone(src, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return a.vzPrepareAndImport(dir, alias, keepPrevious, map[string]string{sourceProp: disk})
}

func (a *app) vzPrepareAndImport(dir, alias string, keepPrevious bool, props map[string]string) error {
	note("preparing the disk for rig: Setup Assistant marked done, rig-guestd started at boot")
	if err := macos.Prepare(filepath.Join(dir, vz.DiskFile)); err != nil {
		return err
	}
	files := map[string]string{}
	for _, name := range []string{vz.DiskFile, vz.AuxFile, vz.HWFile} {
		files[name] = filepath.Join(dir, name)
	}
	return a.vzImportFiles(files, vz.OSMacOS, alias, keepPrevious, true, props)
}
