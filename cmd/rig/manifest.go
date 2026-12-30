package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/tbrockman/rig/internal/agent"
	"github.com/tbrockman/rig/internal/cpuset"
	"github.com/tbrockman/rig/internal/creds"
	"github.com/tbrockman/rig/internal/devices"
	"github.com/tbrockman/rig/internal/hostdev"
	"github.com/tbrockman/rig/internal/incus"
	"github.com/tbrockman/rig/internal/manifest"
	"github.com/tbrockman/rig/internal/policy"
	"github.com/tbrockman/rig/internal/ports"
	"github.com/tbrockman/rig/internal/proxy"
	"github.com/tbrockman/rig/internal/volumes"
)

// The manifest is declared intent; Incus is what is true. These helpers turn
// one into the other and report where they differ. Nothing here is the only
// copy of anything: what `rig apply -f` reads from the file it records on the
// instance, so every later verb works from Incus alone and the file is
// consulted again only to reconcile or to report drift.

// manifestKey records the file an instance was made from, so `rig doctor` can
// find it without being told. portsKey records the published ports, as the
// manifest's list in JSON, so the network reconciliation has the intent to
// hand; forwardsKey the ports rig start carries over vsock, the same way.
// agentKey records guest.agent's long form, as JSON with the prompt file
// made absolute, which `rig agent start` reads as its defaults and `rig
// agent watch` for its budgets and thresholds; empty when the file gives
// only a harness name, which agent.HarnessKey records on its own.
const (
	manifestKey = "user.rig.manifest"
	portsKey    = "user.rig.ports"
	forwardsKey = "user.rig.forwards"
	agentKey    = "user.rig.agent.manifest"
)

// desired is the instance config a manifest asks for: every key rig records,
// plus the limits Incus enforces. Diffing this against an instance's config is
// what both `apply -f` and `doctor` do.
func desired(m *manifest.Manifest) (map[string]string, error) {
	absEnv, err := absEnvFile(m.Resolve(m.Guest.EnvFile))
	if err != nil {
		return nil, err
	}
	var decls []devices.Decl
	for _, n := range m.Wanted() {
		decls = append(decls, devices.FromManifest(n))
	}
	ports, _ := json.Marshal(portStrings(m))
	cfg := map[string]string{
		managedKey:         "true",
		imageKey:           m.ImageAlias(),
		devices.DevicesKey: devices.Encode(decls),
		manifestKey:        m.Path,
		portsKey:           string(ports),
		forwardsKey:        encodeForwards(m.Guest.Forwards),
		// Always present, empty when unasked: removing the line from the file
		// must read as drift, not as nothing to say.
		inputKey: m.Guest.Input,
		// Empty is the default harness; the agent verbs read it that way.
		agent.HarnessKey: m.AgentHarness(),
		agentKey:         encodeAgent(m.ResolvedAgent()),
	}
	var credentials map[string][]string
	if m.Guest.Proxy != nil {
		credentials = m.Guest.Proxy.Credentials
	}
	cfg[proxy.InstanceKey] = proxy.Encode(credentials)
	// Always present, like input: an egress line removed must read as drift.
	cfg[proxy.EgressKey] = m.ProxyEgress()
	if absEnv != "" {
		cfg[creds.InstanceKey] = absEnv
	}
	if limit := m.Guest.CPUs.Limit(); limit != "" {
		cfg["limits.cpu"] = limit
	}
	if m.Guest.Memory != "" {
		cfg["limits.memory"] = m.Guest.Memory
	}
	return cfg, nil
}

// encodeForwards is the forwards list for the record, "" for none.
func encodeForwards(ports []int) string {
	if len(ports) == 0 {
		return ""
	}
	b, _ := json.Marshal(ports)
	return string(b)
}

// recordedForwards reads the ports rig start carries over vsock back out of
// the record.
func recordedForwards(inst *incus.Instance) ([]int, error) {
	raw := inst.Config[forwardsKey]
	if raw == "" {
		return nil, nil
	}
	var ports []int
	if err := json.Unmarshal([]byte(raw), &ports); err != nil {
		return nil, fmt.Errorf("%s on %s is not a port list: %w", forwardsKey, inst.Name, err)
	}
	return ports, nil
}

// encodeAgent is guest.agent's long form for the record: "" when the file
// says nothing beyond a harness name, which has a key of its own.
func encodeAgent(a manifest.Agent) string {
	a.Harness = ""
	if a.IsZero() {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

// recordedAgent reads guest.agent's long form back out of the record; the
// zero value when the manifest gave none.
func recordedAgent(inst *incus.Instance) (manifest.Agent, error) {
	raw := inst.Config[agentKey]
	if raw == "" {
		return manifest.Agent{}, nil
	}
	var a manifest.Agent
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return a, fmt.Errorf("%s on %s is not an agent record: %w", agentKey, inst.Name, err)
	}
	a.Harness = inst.Config[agent.HarnessKey]
	return a, nil
}

func portStrings(m *manifest.Manifest) []string {
	out := make([]string, 0, len(m.Guest.Ports))
	for _, p := range m.Guest.Ports {
		out = append(out, p.String())
	}
	return out
}

// configDrift lists the keys where an instance differs from what its manifest
// asks for, as "key: have -> want" lines.
func configDrift(inst *incus.Instance, want map[string]string) []string {
	var out []string
	for _, key := range sortedKeys(want) {
		if key == manifestKey {
			continue // the file naming itself is not drift
		}
		have := inst.Config[key]
		if have == want[key] {
			continue
		}
		if have == "" {
			have = "<unset>"
		}
		out = append(out, fmt.Sprintf("%s: %s -> %s", key, have, firstNonEmpty(want[key], "<unset>")))
	}
	return out
}

// ensureImage makes the manifest's image exist: a `flake:` is built when its
// alias is missing, an `image:` has to be there already.
func (a *app) ensureImage(m *manifest.Manifest) error {
	alias := m.ImageAlias()
	if a.imageExists(alias) {
		return nil
	}
	if m.Guest.Flake == "" {
		hint := "rig image build --alias " + alias
		if a.onMac() {
			hint = buildHint(alias)
		}
		return fmt.Errorf("no such image: %s\n  Build it:  %s", alias, hint)
	}
	ref, attr := m.FlakeRef()
	note("no image %s yet; building it from %s#%s", alias, ref, attr)
	return a.buildImage(ref, true, attr, alias, false)
}

// newFromManifest creates the instance the file describes.
func (a *app) newFromManifest(m *manifest.Manifest, profile string) error {
	if a.onMac() {
		return a.vzNewFromManifest(m)
	}
	name := m.Guest.Name
	if a.b.Exists(name) {
		return fmt.Errorf("%s already exists", name)
	}
	if err := checkCPUs(m); err != nil {
		return err
	}
	if err := a.ensureImage(m); err != nil {
		return err
	}
	config, err := desired(m)
	if err != nil {
		return err
	}
	// CreateVM sets the limits from CreateOpts; the config map is for what
	// rig records. Passing both is harmless and keeps one source.
	if err := a.c.CreateVM(incus.CreateOpts{
		Name: name, Image: m.ImageAlias(), Profile: profile,
		CPUs: m.Guest.CPUs.Count, CPUSet: m.Guest.CPUs.Set, Memory: m.Guest.Memory, DiskSize: m.Guest.Disk, Config: config,
	}); err != nil {
		return err
	}
	if m.Guest.Network == manifest.NetworkNone || m.Proxied() {
		inst, _, err := a.b.Instance(name)
		if err != nil {
			return err
		}
		changes, err := a.reconcileNetwork(inst, m.Guest.Network == manifest.NetworkNone, m.Proxied(), false)
		for _, ch := range changes {
			note("%s", ch)
		}
		if err != nil {
			return fmt.Errorf("network devices: %w", err)
		}
	}
	if len(m.Guest.Volumes) > 0 {
		inst, _, err := a.b.Instance(name)
		if err != nil {
			return err
		}
		changes, err := volumes.Reconcile(a.c, inst, m.Guest.Volumes, false)
		for _, ch := range changes {
			note("%s", ch)
		}
		if err != nil {
			return fmt.Errorf("volumes: %w", err)
		}
	}
	if len(m.Guest.Ports) > 0 {
		inst, _, err := a.b.Instance(name)
		if err != nil {
			return err
		}
		changes, err := ports.Reconcile(a.c, a.cfg.ACL, inst, m.Guest.Ports, false)
		for _, ch := range changes {
			note("%s", ch)
		}
		if err != nil {
			return fmt.Errorf("publishing ports: %w", err)
		}
	}
	return nil
}

// reconcileManifest brings an existing instance's record to the file. Limits
// on a running VM are recorded but take effect at the next start, and the
// caller is told so.
// reconcileRecord brings the record's keys to what the manifest wants, and
// says what a running VM takes only at its next start. Both backends keep
// the same record, so this is apply's part that does not depend on which.
func (a *app) reconcileRecord(m *manifest.Manifest, inst *incus.Instance, want map[string]string) ([]string, error) {
	name := m.Guest.Name
	var changes []string
	for _, key := range sortedKeys(want) {
		// The image a VM was made from is a fact about its disk, which apply
		// never replaces; recording the file's would make doctor measure the
		// old disk against the new image. The note below says what to do.
		if inst.Config[key] == want[key] || key == imageKey {
			continue
		}
		if inst.Running() && strings.HasPrefix(key, "limits.") && !a.onMac() {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s (deferred: %s is running; takes effect at the next start)",
				key, firstNonEmpty(inst.Config[key], "<unset>"), want[key], name))
			continue
		}
		if err := a.b.SetConfigKey(name, key, want[key]); err != nil {
			return changes, err
		}
		change := key + ": " + firstNonEmpty(inst.Config[key], "<unset>") + " -> " + firstNonEmpty(want[key], "<unset>")
		// A Mac's holder reads the limits when it starts the VM, so the
		// record can take them now.
		if inst.Running() && strings.HasPrefix(key, "limits.") {
			change += " (" + name + " is running; takes effect at the next start)"
		}
		changes = append(changes, change)
	}
	if inst.Running() && inst.Config[devices.DevicesKey] != want[devices.DevicesKey] {
		changes = append(changes, "note: a running VM keeps the devices it started with; rig restart "+name+" to hand it the new set")
	}
	if inst.Running() && (inst.Config[proxy.InstanceKey] != want[proxy.InstanceKey] || inst.Config[proxy.EgressKey] != want[proxy.EgressKey]) {
		changes = append(changes, "note: the proxied credentials or the proxy's egress changed; the guest gets the new set at its next start, or now with:  rig creds "+name+" "+firstNonEmpty(want[creds.InstanceKey], "<env-file>"))
	}
	if inst.Running() && inst.Config[inputKey] != want[inputKey] {
		if want[inputKey] == manifest.InputHost {
			changes = append(changes, "note: input is lent from the next start; for this run:  rig host input "+name+" --background")
		} else if inputActive(name) {
			changes = append(changes, "note: input stays lent until "+name+" stops; sooner:  rig host input "+name+" --stop")
		}
	}
	// The file's agent settings are the defaults a start reads, under what a
	// start recorded from its flags. When the file changes, the record from
	// the last start is cleared, so the next bare start reads the file rather
	// than a flag resolved against the old one.
	if inst.Config[agentKey] != want[agentKey] {
		clear := map[string]string{}
		for _, flag := range agent.OptionFlags {
			if inst.Config[agent.OptionKey(flag)] != "" {
				clear[agent.OptionKey(flag)] = ""
			}
		}
		if len(clear) > 0 {
			if err := a.b.SetConfigKeys(name, clear); err != nil {
				return changes, err
			}
			changes = append(changes, "note: guest.agent changed, so the options recorded by the last rig agent start are cleared; the next start reads the file")
		}
		if inst.Running() && inst.Config[agent.SessionKey] != "" {
			changes = append(changes, "note: a running agent keeps the settings it started with (model, timeouts, the hours, tokens and restarts budgets); rig agent stop "+name+" && rig agent start "+name+" applies the file's. rig agent watch takes budgets.usage and watch: at its next poll")
		}
	}
	if inst.Running() && inst.Config[forwardsKey] != want[forwardsKey] {
		changes = append(changes, "note: the forwards are held from the next start; for this run:  rig forward "+name+" --background")
	}
	return changes, nil
}

func (a *app) reconcileManifest(m *manifest.Manifest) ([]string, error) {
	if a.onMac() {
		return a.vzReconcile(m)
	}
	name := m.Guest.Name
	inst, _, err := a.b.Instance(name)
	if err != nil {
		return nil, fmt.Errorf("no instance %s", name)
	}
	if err := checkCPUs(m); err != nil {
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
	// The network device and the ports, in an order that matters. A mask is
	// lifted before ports are published, because they need the NIC back; it
	// is put on after ports are withdrawn, because withdrawing them removes
	// their NIC override and per-instance ACL, which masking first would leave
	// behind with nothing attached.
	none := m.Guest.Network == manifest.NetworkNone
	if !none {
		if inst, _, err = a.b.Instance(name); err != nil {
			return changes, err
		}
		netChanges, err := a.reconcileNetwork(inst, false, m.Proxied(), false)
		changes = append(changes, netChanges...)
		if err != nil {
			return changes, err
		}
	}
	// Ports are reconciled from the file directly, not from the record just
	// written: the record is for later verbs, and this is the verb with the
	// file in hand.
	inst, _, err = a.b.Instance(name)
	if err != nil {
		return changes, err
	}
	portChanges, err := ports.Reconcile(a.c, a.cfg.ACL, inst, m.Guest.Ports, false)
	changes = append(changes, portChanges...)
	if err != nil {
		return changes, fmt.Errorf("publishing ports: %w", err)
	}
	if none {
		if inst, _, err = a.b.Instance(name); err != nil {
			return changes, err
		}
		netChanges, err := a.reconcileNetwork(inst, true, false, false)
		changes = append(changes, netChanges...)
		if err != nil {
			return changes, err
		}
	}
	if inst, _, err = a.b.Instance(name); err != nil {
		return changes, err
	}
	volChanges, err := volumes.Reconcile(a.c, inst, m.Guest.Volumes, false)
	changes = append(changes, volChanges...)
	if err != nil {
		return changes, fmt.Errorf("volumes: %w", err)
	}
	if inst.Config[imageKey] != "" && inst.Config[imageKey] != want[imageKey] {
		changes = append(changes, "note: the image changed to "+want[imageKey]+"; a VM keeps the disk it was made with, so this takes a new one:  rig delete -f "+m.Path+" && rig apply -f "+m.Path)
	}
	return changes, nil
}

// recordedPorts reads the ports an instance was given back out of its record.
func recordedPorts(inst *incus.Instance) ([]manifest.Port, error) {
	raw := inst.Config[portsKey]
	if raw == "" {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("%s on %s is not a port list: %w", portsKey, inst.Name, err)
	}
	return ports.Parse(list)
}

// loadRecordedManifest returns the manifest an instance was made from, when it
// still exists where it was recorded. A missing file is reported, not fatal:
// the instance is complete without it.
func loadRecordedManifest(inst *incus.Instance) (*manifest.Manifest, string) {
	path := inst.Config[manifestKey]
	if path == "" {
		return nil, ""
	}
	if _, err := os.Stat(path); err != nil {
		return nil, path + " (missing)"
	}
	m, err := manifest.Load(path)
	if err != nil {
		return nil, path + " (" + err.Error() + ")"
	}
	return m, path
}

// --- handing devices back -------------------------------------------------

// spec turns a recorded recipe into the host-side routine's input.
func spec(pci string, r *devices.Return) hostdev.Spec {
	s := hostdev.Spec{PCI: pci}
	if r != nil {
		s.Modules, s.Reset, s.Alive, s.Unit = r.Modules, r.Reset, r.Alive, r.Unit
	}
	return s
}

// returnDetached hands each detached exclusive device back to the host by its
// recipe. Devices without one are left parked on vfio-pci, which is the right
// place for hardware the host never uses itself. Needs root for the sysfs
// writes, so each return re-execs under sudo unless already root; a failure
// is reported with the exact command to run, because the VM is stopped and
// the device detached either way.
func returnDetached(detached []devices.Detached) error {
	var failed []string
	for _, d := range detached {
		switch {
		case !manifest.Exclusive(d.Kind):
			continue
		case d.Return == nil:
			note("%s (%s) stays parked on vfio-pci: no return recipe recorded", d.Name, d.Address)
			continue
		}
		// Already back, by Incus's own rebind, and nothing else in the recipe
		// to do: asking for root here would only produce a prompt, or, without
		// a terminal, a failure report for a device that did return.
		if drv, ok := hostdev.Back(d.Address, d.Return.Alive); ok && d.Return.Unit == "" {
			note("%s (%s) is already back on %s", d.Name, d.Address, drv)
			continue
		}
		s := spec(d.Address, d.Return)
		var err error
		if os.Geteuid() == 0 {
			err = s.Return()
		} else {
			err = elevate(returnArgs(s))
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%s): %v", d.Name, d.Address, err))
			continue
		}
		note("returned %s (%s) to the host", d.Name, d.Address)
	}
	if len(failed) > 0 {
		return fmt.Errorf("stopped and detached, but not every device made it back to the host:\n  %s\n"+
			"Run the printed sudo command by hand, or `rig host desktop` for the card.", strings.Join(failed, "\n  "))
	}
	return nil
}

// freeWanted stops the host unit of every device the instance is about to
// claim, when one is declared and running. The converse of returnDetached.
func freeWanted(wanted []devices.Decl) error {
	for _, d := range wanted {
		if d.Return == nil || d.Return.Unit == "" {
			continue
		}
		s := spec(d.PCI, d.Return)
		if !s.UnitActive() {
			continue
		}
		// As the invoking user we can read that user's own processes, which
		// is exactly whose session is about to end. After sudo it would be
		// too late to matter and no more accurate.
		if holders := s.Holders(); len(holders) > 0 {
			fmt.Fprintf(os.Stderr, "these hold %s and will lose it when %s stops:\n", d.PCI, d.Return.Unit)
			for _, h := range holders {
				fmt.Fprintf(os.Stderr, "  %s\n", h)
			}
		}
		var err error
		if os.Geteuid() == 0 {
			err = s.Free()
		} else {
			err = elevate(freeArgs(s))
		}
		if err != nil {
			return fmt.Errorf("freeing %s for %s: %w", d.PCI, d.Name, err)
		}
	}
	return nil
}

// parkClaimed is what devices.Start runs between the claim and the start: it
// parks each claimed device whose recipe resets it on vfio-pci. Incus hands a
// device back at stop to the driver it had at start, unreset, so a device
// taken from its host driver would skip the reset its recipe asks for. After
// the claim, because the claim is what checks the device at each address is
// the one declared: nothing is unbound on the strength of a stale address.
func parkClaimed(kill bool) func([]devices.Decl) error {
	return func(claimed []devices.Decl) error {
		for _, d := range claimed {
			if !d.Exclusive() || d.Return == nil || !d.Return.Reset {
				continue
			}
			s := spec(d.PCI, d.Return)
			// Still parked from before, as rig restart leaves it: nothing to
			// ask root for.
			if s.Parked() {
				continue
			}
			var err error
			if os.Geteuid() == 0 {
				err = s.Park(kill)
			} else {
				err = elevate(parkArgs(s.PCI, kill))
			}
			if err != nil {
				return fmt.Errorf("parking %s (%s) on vfio-pci: %w", d.Name, d.PCI, err)
			}
		}
		return nil
	}
}

// startPastHolders runs start, which is devices.Start, for when a process on
// the host still holds a card: Incus refuses before it moves anything, naming
// PIDs alone, so this says what they are and, with kill, ends them and tries
// again.
//
// Once per node. If a node is held again after its holders were ended,
// something restarts them, and ending them again would only race it. Losing
// that race is worse than a refusal: Incus checks and then unbinds, and the
// unbind blocks while anything holds the card.
func startPastHolders(name string, kill bool, start func() error) error {
	ended := map[string]bool{}
	for {
		err := start()
		held, ok := incus.DeviceInUse(err)
		if !ok {
			return err
		}
		var list strings.Builder
		for _, pid := range held.PIDs {
			fmt.Fprintf(&list, "  %s\n", hostdev.Describe(pid))
		}
		if ended[held.Node] {
			return fmt.Errorf("%s is held again after its holders were ended, so something restarts them:\n%s"+
				"Ending these as well would only race it. %s was not started.%s",
				held.Node, list.String(), name, displayManagerHint(held.Device))
		}
		if !kill {
			return fmt.Errorf("%s was not started: Incus will not take %s (%s) while a process on this host has it open:\n%s"+
				"End them and start anyway:  rig start --kill-holders %s%s",
				name, held.Device, held.Node, list.String(), name, displayManagerHint(held.Device))
		}
		if err := endHolders(held.Node, held.PIDs); err != nil {
			return fmt.Errorf("ending what holds %s: %w", held.Node, err)
		}
		ended[held.Node] = true
	}
}

// displayManagerHint is the fix for the likeliest holder on a host with a
// desktop: the display manager's shell, which keeping a login screen up is
// what a display manager is for. GDM's holds the card even with the console
// on another GPU.
func displayManagerHint(device string) string {
	if !(hostdev.Spec{Unit: "display-manager"}).UnitActive() {
		return ""
	}
	return fmt.Sprintf("\n\nA display manager is running. If its shell is what holds the card, it starts another when\n"+
		"that one is killed; stop the display manager instead:\n"+
		"  for this start:  rig host headless\n"+
		"  for every start: add unit: display-manager to %s's return: in rig.yaml, then rig apply -f", device)
}

// --- the network device -----------------------------------------------------

// networkPlan works out how an instance's devices change for a manifest's
// `network:`. With none, every NIC the instance has is removed: one it
// inherits from a profile is masked with a `none` device of the same name,
// which is how Incus takes an inherited device away, and one of its own (the
// override ports put there) is deleted. Without none, the masks over profile
// NICs are lifted. A `none` device over anything else is someone else's
// decision and is left alone. Pure, so the rules are testable without Incus.
func networkPlan(inst *incus.Instance, profileNICs map[string]bool, none bool, proxyNIC incus.Device) (map[string]incus.Device, []string) {
	devices := make(map[string]incus.Device, len(inst.Devices))
	for name, dev := range inst.Devices {
		devices[name] = dev
	}
	var changes []string
	if none {
		for name := range inst.NICs() {
			if profileNICs[name] {
				devices[name] = incus.Device{"type": "none"}
				changes = append(changes, name+": mask the profile's NIC (no network device)")
			} else {
				delete(devices, name)
				changes = append(changes, name+": remove the NIC (no network device)")
			}
		}
	} else {
		for name, dev := range inst.Devices {
			if dev.Type() == "none" && profileNICs[name] {
				delete(devices, name)
				changes = append(changes, name+": lift the mask; the profile's NIC applies again")
			}
		}
	}
	// The proxy NIC: an instance device of rig's own, wanted exactly when
	// the manifest proxies credentials. Its settings are rig's too: a
	// filter switched off by hand is put back, because the proxy trusts
	// the address this NIC pins.
	have, has := devices[policy.ProxyDevice]
	switch {
	case proxyNIC != nil && !has:
		devices[policy.ProxyDevice] = proxyNIC
		changes = append(changes, policy.ProxyDevice+": add the NIC on "+policy.ProxyNetwork+" at "+proxyNIC["ipv4.address"]+" (the proxy, and nothing else)")
	case proxyNIC != nil && has && !sameDeviceMap(have, proxyNIC):
		devices[policy.ProxyDevice] = proxyNIC
		changes = append(changes, policy.ProxyDevice+": bring the NIC on "+policy.ProxyNetwork+" back to rig's settings")
	case proxyNIC == nil && has && !none && policy.IsProxyNIC(have):
		delete(devices, policy.ProxyDevice)
		changes = append(changes, policy.ProxyDevice+": remove the NIC on "+policy.ProxyNetwork+" (no proxied credentials)")
	}
	sort.Strings(changes)
	return devices, changes
}

func sameDeviceMap(a, b incus.Device) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// reconcileNetwork brings an instance's network devices to what the manifest
// asks for, or with dryRun reports what it would change. A NIC is not changed
// on a running VM.
func (a *app) reconcileNetwork(inst *incus.Instance, none, proxied, dryRun bool) ([]string, error) {
	profileNICs := map[string]bool{}
	for _, name := range inst.Profiles {
		p, _, err := a.c.Profile(name)
		if err != nil {
			return nil, err
		}
		for dev, d := range p.Devices {
			if d.Type() == "nic" {
				profileNICs[dev] = true
			}
		}
	}
	// A proxied guest keeps the address it has; a new one takes the lowest
	// free, so a VM's address is stable for as long as it has the NIC. The
	// NIC's ACL, which allows that guest's own proxy and nothing else, must
	// exist before the NIC that names it.
	var proxyNIC incus.Device
	var aclChanges []string
	if proxied {
		ip := policy.ProxyIPOf(inst)
		if ip == "" {
			instances, err := a.b.Instances()
			if err != nil {
				return nil, err
			}
			if ip, err = policy.AllocateProxyIP(policy.UsedProxyIPs(instances)); err != nil {
				return nil, err
			}
		}
		var err error
		if aclChanges, err = policy.EnsureProxyACL(a.c, inst.Name, ip, dryRun); err != nil {
			return nil, err
		}
		proxyNIC = policy.ProxyNIC(inst.Name, ip)
	}
	devices, changes := networkPlan(inst, profileNICs, none, proxyNIC)
	changes = append(aclChanges, changes...)
	if len(changes) == 0 || dryRun {
		return changes, nil
	}
	if inst.Running() {
		return changes, fmt.Errorf("%s is running; its network device cannot be changed live.\n  rig stop %s, then rig apply -f again", inst.Name, inst.Name)
	}
	if err := a.c.SetDevices(inst.Name, devices); err != nil {
		return changes, err
	}
	// A NIC taken away leaves its ACL behind, which is not part of the
	// instance.
	if !proxied {
		if err := policy.DeleteProxyACL(a.c, inst.Name); err != nil {
			return changes, err
		}
	}
	return changes, nil
}

// checkCPUs refuses a pinned CPU set this host cannot honour, or one that
// would leave it no core of its own; see internal/cpuset.
func checkCPUs(m *manifest.Manifest) error {
	if m.Guest.CPUs.Set == "" {
		return nil
	}
	warnings, err := cpuset.Check(m.Guest.CPUs.Set)
	if err != nil {
		return fmt.Errorf("guest.cpus: %w", err)
	}
	for _, w := range warnings {
		note("WARNING: guest.cpus: %s", w)
	}
	return nil
}
