package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/tbrockman/rig/internal/agent"
	"github.com/tbrockman/rig/internal/incus"
	"github.com/tbrockman/rig/internal/manifest"
)

// The watch must take a usage budget raised by `rig apply -f` while it
// runs: the budget is its to enforce, and restarting the watch to move it
// is a step an operator will not think of.
func TestWatcherRefreshTakesTheRecordedManifest(t *testing.T) {
	record := func(budget, threshold string) string {
		return `{"Workdir":"/work/proj","Budgets":{"Usage":{"Window":"seven_day","Max":` + budget + `}},` +
			`"Watch":{"IdleMinutes":30,"Usage":{"Window":"seven_day","Max":` + threshold + `}}}`
	}
	inst := &incus.Instance{Name: "myproj", Config: map[string]string{agentKey: record("0.6", "0.5")}}
	w := &watcher{name: "myproj"}

	// The first read loads; it is not a change to report.
	if changed, err := w.refresh(inst); err != nil || changed {
		t.Fatalf("first refresh: changed=%v err=%v", changed, err)
	}
	q := &agent.Quota{Windows: []agent.Window{{Name: "seven_day", Utilization: 0.7}}}
	if _, over := w.usageBudgetOver(q); !over {
		t.Fatal("70% of a 60% budget should be over")
	}

	// Nothing recorded anew: nothing changes.
	if changed, _ := w.refresh(inst); changed {
		t.Fatal("refresh reported a change with the record untouched")
	}

	// rig apply -f raises both; the next poll enforces the new ones.
	inst.Config[agentKey] = record("0.8", "0.72")
	if changed, err := w.refresh(inst); err != nil || !changed {
		t.Fatalf("refresh after apply: changed=%v err=%v", changed, err)
	}
	if reason, over := w.usageBudgetOver(q); over {
		t.Fatalf("70%% of an 80%% budget is not over: %s", reason)
	}
	if w.thresholds.Usage == nil || w.thresholds.Usage.Max != 0.72 {
		t.Fatalf("threshold not taken: %+v", w.thresholds.Usage)
	}

	// A record that does not parse is an error, and the limits stay.
	inst.Config[agentKey] = "{"
	if _, err := w.refresh(inst); err == nil {
		t.Fatal("a broken record should be an error")
	}
	if w.spec.Budgets == nil || w.spec.Budgets.Usage.Max != 0.8 {
		t.Fatalf("a broken record replaced the budget: %+v", w.spec.Budgets)
	}
}

// A limit in rig.yaml that only this host can act on must not wait for
// someone to type `rig agent watch`: rig agent start leaves a unit for a
// usage budget or a watch block, and for nothing else.
func TestWantsWatchIsTheUsageBudgetOrAWatchBlock(t *testing.T) {
	usage := &manifest.Usage{Window: "seven_day", Max: 0.9}
	for _, c := range []struct {
		name string
		spec manifest.Agent
		want bool
	}{
		{"nothing declared", manifest.Agent{}, false},
		{"budgets the guest judges itself", manifest.Agent{Budgets: &manifest.Budgets{Hours: 24, Tokens: 1000, Restarts: 3}}, false},
		{"a usage budget", manifest.Agent{Budgets: &manifest.Budgets{Usage: usage}}, true},
		{"a watch block", manifest.Agent{Watch: &manifest.Watch{IdleMinutes: 120}}, true},
	} {
		if got := wantsWatch(c.spec); got != c.want {
			t.Errorf("%s: wantsWatch = %v, want %v", c.name, got, c.want)
		}
	}
}

// The unit is named after the VM, so status, doctor and stop find it, and
// it runs the watch in the mode that acts and ends with the agent.
func TestWatchUnitRunsTheFollowingWatch(t *testing.T) {
	if got := watchUnit("myproj"); got != "rig-watch-myproj.service" {
		t.Errorf("unit %q", got)
	}
	argv := watchUnitArgv("/usr/local/bin/rig", "myproj", "/run/incus.socket")
	if got := strings.Join(argv[len(argv)-5:], " "); got != "/usr/local/bin/rig agent watch myproj --follow" {
		t.Errorf("the unit runs %q", got)
	}
	for _, want := range []string{"--user", "rig-watch-myproj.service", "Restart=on-failure", "--setenv=INCUS_SOCKET=/run/incus.socket"} {
		if !slices.Contains(argv, want) {
			t.Errorf("argv lacks %q: %v", want, argv)
		}
	}
	if slices.ContainsFunc(watchUnitArgv("/usr/local/bin/rig", "myproj", ""), func(s string) bool { return strings.HasPrefix(s, "--setenv") }) {
		t.Error("no INCUS_SOCKET here: none to carry across")
	}
}

// What status and doctor say: nothing when nothing is declared, and a
// failure only for a running agent with limits nothing acts on. (No unit
// named after this VM runs on a test host.)
func TestWatchRowFailsOnlyForARunningAgentNobodyWatches(t *testing.T) {
	vm := "rig-test-no-such-vm"
	if text, ok := watchRow(vm, manifest.Agent{}, true); text != "" || !ok {
		t.Errorf("nothing declared: %q, %v", text, ok)
	}
	spec := manifest.Agent{Budgets: &manifest.Budgets{Usage: &manifest.Usage{Window: "seven_day", Max: 0.9}}}
	if text, ok := watchRow(vm, spec, false); !ok || !strings.Contains(text, "next rig agent start") {
		t.Errorf("agent not running: %q, %v", text, ok)
	}
	text, ok := watchRow(vm, spec, true)
	if ok || !strings.Contains(text, "NOT running") || !strings.Contains(text, "rig agent watch "+vm+" --background") {
		t.Errorf("agent running, unwatched: %q, %v", text, ok)
	}
}
