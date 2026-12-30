//go:build darwin && arm64

package macos

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// server serves body as /UniversalMac_test.ipsw, honouring Range unless
// told not to, and records the Range of each request.
func server(t *testing.T, body []byte, ranges bool) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Range"))
		mu.Unlock()
		if r.Header.Get("User-Agent") != "rig" {
			t.Errorf("User-Agent %q", r.Header.Get("User-Agent"))
		}
		if !ranges {
			r.Header.Del("Range")
		}
		http.ServeContent(w, r, "x.ipsw", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(s.Close)
	return s, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

func body() []byte { return bytes.Repeat([]byte("restore image "), 100000) }

func quiet(string, ...any) {}

func TestDownloadFetchesResumesAndKeeps(t *testing.T) {
	b := body()
	s, seen := server(t, b, true)
	url := s.URL + "/UniversalMac_test.ipsw"
	dir := t.TempDir()

	// Half of it from an earlier try.
	part := filepath.Join(dir, "UniversalMac_test.ipsw.part")
	if err := os.WriteFile(part, b[:len(b)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Download(context.Background(), url, dir, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(got); !bytes.Equal(raw, b) {
		t.Fatalf("%s: %d bytes, want %d", got, len(raw), len(b))
	}
	if r := seen(); len(r) != 1 || !strings.HasPrefix(r[0], "bytes=") {
		t.Fatalf("requests %q: want one that resumes", r)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Errorf("the partial file is still there: %v", err)
	}
	// Complete already: not fetched again.
	if again, err := Download(context.Background(), url, dir, quiet); err != nil || again != got {
		t.Fatalf("%q %v", again, err)
	}
	if r := seen(); len(r) != 1 {
		t.Fatalf("fetched again: %q", r)
	}
}

// A server that will not resume sends it all, which replaces the part.
func TestDownloadStartsAgainWhenTheServerWillNotResume(t *testing.T) {
	b := body()
	s, _ := server(t, b, false)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "UniversalMac_test.ipsw.part"), []byte("stale bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Download(context.Background(), s.URL+"/UniversalMac_test.ipsw", dir, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(got); !bytes.Equal(raw, b) {
		t.Fatalf("%d bytes, want %d: the stale part was kept", len(raw), len(b))
	}
}

func TestDownloadRefusesWhatIsNotARestoreImage(t *testing.T) {
	if _, err := Download(context.Background(), "https://example.com/thing.dmg", t.TempDir(), quiet); err == nil {
		t.Fatal("downloaded a .dmg as a restore image")
	}
}

func TestPreparedFilesAreWhatLaunchdRuns(t *testing.T) {
	mnt := t.TempDir()
	made, err := write(mnt)
	if err != nil {
		t.Fatal(err)
	}
	// Every directory made, and every file, is handed to root afterwards.
	want := map[string]bool{setupDone: true, skipBuddy: true, script: true, daemon: true}
	for _, p := range made {
		delete(want, p)
	}
	if len(want) > 0 {
		t.Fatalf("not listed for chown: %v (listed %v)", want, made)
	}
	for _, p := range made {
		if strings.HasPrefix(p, "/") {
			t.Errorf("%s: paths given to apfs.Chown are relative to the volume", p)
		}
	}
	st, err := os.Stat(filepath.Join(mnt, script))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("the start script: %v %v", st.Mode(), err)
	}
	plist, _ := os.ReadFile(filepath.Join(mnt, daemon))
	if !bytes.Contains(plist, []byte("<string>/"+script+"</string>")) {
		t.Fatalf("the daemon does not run the script:\n%s", plist)
	}
	if out, err := run("plutil", "-lint", filepath.Join(mnt, daemon)); err != nil {
		t.Fatalf("plutil: %v %s", err, out)
	}
	if out, err := run("sh", "-n", filepath.Join(mnt, script)); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	// A second run over the same volume (an image prepared twice) works,
	// and makes no directory twice.
	again, err := write(mnt)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 5 || !slices.Contains(again, "usr/local/libexec/rig") {
		t.Errorf("second run listed %v, want the four files and rig's own directory", again)
	}
}
