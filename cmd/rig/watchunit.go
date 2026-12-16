package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/tbrockman/rig/internal/agent"
	"github.com/tbrockman/rig/internal/manifest"
)

// The watcher for a manifest's host-judged limits. A usage budget
// (guest.agent.budgets.usage) needs the credential, which the guest never
// holds, and a watch threshold's message is signed with the operator key,
// which never leaves this host: both are `rig agent watch`'s to act on, and
// a limit written in rig.yaml that fires only if someone remembered to
// start a watch is a limit that does not hold. So rig agent start leaves
// one, a transient unit in the operator's user manager, the way rig start
// leaves the forwards' holder: user scope because it needs the operator's
// credential file and key and no root, kept past a logout by the lingering
// `rig proxy setup` turns on. It ends with the agent (rig agent stop, rig
// done) or the VM, and the next rig agent start leaves a new one.

// watchUnit is the watcher's transient user unit.
func watchUnit(vm string) string { return "rig-watch-" + vm + ".service" }

// watchActive reports whether vm's watcher unit is running.
func watchActive(vm string) bool {
	return exec.Command("systemctl", "--user", "is-active", "--quiet", watchUnit(vm)).Run() == nil
}

// wantsWatch is whether the manifest declares anything only a watch on
// this host acts on: the usage budget, or a watch block.
func wantsWatch(spec manifest.Agent) bool {
	return (spec.Budgets != nil && spec.Budgets.Usage != nil) || spec.Watch != nil
}

// watchUnitArgv is the systemd-run command that leaves the watcher.
func watchUnitArgv(exe, vm, incusSocket string) []string {
	argv := []string{"--user", "--unit", watchUnit(vm), "--collect", "--quiet",
		"--description", "rig: " + vm + "'s agent watched from this host: the usage budget and the watch thresholds",
		"-p", "Restart=on-failure", "-p", "RestartSec=30"}
	// The user manager's environment is not this shell's; what the Incus
	// client reads has to be carried across.
	if incusSocket != "" {
		argv = append(argv, "--setenv=INCUS_SOCKET="+incusSocket)
	}
	return append(argv, exe, "agent", "watch", vm, "--follow")
}

// startWatchUnit leaves the watcher: `rig agent watch <vm> --follow` under
// systemd-run --user. One left from before is stopped first, so an agent
// never has two acting on the same crossing; a crash is restarted, the
// agent finishing or the VM stopping is a clean exit.
func startWatchUnit(vm string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot find my own path for the unit to run: %w", err)
	}
	unit := watchUnit(vm)
	_ = exec.Command("systemctl", "--user", "stop", unit).Run()
	_ = exec.Command("systemctl", "--user", "reset-failed", unit).Run()
	if out, err := exec.Command("systemd-run", watchUnitArgv(exe, vm, os.Getenv("INCUS_SOCKET"))...).CombinedOutput(); err != nil {
		return fmt.Errorf("systemd-run --user: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// startWatch is rig agent start's half: leave the watcher when the manifest
// declares something for it to act on. Failing here does not fail the
// start, since the agent is running, but it is said loudly, with the
// command that does it by hand: a usage budget nobody judges is the failure
// this unit exists to prevent.
func startWatch(name string, spec manifest.Agent) {
	if !wantsWatch(spec) {
		// One left by an earlier start, under a manifest that asked, has
		// nothing to act on now.
		if watchActive(name) {
			_ = exec.Command("systemctl", "--user", "stop", watchUnit(name)).Run()
		}
		return
	}
	if err := startWatchUnit(name); err != nil {
		note("WARNING: nothing on this host watches %s: %v", name, err)
		note("         Nothing acts on %s until that is fixed, then:  rig agent watch %s --background", describeWatched(spec), name)
		return
	}
	note("watched from this host (%s): %s", watchUnit(name), describeWatched(spec))
	note("  it ends with the agent or the VM. Its events: journalctl --user -u %s", watchUnit(name))
}

// describeWatched is what the watcher acts on, in a phrase.
func describeWatched(spec manifest.Agent) string {
	var parts []string
	if spec.Budgets != nil && spec.Budgets.Usage != nil {
		parts = append(parts, "the usage budget")
	}
	if spec.Watch != nil {
		parts = append(parts, "the watch thresholds")
	}
	return strings.Join(parts, " and ")
}

// stopWatchUnit ends the watcher, when there is one: its agent was stopped, or
// its VM was. Quiet when there is none.
func stopWatchUnit(name string) {
	if !watchActive(name) {
		return
	}
	_ = exec.Command("systemctl", "--user", "stop", watchUnit(name)).Run()
	note("stopped %s", watchUnit(name))
}

// watchRow is the line status and doctor print about the watcher: whether
// what the manifest declares is being judged. ok is false only when the
// agent runs with limits nothing acts on.
func watchRow(name string, spec manifest.Agent, agentActive bool) (text string, ok bool) {
	switch {
	case !wantsWatch(spec):
		return "", true
	case watchActive(name):
		return fmt.Sprintf("%s is running: %s", watchUnit(name), describeWatched(spec)), true
	case !agentActive:
		return fmt.Sprintf("%s is left by the next rig agent start, for %s", watchUnit(name), describeWatched(spec)), true
	default:
		return fmt.Sprintf("%s is NOT running, so nothing acts on %s:  rig agent watch %s --background",
			watchUnit(name), describeWatched(spec), name), false
	}
}

// agentActive is whether the agent's unit is running in the guest.
func (a *app) agentActive(name string) bool {
	out, _ := a.exec(name, "systemctl is-active "+agent.Unit)
	return strings.TrimSpace(out) == "active"
}
