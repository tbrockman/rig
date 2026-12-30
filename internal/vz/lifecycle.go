package vz

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/tbrockman/rig/internal/backend"
)

// Keys of a VM's record that are the backend's, as Incus has its own.
const (
	BaseImageKey = "volatile.base_image" // the fingerprint of the image the disk was made from
	MACKey       = "volatile.eth0.hwaddr"
	// ProxyPortKey is the port of a guest's proxy, which apply gives a VM
	// whose manifest proxies credentials: every guest on a Mac has the same
	// address, so the port cannot follow from it as it does on Linux's
	// bridge. The guest reaches its proxy at its gateway on that port; the
	// holder relays it to the proxy, on loopback here.
	ProxyPortKey = "user.rig.proxy.port"
	poolName     = "vz"
	nicNetwork   = "vz" // the holder's userspace network; there is no other
)

// CreateOpts is a VM to make from an image.
type CreateOpts struct {
	Name, Image string
	CPUs        int
	Memory      string // as Incus writes a size: 16GiB
	Disk        string
	Config      map[string]string
	// NoNetwork leaves the VM without a NIC: network: none.
	NoNetwork bool
}

// DefaultDisk is the root disk's size when none is asked for, as `rig new`
// gives one.
const DefaultDisk = "40GiB"

// NIC is the network device a VM's record carries unless it has no network.
func NIC() backend.Device {
	return backend.Device{"type": "nic", "name": "eth0", "network": nicNetwork}
}

func randomMAC() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
}

// Create makes a VM from an image: its disk a clone of the image's, grown to
// Disk, and its record. It does not start it.
func (c *Client) Create(o CreateOpts) error {
	im, err := c.S.Image(o.Image)
	if err != nil {
		return fmt.Errorf("%w\n  rig image list says which there are", err)
	}
	if im.Architecture != "" && im.Architecture != hostArch() {
		return fmt.Errorf("image %s is for %s, and this Mac runs %s guests", o.Image, im.Architecture, hostArch())
	}
	disk := o.Disk
	switch {
	case disk != "":
	case im.OS == OSMacOS:
		disk = FormatSize(im.Size)
	default:
		disk = DefaultDisk
	}
	size, err := ParseSize(disk)
	if err != nil {
		return fmt.Errorf("disk: %w", err)
	}
	if size < im.Size {
		return fmt.Errorf("a disk of %s is smaller than image %s, which is %s", disk, o.Image, FormatSize(im.Size))
	}
	// macOS does not grow its container into a bigger disk by itself.
	if im.OS == OSMacOS && size != im.Size {
		return fmt.Errorf("a macOS VM's disk is its image's size, %s: leave the disk size out (guest.disk, --disk),\n"+
			"  or make an image of the size you want:  rig image build --macos --disk <size>", FormatSize(im.Size))
	}
	config := map[string]string{}
	for k, v := range o.Config {
		if v != "" { // as Incus has it: a key set to nothing is not set
			config[k] = v
		}
	}
	if o.CPUs > 0 {
		config["limits.cpu"] = strconv.Itoa(o.CPUs)
	}
	if o.Memory != "" {
		config["limits.memory"] = o.Memory
	}
	config[BaseImageKey] = im.Fingerprint
	config[MACKey] = randomMAC()
	devices := map[string]backend.Device{
		"root": {"type": "disk", "path": "/", "pool": poolName, "size": disk},
	}
	if !o.NoNetwork {
		devices["eth0"] = NIC()
	}
	rec := &Record{Name: o.Name, OS: im.OS, Architecture: im.Architecture, Created: time.Now().UTC(),
		Config: config, Devices: devices}
	src := c.S.ImageDir(o.Image)
	return c.S.createVM(rec, func(dir string) error {
		if err := Clone(filepath.Join(src, DiskFile), filepath.Join(dir, DiskFile)); err != nil {
			return err
		}
		if err := Grow(filepath.Join(dir, DiskFile), size); err != nil {
			return err
		}
		if im.OS == OSMacOS {
			for _, f := range []string{AuxFile, HWFile} {
				if err := Clone(filepath.Join(src, f), filepath.Join(dir, f)); err != nil {
					return err
				}
			}
		}
		return os.Mkdir(filepath.Join(dir, ShareDir), 0o755)
	})
}

// hostArch is this Mac's guests' architecture, in Incus's names.
func hostArch() string {
	if runtime.GOARCH == "arm64" {
		return "aarch64"
	}
	return "x86_64"
}

// HostArch is the architecture this Mac's guests have, as Incus names it.
func HostArch() string { return hostArch() }

// Entitlement is what the framework requires of the program that runs a VM.
const Entitlement = "com.apple.security.virtualization"

// CheckSigned says whether exe may run VMs: it must be signed with the
// virtualization entitlement, which `make` does and `go build` does not.
func CheckSigned(exe string) error {
	out, err := exec.Command("codesign", "-d", "--entitlements", "-", "--xml", exe).CombinedOutput()
	if err != nil || !strings.Contains(string(out), Entitlement) {
		return fmt.Errorf("%s is not signed to run VMs (the %s entitlement): build rig with make, which signs it,\n"+
			"  or sign this one:  codesign --force --sign - --entitlements cmd/rig/rig.entitlements %s", exe, Entitlement, exe)
	}
	return nil
}

// Preflight checks what a start of name needs, before anything moves.
func (c *Client) Preflight(name string, guestdFor func(goos, goarch string) ([]byte, error)) error {
	r, err := c.S.Record(name)
	if err != nil {
		return err
	}
	exe, err := Executable()
	if err != nil {
		return err
	}
	if err := CheckSigned(exe); err != nil {
		return err
	}
	goos := "linux"
	if r.OS == OSMacOS {
		goos = "darwin"
		if runtime.GOARCH != "arm64" {
			return errors.New("a macOS guest needs a Mac with Apple silicon")
		}
		// The framework runs two macOS guests at a time, and refuses a third
		// only once it has started booting.
		running := 0
		recs, _ := c.S.Records()
		for _, o := range recs {
			if o.Name != name && o.OS == OSMacOS {
				if st, _ := c.S.State(o.Name); st.State != StateStopped {
					running++
				}
			}
		}
		if running >= 2 {
			return fmt.Errorf("two macOS VMs are running already, and macOS runs no more than two at once; stop one first")
		}
	}
	if _, err := guestdFor(goos, runtime.GOARCH); err != nil {
		return err
	}
	for _, f := range []string{DiskFile} {
		if _, err := os.Stat(filepath.Join(c.S.VMDir(name), f)); err != nil {
			return fmt.Errorf("%s's disk: %w", name, err)
		}
	}
	for dev, d := range r.Devices {
		if strings.HasPrefix(dev, "rig-vol-") && !c.S.VolumeExists(d["source"]) {
			return fmt.Errorf("%s mounts volume %s, which does not exist; rig apply -f makes it", name, d["source"])
		}
	}
	return nil
}

// Executable is this rig, with its links resolved: what a holder runs.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// HolderVerb is rig's hidden verb that holds a VM.
const HolderVerb = "vz-hold"

// Start launches name's holder and waits until the VM runs or its start has
// failed. A record whose disk grew since the last start is grown to match.
func (c *Client) Start(name string, timeout time.Duration) error {
	r, err := c.S.Record(name)
	if err != nil {
		return err
	}
	if st, _ := c.S.State(name); st.State != StateStopped {
		return fmt.Errorf("%s is %s already", name, strings.ToLower(st.State))
	}
	if root, ok := r.Devices["root"]; ok && root["size"] != "" {
		size, err := ParseSize(root["size"])
		if err != nil {
			return fmt.Errorf("root disk size: %w", err)
		}
		if err := Grow(filepath.Join(c.S.VMDir(name), DiskFile), size); err != nil {
			return err
		}
	}
	exe, err := Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(c.S.VMDir(name), HolderLog)
	mark := fileSize(logPath)
	_ = os.Remove(filepath.Join(c.S.VMDir(name), "exit.json"))
	if err := c.S.launch(name, exe, HolderVerb, name); err != nil {
		return err
	}
	launched := time.Now()
	deadline := launched.Add(timeout)
	for {
		st, err := c.S.State(name)
		switch {
		case err == nil && st.State == StateRunning:
			return nil
		case err == nil && st.State == StateError:
			return fmt.Errorf("%s did not start: %s%s", name, st.Detail, logTail(logPath, mark))
		case st.State == StateStopped && time.Since(launched) > 5*time.Second && !holderAlive(name):
			return fmt.Errorf("%s's holder exited before the VM started%s", name, logTail(logPath, mark))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not start within %s%s", name, timeout, logTail(logPath, mark))
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// holderAlive asks launchd whether name's holder runs.
func holderAlive(name string) bool {
	for _, d := range domains() {
		out, err := launchctl("print", d+"/"+Label(name))
		if err == nil && strings.Contains(out, "state = running") {
			return true
		}
	}
	return false
}

func fileSize(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

// logTail is what a holder wrote since mark, for an error to carry.
func logTail(p string, mark int64) string {
	b, err := os.ReadFile(p)
	if err != nil || int64(len(b)) <= mark {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b[mark:])), "\n")
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	return "\n  " + strings.Join(lines, "\n  ")
}

// Stop stops name: the guest is asked to shut down, and the plug is pulled
// when it has not after timeout, or at once with force. It returns once the
// holder has gone.
func (c *Client) Stop(name string, timeout time.Duration, force bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout+time.Minute)
	defer cancel()
	_, err := c.S.Call(ctx, name, Request{Op: "stop", Timeout: timeout, Force: force})
	if errors.Is(err, ErrNotRunning) {
		unload(name)
		return nil
	}
	// A holder that hangs up mid-stop has gone with its VM, or is going:
	// what it is now is the answer.
	for deadline := time.Now().Add(30 * time.Second); ; {
		st, _ := c.S.State(name)
		if st.State == StateStopped {
			break
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = fmt.Errorf("%s's holder said it stopped, but it is %s", name, strings.ToLower(st.State))
			}
			return fmt.Errorf("%w\n  The holder's log:  %s", err, filepath.Join(c.S.VMDir(name), HolderLog))
		}
		time.Sleep(200 * time.Millisecond)
	}
	unload(name)
	return nil
}

// Delete removes a stopped VM and its disk. Its volumes stay.
func (c *Client) Delete(name string) error {
	if st, _ := c.S.State(name); st.State != StateStopped {
		return fmt.Errorf("%s is %s; stop it first", name, strings.ToLower(st.State))
	}
	unload(name)
	return c.S.deleteVM(name)
}

// Denials are the flows name's network refused after since.
func (c *Client) Denials(name string, since int) ([]Denial, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := c.S.Call(ctx, name, Request{Op: "denials", Since: since})
	return r.Denials, r.Last, err
}

// Reach says whether this host reaches addr by mech, from name's holder.
func (c *Client) Reach(name, mech, addr string) (bool, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r, err := c.S.Call(ctx, name, Request{Op: "reach", Mech: mech, Addr: addr})
	return r.Reach, r.Detail, err
}

// LastExit says why name last stopped, when its holder wrote it down.
func (c *Client) LastExit(name string) string {
	var e struct {
		Time time.Time `json:"time"`
		Why  string    `json:"why"`
	}
	if err := readJSON(filepath.Join(c.S.VMDir(name), "exit.json"), &e); err != nil {
		return ""
	}
	return fmt.Sprintf("%s (%s)", e.Why, e.Time.Local().Format(time.DateTime))
}

// PortFree says whether addr can be listened on here: a published port's
// check before a start.
func PortFree(proto, addr string) error {
	switch proto {
	case "udp":
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		return pc.Close()
	default:
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		return ln.Close()
	}
}
