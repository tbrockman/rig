package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/tbrockman/rig/internal/creds"
	"github.com/tbrockman/rig/internal/guestd"
	"github.com/tbrockman/rig/internal/incus"
	"github.com/tbrockman/rig/internal/manifest"
	"github.com/tbrockman/rig/internal/policy"
	"github.com/tbrockman/rig/internal/proxy"
	"github.com/tbrockman/rig/internal/verify"
	"github.com/tbrockman/rig/internal/volumes"
	"github.com/tbrockman/rig/internal/vz"
	"github.com/tbrockman/rig/internal/vz/guestdbin"
)

// The verbs on a Mac, where Apple's Virtualization.framework runs the VMs
// (internal/vz). A verb that works the same on both backends goes through
// a.b; this file is what differs: making, starting and stopping a VM, its
// record's network and volumes, its images, and the verbs a Mac has no
// use for.

// onMac says whether this host's VMs are Virtualization.framework's.
func (a *app) onMac() bool { return a.vz != nil }

// macRefusals are the verbs that hand a Linux host's devices, display and
// Incus configuration to its VMs, and what to do on a Mac instead.
var macRefusals = map[string]string{
	"setup":   "a Mac needs no setup: each VM's only network is its holder's, isolated from the moment it starts",
	"claim":   "a Mac passes no host devices to a VM",
	"release": "a Mac passes no host devices to a VM",
	"host":    "the host verbs move a Linux host's devices, display and input between it and its VMs; a Mac lends none",
	"mount":   "mounting a guest's directory on this host is not on a Mac yet; copy it out with rig pull",
	"unmount": "mounting a guest's directory on this host is not on a Mac yet",
}

// refuseOnMac replaces those verbs' bodies with their refusal; their help
// still says what they do elsewhere.
func (a *app) refuseOnMac(root *cobra.Command) {
	if !a.onMac() {
		return
	}
	for _, c := range root.Commands() {
		why, ok := macRefusals[c.Name()]
		if !ok {
			continue
		}
		name := c.Name()
		refuse := func(*cobra.Command, []string) error {
			return fmt.Errorf("rig %s is for a Linux host with Incus: %s", name, why)
		}
		c.RunE = refuse
		// Still there for whoever types it, to be told why; not offered.
		c.Hidden = true
		for _, sub := range c.Commands() {
			sub.RunE = refuse
		}
	}
}

// macManifestCheck refuses, before anything is made or changed, what a
// manifest asks for that a Mac cannot give.
// macLong is rig's help on a Mac, where there is no Incus to set up.
const macLong = "rig creates and runs isolated VMs: on this Mac, through Apple's\n" +
	"Virtualization.framework, NixOS guests and macOS ones. A VM gets no route to\n" +
	"this Mac or the LAN unless it is granted: in a rig.yaml, or with a flag.\n" +
	"Each VM runs in a holder of its own, under launchd, whose userspace network\n" +
	"is the VM's only one and refuses what the VM was not granted.\n\n" +
	"Typical flow (docs/RUNBOOK.md):\n" +
	"  rig image build                        # the NixOS guest image (needs a Linux builder)\n" +
	"  rig image build --macos                # or a macOS one, from Apple's restore image\n" +
	"  rig init myproj                        # a rig.yaml and a guest flake\n" +
	"  rig apply -f myproj/rig.yaml --start   # the VM that file describes\n" +
	"  rig doctor myproj && rig verify myproj # configured, then proven\n" +
	"  rig sh myproj\n\n" +
	"Exit status is 0 or 1 except where a verb says otherwise: verify exits 2\n" +
	"for \"could not be proven\", and exec carries the guest command's status out.\n" +
	"Progress notes go to stdout prefixed \"rig:\"; errors go to stderr.\n\n" +
	"Environment (each has a flag or a default; none is required):\n" +
	"  RIG_HOME          rig's directory, whose vz/ holds VMs, images and volumes\n" +
	"                    (~/Library/Application Support/rig)\n" +
	"  RIG_SIGN          the identity make signs rig with (ad hoc); a stable one keeps\n" +
	"                    macOS's Local Network answer across rebuilds\n" +
	"  RIG_IMAGE         image alias new VMs are made from (rig-base)\n" +
	"  RIG_CPUS, RIG_MEMORY, RIG_DISK    defaults for rig new\n" +
	"  RIG_FLAKE, RIG_FLAKE_ATTR         what rig image build builds"

// buildHint is the command that makes the image alias names, as far as its
// name says: rig-macos is a macOS guest's.
func buildHint(alias string) string {
	switch alias {
	case macOSImage:
		return "rig image build --macos"
	case defaultImage:
		return "rig image build"
	}
	return "rig image build --alias " + alias + "   (a macOS one: rig image build --macos --alias " + alias + ")"
}

// What only a Linux guest takes, for now.
const (
	noMacOSVolumes = "volumes: they are ext4 disks, which only a Linux guest mounts; a macOS guest keeps its data on its own disk"
	noMacOSAgent   = "rig agent: it runs the agent as a systemd unit, which only a Linux guest has"
	noMacOSProxy   = "guest.proxy: the proxy's guest half (trusting its certificate, naming it) is written for NixOS so far"
)

// imageOS is the system of the guests image alias makes ("" with no such
// image, or off a Mac).
func (a *app) imageOS(alias string) string {
	if a.vz == nil {
		return ""
	}
	if im, err := a.vz.S.Image(alias); err == nil {
		return im.OS
	}
	return ""
}

// vmOS is a Mac VM's guest system ("" off a Mac).
func (a *app) vmOS(name string) string {
	if a.vz == nil {
		return ""
	}
	if r, err := a.vz.S.Record(name); err == nil {
		return r.OS
	}
	return ""
}

// macOSGuestCheck refuses, for a macOS guest, what only a Linux guest takes.
func macOSGuestCheck(guestOS, what string, volumes int, proxied bool) error {
	if guestOS != vz.OSMacOS {
		return nil
	}
	var no []string
	if volumes > 0 {
		no = append(no, noMacOSVolumes)
	}
	if proxied {
		no = append(no, noMacOSProxy)
	}
	if len(no) == 0 {
		return nil
	}
	return fmt.Errorf("%s is a macOS guest, which cannot take:\n  %s", what, strings.Join(no, "\n  "))
}

// recordedVolumes counts the volumes recorded on inst.
func recordedVolumes(inst *incus.Instance) int {
	n := 0
	for dev := range inst.Devices {
		if strings.HasPrefix(dev, "rig-vol-") {
			n++
		}
	}
	return n
}

func macManifestCheck(m *manifest.Manifest) error {
	var no []string
	if len(m.Wanted()) > 0 {
		no = append(no, "devices: a Mac passes no host devices to a VM")
	}
	if m.Guest.CPUs.Set != "" {
		no = append(no, "guest.cpus: a Mac cannot pin a VM to host CPUs; give a count")
	}
	if m.Guest.Input == manifest.InputHost {
		no = append(no, "guest.input: a Mac lends its keyboard and mouse to no VM")
	}
	if m.Proxied() {
		// The proxy's Unix socket is named for the VM, and a socket's path
		// has a limit.
		if _, err := proxy.MacInstanceFor(m.Guest.Name, 0, vz.Gateway.String()).Socket(); err != nil {
			no = append(no, "guest.proxy: "+err.Error())
		}
	}
	if len(no) == 0 {
		return nil
	}
	return fmt.Errorf("%s asks for what a Mac cannot give:\n  %s", m.Path, strings.Join(no, "\n  "))
}

// isolationReport is policy.Report on Incus. On a Mac every NIC is its
// holder's userspace network, isolated by construction: nothing can attach
// a VM to anything else.
func (a *app) isolationReport(inst *incus.Instance) (unisolated, noEgress []string) {
	if a.onMac() {
		return nil, nil
	}
	return policy.Report(inst, a.cfg.ACL)
}

// imageExists says whether alias names an image on this host's backend.
func (a *app) imageExists(alias string) bool {
	if a.onMac() {
		return a.vz.S.ImageExists(alias)
	}
	return a.c.ImageExists(alias)
}

// vzNew is `rig new` on a Mac.
func (a *app) vzNew(name, image string, cpus int, memory, disk, absEnv string, start bool) error {
	if a.b.Exists(name) {
		return fmt.Errorf("%s already exists", name)
	}
	if !a.vz.S.ImageExists(image) {
		return fmt.Errorf("no such image: %s\n  Build it:  %s", image, buildHint(image))
	}
	config := map[string]string{managedKey: "true", imageKey: image}
	if absEnv != "" {
		config[creds.InstanceKey] = absEnv
	}
	if err := a.vz.Create(vz.CreateOpts{Name: name, Image: image, CPUs: cpus, Memory: memory, Disk: disk, Config: config}); err != nil {
		return err
	}
	if r, err := a.vz.S.Record(name); err == nil {
		disk = r.Devices["root"]["size"]
	}
	note("created %s (image %s, %d cpus, %s, %s disk)", name, image, cpus, memory, disk)
	if absEnv != "" {
		note("credentials will be injected from %s", absEnv)
	}
	if start {
		return a.startInstance(name, 3*time.Minute, true)
	}
	note("next:  rig start %s", name)
	return nil
}

// vzNewFromManifest is apply making the VM a manifest names, on a Mac.
func (a *app) vzNewFromManifest(m *manifest.Manifest) error {
	name := m.Guest.Name
	if a.b.Exists(name) {
		return fmt.Errorf("%s already exists", name)
	}
	if err := macManifestCheck(m); err != nil {
		return err
	}
	if err := a.ensureImage(m); err != nil {
		return err
	}
	if err := macOSGuestCheck(a.imageOS(m.ImageAlias()), name+" ("+m.Path+")", len(m.Guest.Volumes), m.Proxied()); err != nil {
		return err
	}
	config, err := desired(m)
	if err != nil {
		return err
	}
	if err := a.vz.Create(vz.CreateOpts{
		Name: name, Image: m.ImageAlias(), CPUs: m.Guest.CPUs.Count, Memory: m.Guest.Memory,
		Disk: m.Guest.Disk, Config: config, NoNetwork: m.Guest.Network == manifest.NetworkNone,
	}); err != nil {
		return err
	}
	if m.Proxied() {
		inst, _, err := a.b.Instance(name)
		if err != nil {
			return err
		}
		changes, err := a.vzReconcileProxy(inst, true, false)
		for _, ch := range changes {
			note("%s", ch)
		}
		if err != nil {
			return err
		}
	}
	if len(m.Guest.Volumes) > 0 {
		inst, _, err := a.b.Instance(name)
		if err != nil {
			return err
		}
		changes, err := a.vzReconcileVolumes(inst, m.Guest.Volumes, false)
		for _, ch := range changes {
			note("%s", ch)
		}
		if err != nil {
			return fmt.Errorf("volumes: %w", err)
		}
	}
	return nil
}

// vzReconcile is apply bringing an existing VM to its manifest, on a Mac.
func (a *app) vzReconcile(m *manifest.Manifest) ([]string, error) {
	name := m.Guest.Name
	inst, _, err := a.b.Instance(name)
	if err != nil {
		return nil, fmt.Errorf("no instance %s", name)
	}
	if err := macManifestCheck(m); err != nil {
		return nil, err
	}
	if err := macOSGuestCheck(a.vmOS(name), name+" ("+m.Path+")", len(m.Guest.Volumes), m.Proxied()); err != nil {
		return nil, err
	}
	want, err := desired(m)
	if err != nil {
		return nil, err
	}
	changes, err := a.reconcileRecord(m, inst, want)
	if err != nil {
		return changes, err
	}
	if inst, _, err = a.b.Instance(name); err != nil {
		return changes, err
	}
	netChanges, err := a.vzReconcileNetwork(inst, m.Guest.Network == manifest.NetworkNone, false)
	changes = append(changes, netChanges...)
	if err != nil {
		return changes, err
	}
	proxyChanges, err := a.vzReconcileProxy(inst, m.Proxied(), false)
	changes = append(changes, proxyChanges...)
	if err != nil {
		return changes, err
	}
	if inst.Running() && inst.Config[portsKey] != want[portsKey] {
		changes = append(changes, "note: the published ports change at the next start:  rig restart "+name)
	}
	if inst, _, err = a.b.Instance(name); err != nil {
		return changes, err
	}
	volChanges, err := a.vzReconcileVolumes(inst, m.Guest.Volumes, false)
	changes = append(changes, volChanges...)
	if err != nil {
		return changes, fmt.Errorf("volumes: %w", err)
	}
	if inst.Config[imageKey] != "" && inst.Config[imageKey] != want[imageKey] {
		changes = append(changes, "note: the image changed to "+want[imageKey]+"; a VM keeps the disk it was made with, so this takes a new one:  rig delete -f "+m.Path+" && rig apply -f "+m.Path)
	}
	return changes, nil
}

// vzDrift is what apply --dry-run reports on a Mac.
func (a *app) vzDrift(inst *incus.Instance, m *manifest.Manifest) ([]string, error) {
	if err := macManifestCheck(m); err != nil {
		return nil, err
	}
	want, err := desired(m)
	if err != nil {
		return nil, err
	}
	drift := configDrift(inst, want)
	netDrift, err := a.vzReconcileNetwork(inst, m.Guest.Network == manifest.NetworkNone, true)
	if err != nil {
		return nil, err
	}
	drift = append(drift, netDrift...)
	proxyDrift, err := a.vzReconcileProxy(inst, m.Proxied(), true)
	if err != nil {
		return nil, err
	}
	drift = append(drift, proxyDrift...)
	volDrift, err := a.vzReconcileVolumes(inst, m.Guest.Volumes, true)
	if err != nil {
		return nil, err
	}
	return append(drift, volDrift...), nil
}

// vzReconcileProxy gives a VM that proxies credentials the port of its
// proxy, recorded on it, the lowest no other VM holds; and takes it from one
// that proxies nothing. It is the Mac's proxy NIC: every guest here has the
// same address, so the port cannot follow from it. A running VM's holder
// relays the port it started with, so a new one waits for a restart.
func (a *app) vzReconcileProxy(inst *incus.Instance, proxied, dryRun bool) ([]string, error) {
	have := inst.Config[vz.ProxyPortKey]
	if proxied == (have != "") {
		return nil, nil
	}
	var change, value string
	if !proxied {
		change = vz.ProxyPortKey + ": " + have + " -> <unset> (no proxied credentials)"
	} else {
		instances, err := a.b.Instances()
		if err != nil {
			return nil, err
		}
		used := map[int]bool{}
		for _, other := range instances {
			if p, err := strconv.Atoi(other.Config[vz.ProxyPortKey]); err == nil && other.Name != inst.Name {
				used[p] = true
			}
		}
		port, err := proxy.AllocatePort(used)
		if err != nil {
			return nil, err
		}
		value = strconv.Itoa(port)
		change = fmt.Sprintf("%s: <unset> -> %d (the guest reaches its proxy at %s:%d, which its holder relays to the proxy's Unix socket here)",
			vz.ProxyPortKey, port, vz.Gateway, port)
		if inst.Running() {
			change += " (" + inst.Name + " is running; its holder relays the port from its next start:  rig restart " + inst.Name + ")"
		}
	}
	if dryRun {
		return []string{change}, nil
	}
	if err := a.b.SetConfigKey(inst.Name, vz.ProxyPortKey, value); err != nil {
		return nil, err
	}
	return []string{change}, nil
}

// vzReconcileNetwork gives the VM its one NIC, or takes it away for
// network: none. The holder reads it at the next start.
func (a *app) vzReconcileNetwork(inst *incus.Instance, none, dryRun bool) ([]string, error) {
	_, has := inst.Devices["eth0"]
	if has != none {
		return nil, nil
	}
	devs := map[string]incus.Device{}
	for k, d := range inst.Devices {
		devs[k] = d
	}
	change := "give it its network back (eth0)"
	if none {
		delete(devs, "eth0")
		change = "take its network away (network: none)"
	} else {
		devs["eth0"] = vz.NIC()
	}
	if inst.Running() {
		change += " (deferred: " + inst.Name + " is running; takes effect at the next start)"
	}
	if dryRun {
		return []string{change}, nil
	}
	return []string{change}, a.vz.S.SetDevices(inst.Name, devs)
}

// vzReconcileVolumes makes each declared volume that does not exist yet and
// mounts exactly the declared ones, as volumes.Reconcile does on Incus.
func (a *app) vzReconcileVolumes(inst *incus.Instance, vols []manifest.Volume, dryRun bool) ([]string, error) {
	var changes []string
	for _, v := range vols {
		if a.vz.S.VolumeExists(v.Name) {
			continue
		}
		var size int64
		detail := ""
		if v.Size != "" {
			n, err := vz.ParseSize(v.Size)
			if err != nil {
				return changes, fmt.Errorf("volume %s: %w", v.Name, err)
			}
			size = n
			detail += ", " + v.Size
		}
		if v.Owner != "" {
			detail += ", owned by " + v.Owner
		}
		changes = append(changes, fmt.Sprintf("create volume %s%s", v.Name, detail))
		if !dryRun {
			if err := a.vz.S.CreateVolume(v.Name, size, v.Owner); err != nil {
				return changes, fmt.Errorf("creating volume %s: %w", v.Name, err)
			}
		}
	}
	devs, devChanges := volumes.Plan(inst, vols, "vz")
	changes = append(changes, devChanges...)
	if len(devChanges) == 0 || dryRun {
		return changes, nil
	}
	if inst.Running() {
		return changes, fmt.Errorf("%s is running; its volumes are changed while it is stopped.\n  rig stop %s, then rig apply -f again", inst.Name, inst.Name)
	}
	return changes, a.vz.S.SetDevices(inst.Name, devs)
}

// vzStart is start on a Mac: the checks, the holder, and the rest of a
// start once the guest answers.
func (a *app) vzStart(name string, timeout time.Duration, wait bool) error {
	inst, _, err := a.b.Instance(name)
	if err != nil {
		return err
	}
	if inst.Running() {
		return fmt.Errorf("%s is running already", name)
	}
	if err := a.vz.Preflight(name, guestdbin.For); err != nil {
		return fmt.Errorf("%w\nNothing was started.", err)
	}
	if err := macOSGuestCheck(a.vmOS(name), name, recordedVolumes(inst), inst.Config[proxy.InstanceKey] != ""); err != nil {
		return fmt.Errorf("%w\nNothing was started.", err)
	}
	// Proxied credentials need witmproxy here and a port in the record:
	// found now, with the VM still stopped.
	if err := a.proxyPreflight(inst); err != nil {
		return fmt.Errorf("%w\nNothing was started.", err)
	}
	if recorded, err := recordedPorts(inst); err != nil {
		return err
	} else {
		for _, p := range recorded {
			if err := portsFree(p); err != nil {
				return fmt.Errorf("published port %s: %w\nNothing was started.", p.String(), err)
			}
		}
	}
	if fwds, err := recordedForwards(inst); err == nil {
		for _, p := range fwds {
			if err := vz.PortFree("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p))); err != nil {
				return fmt.Errorf("forward %d: 127.0.0.1:%d is in use here: %w\nNothing was started.", p, p, err)
			}
		}
	}
	note("starting %s", name)
	if err := a.vz.Start(name, time.Minute); err != nil {
		return err
	}
	if !wait {
		return nil
	}
	if err := a.b.WaitAgent(name, timeout); err != nil {
		note("WARNING: %v", err)
		note("         Look at:  rig logs %s", name)
		return err
	}
	if len(inst.NICs()) == 0 {
		note("%s is up; it has no network device, so there is no address to wait for", name)
	} else if addr, err := a.b.WaitAddress(name, timeout); err != nil {
		note("WARNING: %v", err)
	} else {
		note("up at %s (its network is its own; this host reaches it through rig)", addr)
	}
	if fwds, _ := recordedForwards(inst); len(fwds) > 0 {
		note("forwarding %s from 127.0.0.1 here to the guest, until it stops", joinInts(fwds))
	}
	envFile := inst.Config[creds.InstanceKey]
	if envFile == "" {
		return nil
	}
	if _, statErr := os.Stat(envFile); statErr != nil {
		note("WARNING: %s expects credentials at %s, which is missing.", name, envFile)
		note("         The guest started without them.")
		return nil
	}
	n, err := a.injectCredentials(name, envFile)
	if err != nil {
		return err
	}
	note("injected %d credential(s) into %s (tmpfs; gone on stop)", n, a.credsPath(name))
	return nil
}

// portsFree checks this host can listen where a published port goes.
func portsFree(p manifest.Port) error {
	host := p.HostIP
	if host == "" {
		ip, err := defaultRouteIP()
		if err != nil {
			return err
		}
		host = ip
	}
	lo, hi, isRange := strings.Cut(p.Published, "-")
	first, err := strconv.Atoi(lo)
	if err != nil {
		return err
	}
	last := first
	if isRange {
		if last, err = strconv.Atoi(hi); err != nil {
			return err
		}
	}
	for port := first; port <= last; port++ {
		if err := vz.PortFree(p.Protocol, net.JoinHostPort(host, strconv.Itoa(port))); err != nil {
			return err
		}
	}
	return nil
}

func defaultRouteIP() (string, error) {
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9})
	if err != nil {
		return "", fmt.Errorf("this host has no default route to publish a port on: %w", err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

func joinInts(ns []int) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}

// vzStop is stop on a Mac. There is nothing of this host's to hand back.
func (a *app) vzStop(name string, timeout time.Duration, force bool) error {
	inst, _, err := a.b.Instance(name)
	if err != nil {
		return err
	}
	if inst.Stopped() {
		note("%s is stopped", name)
		return nil
	}
	if force {
		note("stopping %s now (--force: the guest is not asked)", name)
	} else {
		note("asking %s to shut down (up to %s, then the plug is pulled)", name, timeout)
	}
	if err := a.vz.Stop(name, timeout, force); err != nil {
		return err
	}
	note("stopped %s", name)
	// Its credentials leave the proxy with it; the next start puts them back.
	if inst, _, err := a.b.Instance(name); err == nil {
		a.proxyRevoke(inst)
	}
	return nil
}

// vzRemove deletes a stopped VM and its disk, and its volumes only when
// asked.
func (a *app) vzRemove(inst *incus.Instance, dropVolumes bool) error {
	name := inst.Name
	if a.vmOS(name) == vz.OSMacOS {
		note("deleting %s and its disk", name)
	} else {
		note("deleting %s and its disk (including /work)", name)
	}
	if err := a.vz.Delete(name); err != nil {
		return err
	}
	note("deleted %s", name)
	a.proxyRemove(inst)
	for _, v := range volumes.Held(inst) {
		if !dropVolumes {
			note("kept volume %s (it outlives the VM; a new VM's manifest can mount it again)", v)
			continue
		}
		if err := a.vz.S.DeleteVolume(v); err != nil {
			note("WARNING: could not delete volume %s: %v", v, err)
			continue
		}
		note("deleted volume %s and everything on it", v)
	}
	return nil
}

// vzDoctor is doctor on a Mac: the record against this host, and the guest
// asked a few questions. It reports configuration; verify proves it.
func (a *app) vzDoctor(name, image string, named bool) error {
	inst, _, err := a.b.Instance(name)
	if err != nil {
		return err
	}
	image = driftAlias(inst.Config[imageKey], image, named)
	failed := 0
	check := func(label string, ok bool, detail string) {
		status := "ok  "
		if !ok {
			status = "FAIL"
			failed++
		}
		fmt.Printf("  %s  %-22s %s\n", status, label, detail)
	}
	info := func(label, detail string) { fmt.Printf("  note  %-22s %s\n", label, detail) }

	fmt.Printf("%s (%s, %s guest, Virtualization.framework)\n", name, strings.ToLower(inst.Status), inst.Config[vz.OSKey])
	if len(inst.NICs()) == 0 {
		check("network isolation", true, "no network device (network: none)")
	} else {
		check("network isolation", true, "its one NIC is the holder's userspace network, which refuses this host, the LAN and every private range; rig verify proves it")
	}
	exe, err := vz.Executable()
	if err == nil {
		err = vz.CheckSigned(exe)
	}
	check("signed to run VMs", err == nil, errText(err, vz.Entitlement))
	if im, err := a.vz.S.Image(image); err != nil {
		info("image", "no image "+image+" to compare against")
	} else if from := inst.Config[vz.BaseImageKey]; from == "" {
		info("image", "unknown: the VM records no base image")
	} else if from == im.Fingerprint {
		check("image", true, im.Short()+", current")
	} else {
		info("image", fmt.Sprintf("%.12s but %s is now %s (built %s)", from, image, im.Short(), firstNonEmpty(im.Properties[builtProp], "?")))
	}
	for dev, d := range inst.Devices {
		if !strings.HasPrefix(dev, "rig-vol-") {
			continue
		}
		v, err := a.vz.S.Volume(d["source"])
		check("volume "+d["source"], err == nil, errText(err, fmt.Sprintf("%s at %s", vz.FormatSize(v0(v)), d["path"])))
	}
	proxied := a.doctorProxy(inst, check, info)
	if !inst.Running() {
		if why := a.vz.LastExit(name); why != "" {
			info("last stop", why)
		}
		fmt.Println("  (stopped: nothing to ask the guest)")
	} else {
		st, _ := a.vz.S.State(name)
		if st.Detail != "" {
			check("guest agent", false, st.Detail)
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			in, err := a.vz.Guest(name).Info(ctx)
			cancel()
			check("guest agent", err == nil, errText(err, guestInfo(in)))
		}
		if st.Reboots > 0 {
			info("reboots", fmt.Sprintf("the guest has rebooted %d time(s) since it started; a panicked kernel reboots too (rig logs %s)", st.Reboots, name))
		}
		for _, p := range st.Ports {
			check("published port", true, p)
		}
		if len(st.Forwards) > 0 {
			info("forwards", "127.0.0.1:"+joinInts(st.Forwards)+" here, to the guest")
		}
		if inst.Config[creds.InstanceKey] != "" && st.Detail == "" {
			p := a.credsPath(name)
			_, err := a.b.Exec(name, "test -r "+p, incus.ExecOpts{Timeout: 15 * time.Second})
			check("credentials", err == nil, p)
		}
		if proxied != nil && st.Detail == "" {
			a.doctorProxyGuest(inst, proxied, check, info)
		}
	}
	if failed > 0 {
		return &exitCodeError{code: 1, msg: fmt.Sprintf("%d check(s) failed", failed)}
	}
	return nil
}

func v0(v *vz.Volume) int64 {
	if v == nil {
		return 0
	}
	return v.Size
}

func guestInfo(in *guestd.Info) string {
	if in == nil {
		return ""
	}
	return fmt.Sprintf("rig-guestd answers (protocol %d, %s/%s, %s)", in.Protocol, in.OS, in.Arch, firstNonEmpty(strings.Join(in.IPv4, " "), "no IPv4 address"))
}

// vzForwardsHeld says which forwards name's holder carries now.
func (a *app) vzForwardsHeld(name string) string {
	st, err := a.vz.S.State(name)
	if err != nil || st.State != vz.StateRunning {
		return "held by its holder from the next start"
	}
	if len(st.Forwards) == 0 {
		return "none held now: rig forward " + name + " --background"
	}
	return "its holder carries 127.0.0.1:" + joinInts(st.Forwards) + " until it stops"
}

// --- verify ---------------------------------------------------------------

// vzVerifier is verify on a Mac. The guest's traffic leaves through its
// holder, so the holder is what must reach a target for a block to mean
// anything, and its filter must have recorded refusing the guest.
func (a *app) vzVerifier(name string) *verify.Runner {
	r := &verify.Runner{
		C: a.b, Instance: name, ACL: "the holder's filter", Egress: vzEgress{a, name},
		// Every NIC is the holder's userspace network: there is nothing else
		// to attach a VM to.
		Isolation: func(*incus.Instance) ([]string, []string) { return nil, nil },
	}
	if inst, _, err := a.b.Instance(name); err == nil && len(inst.NICs()) > 0 {
		r.Bridge = vz.Gateway.String()
	}
	if rec, err := a.vz.S.Record(name); err == nil {
		r.GuestOS = rec.OS
	}
	r.Probe = func(m verify.Mechanism, ip string, port int) (verify.Reach, string) {
		return vzProbe(a.vz.Guest(name), m, ip, port)
	}
	return r
}

// vzProbe sends one of verify's probes from rig-guestd, in the guest: a
// connection, a query or an echo request made there, which leaves through
// the guest's own stack as any of its programs' would.
func vzProbe(g *guestd.Client, m verify.Mechanism, ip string, port int) (verify.Reach, string) {
	addr := ip
	switch m {
	case verify.TCP:
		addr = net.JoinHostPort(ip, strconv.Itoa(port))
	case verify.DNS:
		addr = net.JoinHostPort(ip, "53")
	}
	const wait = 4 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), wait+15*time.Second)
	defer cancel()
	ok, detail, err := g.Probe(ctx, guestd.ProbeRequest{Mech: string(m), Addr: addr, Timeout: wait})
	switch {
	case err != nil:
		return verify.Unknown, "rig-guestd: " + err.Error()
	case ok:
		return verify.Reachable, ""
	case detail == "no answer":
		return verify.Blocked, "no answer within " + wait.String()
	case detail == "refused", detail == "unreachable":
		return verify.Blocked, detail
	}
	// Anything else is the probe failing, not the network answering.
	return verify.Unknown, detail
}

type vzEgress struct {
	a    *app
	name string
}

func (e vzEgress) Reaches(m verify.Mechanism, ip string, port int) (bool, string) {
	addr := ip
	if m == verify.TCP {
		addr = net.JoinHostPort(ip, strconv.Itoa(port))
	}
	ok, why, err := e.a.vz.Reach(e.name, string(m), addr)
	if err != nil {
		return false, err.Error()
	}
	return ok, why
}

func (e vzEgress) Mark() (int, error) {
	_, last, err := e.a.vz.Denials(e.name, math.MaxInt32)
	return last, err
}

func (e vzEgress) Refused(mark int, m verify.Mechanism, ip string, port int) (bool, error) {
	ds, _, err := e.a.vz.Denials(e.name, mark)
	if err != nil {
		return false, err
	}
	proto, addr := "tcp", net.JoinHostPort(ip, strconv.Itoa(port))
	switch m {
	case verify.ICMP:
		proto, addr = "icmp", ip
	case verify.DNS:
		proto, addr = "udp", net.JoinHostPort(ip, "53")
	}
	for _, d := range ds {
		if d.Proto == proto && d.Addr == addr {
			return true, nil
		}
	}
	return false, nil
}

// --- images ---------------------------------------------------------------

// vzBuildImage builds a guest flake's Mac variant and imports it: the same
// definition an Incus host builds, booted by the framework instead
// (base/vz.nix). nix needs a Linux builder on a Mac to build it.
func (a *app) vzBuildImage(flake string, named bool, attr, alias string, keepPrevious bool) error {
	if _, err := materializeBase(); err != nil {
		return err
	}
	ref, err := flakeRef(flake, named)
	if err != nil {
		return err
	}
	installable := fmt.Sprintf("%s#nixosConfigurations.%s.vz.%s-linux.config.system.build.vzImage", ref, attr, vz.HostArch())
	note("building the disk (on this Mac's Linux builder; slow the first time)")
	out, err := nixBuild(installable)
	if err != nil {
		return fmt.Errorf("%w\n\nA Mac builds a Linux guest's image on a Linux builder. If nix has none:\n"+
			"  with nix-darwin:  nix.linux-builder.enable = true;  then darwin-rebuild switch\n"+
			"  without it:       nix run nixpkgs#darwin.linux-builder, listed in /etc/nix/machines\n"+
			"                    (the nixpkgs manual, \"darwin.linux-builder\")\n"+
			"A disk built elsewhere is imported with:\n"+
			"  rig image import --alias %s <disk.raw>", err, alias)
	}
	disk, err := findUnder(out, ".raw")
	if err != nil {
		return err
	}
	return a.vzImport(disk, vz.OSLinux, alias, keepPrevious, map[string]string{
		sourceProp: out,
		builtProp:  time.Now().UTC().Format(time.RFC3339),
		flakeProp:  ref + "#" + attr,
	})
}

// vzImport imports a Linux guest's disk under alias.
func (a *app) vzImport(disk, guestOS, alias string, keepPrevious bool, props map[string]string) error {
	return a.vzImportFiles(map[string]string{vz.DiskFile: disk}, guestOS, alias, keepPrevious, false, props)
}

// vzImportFiles imports an image's files under alias, unless alias holds
// that disk already; move takes them rather than cloning them.
func (a *app) vzImportFiles(files map[string]string, guestOS, alias string, keepPrevious, move bool, props map[string]string) error {
	disk := files[vz.DiskFile]
	note("fingerprinting %s (%s)", filepath.Base(disk), byteSize(fileSize(disk)))
	fp, err := vz.Fingerprint(disk)
	if err != nil {
		return err
	}
	if cur, err := a.vz.S.Image(alias); err == nil && cur.Fingerprint == fp {
		note("%s is already this build (%s)", alias, cur.Short())
		return a.vz.S.SetImageProperties(alias, props)
	}
	im, prev, err := a.vz.S.Import(vz.ImportOpts{Alias: alias, OS: guestOS, Architecture: vz.HostArch(),
		Files: files, Properties: props, KeepPrevious: keepPrevious, Move: move, Fingerprint: fp})
	if err != nil {
		return err
	}
	note("%s -> %s", alias, im.Short())
	if prev != nil {
		if keepPrevious {
			note("previous image %s kept as %s-%s", prev.Short(), alias, prev.Short())
		} else {
			note("deleted the previous image %s", prev.Short())
		}
	}
	note("VMs created from now on use this image; existing ones keep theirs")
	return nil
}

func (a *app) vzImageList() error {
	images, err := a.vz.S.Images()
	if err != nil {
		return err
	}
	if len(images) == 0 {
		fmt.Println("no images. Build one with `rig image build`.")
		return nil
	}
	fmt.Printf("  %-14s %-24s %-7s %-10s %s\n", "FINGERPRINT", "ALIAS", "SYSTEM", "SIZE", "BUILT")
	for _, im := range images {
		built := firstNonEmpty(im.Properties[builtProp], "imported "+im.Created.Local().Format(time.DateOnly))
		fmt.Printf("  %-14s %-24s %-7s %-10s %s\n", im.Short(), im.Alias, im.OS, byteSize(im.Size), built)
	}
	return nil
}

// errNotMac refuses what only a Mac with Apple silicon does.
func errNotMac(what string) error {
	return fmt.Errorf("%s is for a Mac with Apple silicon, whose Virtualization.framework runs macOS guests", what)
}

func (a *app) imageImportCmd() *cobra.Command {
	var alias, guestOS, aux, hw string
	var keepPrevious bool
	cmd := &cobra.Command{
		Use:   "import <disk>",
		Short: "Import a guest disk built elsewhere (a Mac's backend)",
		Long: "Imports a raw guest disk under an alias: the system.build.vzImage of a\n" +
			"guest flake, built on another machine or a builder rig does not drive.\n" +
			"An alias that holds the same disk already is left as it is.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !a.onMac() {
				return errors.New("rig image import is for a Mac's backend; on Incus, rig image build imports what it builds")
			}
			abs, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			switch guestOS {
			case vz.OSLinux:
				if aux != "" || hw != "" {
					return errors.New("--aux and --hardware-model are a macOS disk's")
				}
			case vz.OSMacOS:
				if aux == "" || hw == "" {
					return errors.New("a macOS disk comes with its auxiliary storage and hardware model: --aux and --hardware-model")
				}
				if !cmd.Flags().Changed("alias") {
					alias = macOSImage
				}
				return a.vzImportMacOS(abs, aux, hw, alias, keepPrevious)
			default:
				return fmt.Errorf("--os %s: a guest's system is %s or %s", guestOS, vz.OSLinux, vz.OSMacOS)
			}
			return a.vzImport(abs, guestOS, alias, keepPrevious, map[string]string{sourceProp: abs})
		},
	}
	cmd.Flags().StringVar(&alias, "alias", envOr("RIG_IMAGE", defaultImage), "alias to point at it")
	cmd.Flags().StringVar(&guestOS, "os", vz.OSLinux, "the guest's system: linux, or macos for an installed macOS disk")
	cmd.Flags().StringVar(&aux, "aux", "", "with --os macos: the disk's auxiliary storage")
	cmd.Flags().StringVar(&hw, "hardware-model", "", "with --os macos: the disk's hardware model")
	cmd.Flags().BoolVar(&keepPrevious, "keep-previous", false, "keep the image the alias pointed at before")
	return cmd
}

func (a *app) imageRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <alias>",
		Short: "Delete an image (VMs made from it keep their disks)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if !a.onMac() {
				return errors.New("rig image rm is for a Mac's backend so far")
			}
			im, err := a.vz.S.Image(args[0])
			if err != nil {
				return err
			}
			if err := a.vz.S.DeleteImage(args[0]); err != nil {
				return err
			}
			note("deleted image %s (%s); VMs made from it keep their disks", args[0], im.Short())
			return nil
		},
	}
}

// --- forwards -------------------------------------------------------------

// vzForward is forward on a Mac. The holder carries the ports itself, so a
// background forward lasts exactly as long as the VM; a foreground one is
// carried by this process, through the holder, until interrupted.
func (a *app) vzForward(name string, ports []int, hostPort int, toGuest, stopIt, background bool) error {
	if toGuest {
		return errors.New("--to-guest is not on a Mac yet: a guest reaches no port of this host")
	}
	if stopIt {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := a.vz.S.Call(ctx, name, vz.Request{Op: "unforward", Ports: ports}); err != nil {
			return err
		}
		if len(ports) == 0 {
			note("%s's forwards are released", name)
		} else {
			note("no longer forwarding %s", joinInts(ports))
		}
		return nil
	}
	if background {
		if hostPort != 0 {
			return errors.New("--host-port is for a forward held in the foreground; one in the background keeps the guest's port number")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := a.vz.S.Call(ctx, name, vz.Request{Op: "forward", Ports: ports})
		if err != nil {
			return err
		}
		note("%s's holder forwards 127.0.0.1:%s to the guest until it stops", name, joinInts(resp.Forwards))
		return nil
	}
	var lns []net.Listener
	for _, p := range ports {
		local := p
		if hostPort != 0 {
			local = hostPort
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(local)))
		if err != nil {
			for _, l := range lns {
				l.Close()
			}
			return err
		}
		lns = append(lns, ln)
		note("forwarding 127.0.0.1:%d here to port %d in %s; Ctrl-C ends it", local, p, name)
		go func(ln net.Listener, p int) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					g, err := a.vz.Guest(name).DialGuest(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
					cancel()
					if err != nil {
						note("port %d: %v", p, err)
						return
					}
					defer g.Close()
					done := make(chan struct{})
					go func() {
						_, _ = io.Copy(c, g)
						// The guest's side is done: say so, or a client
						// waiting for the end waits for ever.
						if tc, ok := c.(*net.TCPConn); ok {
							_ = tc.CloseWrite()
						}
						close(done)
					}()
					_, _ = io.Copy(g, c)
					// The client sends no more; its answer may still be
					// coming. An older rig-guestd cannot be told so.
					if cw, ok := g.(interface{ CloseWrite() error }); !ok || cw.CloseWrite() != nil {
						g.Close()
					}
					<-done
				}()
			}
		}(ln, p)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	<-sig
	for _, l := range lns {
		l.Close()
	}
	return nil
}
