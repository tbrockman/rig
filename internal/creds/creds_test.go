package creds

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	// WriteFile is subject to umask; force the mode we asked for.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateAcceptsCommentsAndBlanks(t *testing.T) {
	path := write(t, "# a comment\n\nKEY=value\nOTHER_1=with spaces and = signs\n", 0o600)
	if err := Validate(path); err != nil {
		t.Fatalf("valid file rejected: %v", err)
	}
	if n := Count(path); n != 2 {
		t.Fatalf("Count = %d, want 2", n)
	}
}

func TestValidateRejectsGroupOrWorldReadable(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o666} {
		path := write(t, "KEY=value\n", mode)
		err := Validate(path)
		if err == nil {
			t.Errorf("mode %04o accepted; credentials must not be readable by others", mode)
			continue
		}
		if !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("mode %04o: error should say how to fix it, got %v", mode, err)
		}
	}
}

// The file is sourced in the guest, so anything that is not an assignment is a
// command waiting to run.
func TestValidateRejectsNonAssignments(t *testing.T) {
	path := write(t, "KEY=value\nrm -rf /\n", 0o600)
	err := Validate(path)
	if err == nil {
		t.Fatal("a shell command in an env file was accepted")
	}
	if !strings.Contains(err.Error(), "2:rm -rf /") {
		t.Fatalf("error should point at the offending line, got %v", err)
	}
}

func TestValidateMissingFile(t *testing.T) {
	if err := Validate(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestValuesReadsAssignmentsAndDropsQuotes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.env")
	os.WriteFile(p, []byte("# a comment\nA=1\nB=\"two words\"\nC='x'\n\nnot an assignment\n"), 0o600)
	got, err := Values(p)
	if err != nil || got["A"] != "1" || got["B"] != "two words" || got["C"] != "x" || len(got) != 3 {
		t.Errorf("got %v, %v", got, err)
	}
}

// The macOS guest's tmpfs is proven before anything is written: a mount that
// fails without saying so must fail the script, and one already there is
// not mounted again.
func TestTheMacOSTmpfsIsProvenBeforeUse(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mounted       bool // a tmpfs is there before the script runs
		mountWorks    bool // mount_tmpfs leaves one there
		wantOK        bool
		wantMountCall bool
	}{
		{"already mounted", true, false, true, false},
		{"mounted now", false, true, true, true},
		{"the mount failed quietly", false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, dir := t.TempDir(), filepath.Join(t.TempDir(), "rig")
			marker, calls := filepath.Join(bin, "mounted"), filepath.Join(bin, "calls")
			if tc.mounted {
				mustWrite(t, marker, "")
			}
			mustWrite(t, filepath.Join(bin, "mount"), "#!/bin/sh\n[ -e "+marker+" ] && echo 'tmpfs on "+dir+" (tmpfs, local)'\nexit 0\n")
			works := ""
			if tc.mountWorks {
				works = "touch " + marker + "\n"
			}
			mustWrite(t, filepath.Join(bin, "mount_tmpfs"), "#!/bin/sh\necho \"$*\" >> "+calls+"\n"+works+"exit 0\n")
			for _, f := range []string{"mount", "mount_tmpfs"} {
				if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sh", "-c", tmpfsAt(dir))
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantOK {
				t.Fatalf("ok %v, want %v: %s", err == nil, tc.wantOK, out)
			}
			if !tc.wantOK && !strings.Contains(string(out), "is not a tmpfs") {
				t.Errorf("output %q", out)
			}
			got, _ := os.ReadFile(calls)
			if (len(got) > 0) != tc.wantMountCall || (tc.wantMountCall && string(got) != "-s 1m "+dir+"\n") {
				t.Errorf("mount_tmpfs called with %q", got)
			}
		})
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
