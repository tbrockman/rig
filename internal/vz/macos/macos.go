//go:build darwin && arm64

// Package macos makes macOS guest images: Apple's restore image fetched,
// installed onto a new disk, and the installed disk prepared for rig, so
// that it boots past Setup Assistant and runs rig-guestd from rig's share.
//
// The preparation needs no root. The guest's Data volume is mounted with
// ownership ignored, which lets a user write to it, and launchd's demand
// that a daemon's files be root's is met by writing root into their APFS
// inodes on the unmounted disk (internal/vz/apfs, Lima's). The method is
// Lima's too.
package macos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Code-Hex/vz/v3"

	"github.com/tbrockman/rig/internal/vz/apfs"
)

// Files an image's directory holds, as internal/vz names them.
const (
	DiskFile = "disk.img"
	AuxFile  = "aux.img"
	HWFile   = "hw.model"
)

// MinDisk is the smallest disk rig installs macOS onto; the system takes
// about 20 GB of it.
const MinDisk = 40 << 30

// InstallRoom is about what an install takes on this Mac's disk: the guest's
// disk is sparse, and macOS fills about this much of it.
const InstallRoom = 25 << 30

// Remaining is about how much of url's restore image is still to fetch into
// dir: none when it is there, less what an earlier try fetched, and 20 GB
// when its size cannot be had.
func Remaining(url, dir string) int64 {
	final := filepath.Join(dir, path.Base(url))
	if _, err := os.Stat(final); err == nil {
		return 0
	}
	var have int64
	if st, err := os.Stat(final + ".part"); err == nil {
		have = st.Size()
	}
	total := int64(20e9)
	if req, err := http.NewRequest(http.MethodHead, url, nil); err == nil {
		req.Header.Set("User-Agent", "rig")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 {
				total = resp.ContentLength
			}
		}
	}
	return max(0, total-have)
}

// Latest is the URL of the newest restore image this Mac can run, from
// Apple's catalog.
func Latest() (url string, err error) {
	return vz.GetLatestSupportedMacOSRestoreImageURL()
}

// Download fetches url into dir, resuming what an earlier try left, and
// returns the file. One already complete is not fetched again.
func Download(ctx context.Context, url, dir string, logf func(string, ...any)) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := path.Base(url)
	if !strings.HasSuffix(name, ".ipsw") {
		return "", fmt.Errorf("%s does not name a restore image", url)
	}
	final := filepath.Join(dir, name)
	if _, err := os.Stat(final); err == nil {
		logf("restore image %s is here already", final)
		return final, nil
	}
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()
	have, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "rig")
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK && have > 0:
		// The server would not resume: start again.
		if err := f.Truncate(0); err != nil {
			return "", err
		}
		have = 0
	case resp.StatusCode == http.StatusOK, resp.StatusCode == http.StatusPartialContent:
	default:
		return "", fmt.Errorf("fetching %s: %s", url, resp.Status)
	}
	total := have + resp.ContentLength
	logf("fetching %s (%.1f GB%s)", url, float64(total)/1e9, map[bool]string{true: ", resuming", false: ""}[have > 0])
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(15 * time.Second):
				if st, err := f.Stat(); err == nil && total > 0 {
					logf("fetched %.0f%%", float64(st.Size())*100/float64(total))
				}
			}
		}
	}()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return "", fmt.Errorf("fetching %s: %w (run it again to resume)", url, err)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if st, err := os.Stat(part); err != nil || (resp.ContentLength >= 0 && st.Size() != total) {
		return "", fmt.Errorf("fetching %s: the file is short (run it again to resume)", url)
	}
	return final, os.Rename(part, final)
}

// Install installs the restore image ipsw into dir, which it fills with a
// disk of size bytes, its auxiliary storage and its hardware model. A
// machine identifier is made for the install and dropped: each VM gets its
// own at its first start.
func Install(ctx context.Context, ipsw, dir string, size int64, logf func(string, ...any)) error {
	img, err := vz.LoadMacOSRestoreImageFromPath(ipsw)
	if err != nil {
		return fmt.Errorf("%s: %w", ipsw, err)
	}
	req := img.MostFeaturefulSupportedConfiguration()
	if req == nil {
		return fmt.Errorf("this Mac cannot run macOS %s (%s)", img.OperatingSystemVersion(), img.BuildVersion())
	}
	hw := req.HardwareModel()
	if hw == nil || !hw.Supported() {
		return fmt.Errorf("this Mac does not support the hardware model macOS %s needs", img.OperatingSystemVersion())
	}
	if err := os.WriteFile(filepath.Join(dir, HWFile), hw.DataRepresentation(), 0o600); err != nil {
		return err
	}
	id, err := vz.NewMacMachineIdentifier()
	if err != nil {
		return err
	}
	aux, err := vz.NewMacAuxiliaryStorage(filepath.Join(dir, AuxFile), vz.WithCreatingMacAuxiliaryStorage(hw))
	if err != nil {
		return err
	}
	disk := filepath.Join(dir, DiskFile)
	if err := vz.CreateDiskImage(disk, size); err != nil {
		return err
	}
	platform, err := vz.NewMacPlatformConfiguration(vz.WithMacHardwareModel(hw), vz.WithMacMachineIdentifier(id), vz.WithMacAuxiliaryStorage(aux))
	if err != nil {
		return err
	}
	boot, err := vz.NewMacOSBootLoader()
	if err != nil {
		return err
	}
	cpus := max(4, uint(req.MinimumSupportedCPUCount()))
	mem := max(uint64(8<<30), req.MinimumSupportedMemorySize())
	cfg, err := vz.NewVirtualMachineConfiguration(boot, cpus, mem)
	if err != nil {
		return err
	}
	cfg.SetPlatformVirtualMachineConfiguration(platform)
	gfx, err := vz.NewMacGraphicsDeviceConfiguration()
	if err != nil {
		return err
	}
	display, err := vz.NewMacGraphicsDisplayConfiguration(1280, 800, 80)
	if err != nil {
		return err
	}
	gfx.SetDisplays(display)
	cfg.SetGraphicsDevicesVirtualMachineConfiguration([]vz.GraphicsDeviceConfiguration{gfx})
	att, err := vz.NewDiskImageStorageDeviceAttachment(disk, false)
	if err != nil {
		return err
	}
	blk, err := vz.NewVirtioBlockDeviceConfiguration(att)
	if err != nil {
		return err
	}
	cfg.SetStorageDevicesVirtualMachineConfiguration([]vz.StorageDeviceConfiguration{blk})
	rng, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		return err
	}
	cfg.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{rng})
	// No network: the installer needs none, and the VM it makes is given
	// its own, the holder's, at every start.
	if ok, err := cfg.Validate(); !ok || err != nil {
		return fmt.Errorf("the install's VM: %v", err)
	}
	vm, err := vz.NewVirtualMachine(cfg)
	if err != nil {
		return err
	}
	in, err := vz.NewMacOSInstaller(vm, ipsw)
	if err != nil {
		return err
	}
	logf("installing macOS %s (%s): a quarter of an hour, or so", img.OperatingSystemVersion(), img.BuildVersion())
	go func() {
		for {
			select {
			case <-in.Done():
				return
			case <-time.After(30 * time.Second):
				logf("installed %.0f%%", in.FractionCompleted()*100)
			}
		}
	}()
	if err := in.Install(ctx); err != nil {
		return fmt.Errorf("installing macOS: %w", err)
	}
	if vm.CanStop() {
		_ = vm.Stop()
	}
	return nil
}

// Paths on the guest's Data volume that Prepare writes.
const (
	setupDone = "private/var/db/.AppleSetupDone"
	skipBuddy = "Library/User Template/.skipbuddy"
	script    = "usr/local/libexec/rig/start-guestd"
	daemon    = "Library/LaunchDaemons/rig.guestd.plist"
)

// startScript runs at every boot, as root, and again whenever it exits:
// rig's share mounted, then the rig-guestd on it run. A guest so made has
// no rig-guestd of its own to fall out of step with the host's.
const startScript = `#!/bin/sh
# rig's: mount rig's share (the holder's, read-only) and run the
# rig-guestd it carries. launchd runs this at boot and whenever it exits.
share=/var/rig/share
mkdir -p "$share"
i=0
until [ -x "$share/rig-guestd" ]; do
	/sbin/mount_virtiofs rig "$share" 2>/dev/null
	i=$((i + 1))
	if [ "$i" -gt 120 ]; then
		echo "rig: rig's share did not appear in two minutes" >&2
		exit 1
	fi
	sleep 1
done
# The console is what rig logs reads; the log file stays if it is not there.
if [ -w /dev/tty.virtio ]; then
	exec "$share/rig-guestd" >/dev/tty.virtio 2>&1
fi
exec "$share/rig-guestd"
`

const daemonPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>rig.guestd</string>
	<key>ProgramArguments</key>
	<array>
		<string>/` + script + `</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>5</integer>
	<key>StandardOutPath</key><string>/var/log/rig-guestd.log</string>
	<key>StandardErrorPath</key><string>/var/log/rig-guestd.log</string>
</dict>
</plist>
`

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Prepare readies an installed, stopped macOS disk for rig: Setup
// Assistant marked done, and the daemon that runs rig-guestd at boot.
func Prepare(disk string) error {
	dev, data, err := attach(disk)
	if err != nil {
		return err
	}
	defer func() { _, _ = run("hdiutil", "detach", dev) }()
	mnt, err := os.MkdirTemp("", "rig-macos")
	if err != nil {
		return err
	}
	defer os.Remove(mnt)
	if _, err := run("mount", "-t", "apfs", "-o", "noowners,nobrowse", data, mnt); err != nil {
		return err
	}
	written, werr := write(mnt)
	if _, err := run("umount", mnt); err != nil && werr == nil {
		werr = err
	}
	if werr != nil {
		return werr
	}
	// The unmounted container, raw: where the inodes are written.
	container := regexp.MustCompile(`s\d+$`).ReplaceAllString(data, "")
	raw := strings.Replace(container, "/dev/", "/dev/r", 1)
	if err := apfs.Chown(raw, apfs.VolRoleData, 0, 0, written...); err != nil {
		return fmt.Errorf("giving rig's files in the guest to root: %w", err)
	}
	return nil
}

// write puts rig's files on the mounted Data volume, and returns every
// path it made, directories included, for their owner to be set: and rig's
// own directory and files whether made now or by an earlier run, which may
// have stopped before their owner was. (Setting it is idempotent.)
func write(mnt string) ([]string, error) {
	var made []string
	mkdirs := func(rel string) error {
		var missing []string
		for d := rel; d != "." && d != "/"; d = path.Dir(d) {
			if _, err := os.Stat(filepath.Join(mnt, d)); errors.Is(err, os.ErrNotExist) {
				missing = append([]string{d}, missing...)
			}
		}
		for _, d := range missing {
			if err := os.Mkdir(filepath.Join(mnt, d), 0o755); err != nil {
				return err
			}
			made = append(made, d)
		}
		return nil
	}
	for _, f := range []struct {
		rel  string
		mode os.FileMode
		body string
	}{
		{setupDone, 0o644, ""},
		{skipBuddy, 0o644, ""},
		{script, 0o755, startScript},
		{daemon, 0o644, daemonPlist},
	} {
		if err := mkdirs(path.Dir(f.rel)); err != nil {
			return nil, err
		}
		p := filepath.Join(mnt, f.rel)
		if err := os.WriteFile(p, []byte(f.body), f.mode); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, f.mode); err != nil {
			return nil, err
		}
		made = append(made, f.rel)
	}
	if own := path.Dir(script); !slices.Contains(made, own) {
		made = append(made, own)
	}
	return made, nil
}

// attach attaches disk with nothing mounted, and finds its Data volume
// among the volumes on that disk only.
func attach(disk string) (dev, data string, err error) {
	out, err := run("hdiutil", "attach", "-nomount", "-imagekey", "diskimage-class=CRawDiskImage", disk)
	if err != nil {
		return "", "", err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", "", fmt.Errorf("hdiutil attached %s, and said nothing of where", disk)
	}
	dev = fields[0]
	for _, m := range regexp.MustCompile(`(/dev/disk\d+)(s\d+)?\s`).FindAllStringSubmatch(out, -1) {
		if m[2] == "" {
			continue
		}
		vol := strings.TrimSpace(m[0])
		info, ierr := run("diskutil", "info", vol)
		if ierr == nil && regexp.MustCompile(`(?m)^\s*Volume Name:\s+Data\s*$`).MatchString(info) {
			return dev, vol, nil
		}
	}
	_, _ = run("hdiutil", "detach", dev)
	return "", "", fmt.Errorf("%s has no Data volume: is it an installed macOS disk?\n%s", disk, out)
}
