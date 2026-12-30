//go:build darwin

package guestdbin

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Like the agent's guest build, rig-guestd is a build product embedded in
// rig, so it can lag its source: each embedded build is rebuilt here the way
// make builds it, and must match byte for byte.
func TestEmbeddedGuestdIsCurrent(t *testing.T) {
	ents, err := bins.ReadDir("bin")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range ents {
		sys, ok := strings.CutPrefix(e.Name(), "rig-guestd-")
		if !ok {
			continue
		}
		goos, goarch, _ := strings.Cut(sys, "-")
		embedded, _ := bins.ReadFile("bin/" + e.Name())
		out := filepath.Join(t.TempDir(), e.Name())
		// Keep in step with the Makefile's guestd target.
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
			"-o", out, "github.com/tbrockman/rig/cmd/rig-guestd")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building rig-guestd for %s: %v\n%s", sys, err, msg)
		}
		fresh, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(fresh, embedded) {
			t.Errorf("bin/%s is stale: it is not what cmd/rig-guestd builds to now. Run make.", e.Name())
		}
		checked++
	}
	if checked == 0 {
		t.Skip("no rig-guestd embedded (a fresh checkout); make builds them, and this test then checks them")
	}
}

func TestForSaysHowToGetWhatIsMissing(t *testing.T) {
	if _, err := For("plan9", "mips"); err == nil || !strings.Contains(err.Error(), "make") {
		t.Errorf("want a refusal naming make, got %v", err)
	}
}
