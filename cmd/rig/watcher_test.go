package main

import (
	"testing"

	"github.com/tbrockman/rig/internal/agent"
	"github.com/tbrockman/rig/internal/incus"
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
