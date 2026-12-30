package vz

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// store opens one in a directory short enough for its sockets, which
// t.TempDir under macOS's /var/folders is not.
func store(t *testing.T) *Store {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "rigvz")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// disk writes a stand-in disk of n bytes, each byte its offset's low bits.
func disk(t *testing.T, n int, seed byte) string {
	t.Helper()
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i) ^ seed
	}
	p := filepath.Join(t.TempDir(), "disk.raw")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSizesAreIncussOwn(t *testing.T) {
	for in, want := range map[string]int64{
		"16GiB": 16 << 30, "512MiB": 512 << 20, "40GB": 40e9, "123": 123, "1KiB": 1024, "2 GiB": 2 << 30,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s: %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "GiB", "1.5GiB", "-1GiB", "16XB", "99999999999PiB"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("%q parsed", in)
		}
	}
	for n, want := range map[int64]string{16 << 30: "16GiB", 512 << 20: "512MiB", 1000: "1000B"} {
		if got := FormatSize(n); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
}

func TestNamesAreChecked(t *testing.T) {
	s := store(t)
	for _, bad := range []string{"", "-x", "a/b", "..", strings.Repeat("a", 64)} {
		if err := s.createVM(&Record{Name: bad}, func(string) error { return nil }); err == nil {
			t.Errorf("%q was taken for a name", bad)
		}
		if err := s.CreateVolume(bad, 1, ""); err == nil {
			t.Errorf("%q was taken for a volume", bad)
		}
	}
}

func TestASocketPathTooLongNamesTheFix(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 100))
	if _, err := Open(long); err == nil || !strings.Contains(err.Error(), "RIG_HOME") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(long); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a store that cannot work was made anyway")
	}
	s := store(t)
	p, err := s.Socket("a-vm-with-a-long-enough-name-to-matter-if-it-were-in-the-path")
	if err != nil || len(p) > maxSocketPath {
		t.Fatalf("%s %v", p, err)
	}
}

func TestRecords(t *testing.T) {
	s := store(t)
	if _, err := s.Record("vm"); !errors.Is(err, ErrNoVM) {
		t.Fatalf("%v", err)
	}
	if err := s.createVM(&Record{Name: "vm", OS: OSLinux}, func(string) error { return errors.New("no disk") }); err == nil {
		t.Fatal("a failed fill made a VM")
	}
	if s.Exists("vm") {
		t.Fatal("a failed create left a record")
	}
	for _, n := range []string{"b", "a"} {
		if err := s.createVM(&Record{Name: n, OS: OSLinux}, func(string) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.createVM(&Record{Name: "a"}, func(string) error { return nil }); err == nil {
		t.Fatal("a second a")
	}
	if err := s.SetConfig("a", map[string]string{"limits.cpu": "2", "user.x": "1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConfig("a", map[string]string{"user.x": ""}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Record("a")
	if err != nil || r.Config["limits.cpu"] != "2" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, ok := r.Config["user.x"]; ok {
		t.Fatal("a key set to nothing is still set")
	}
	all, err := s.Records()
	if err != nil || len(all) != 2 || all[0].Name != "a" || all[1].Name != "b" {
		t.Fatalf("%v %v", all, err)
	}
	if err := s.deleteVM("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.VMDir("a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a's directory: %v", err)
	}
}

func TestImagesKeepOrReplaceThePrevious(t *testing.T) {
	s := store(t)
	first := disk(t, 1<<16, 1)
	im, prev, err := s.Import(ImportOpts{Alias: "base", OS: OSLinux, Architecture: hostArch(), Files: map[string]string{DiskFile: first}})
	if err != nil || prev != nil {
		t.Fatalf("%v %v", prev, err)
	}
	if fp, _ := Fingerprint(first); im.Fingerprint != fp || im.Size != 1<<16 {
		t.Fatalf("%+v", im)
	}
	if _, err := os.Stat(first); err != nil {
		t.Fatal("an import without Move took the file")
	}
	_, prev, err = s.Import(ImportOpts{Alias: "base", OS: OSLinux, Files: map[string]string{DiskFile: disk(t, 1<<16, 2)}, KeepPrevious: true})
	if err != nil || prev == nil || prev.Fingerprint != im.Fingerprint {
		t.Fatalf("%v %v", prev, err)
	}
	if !s.ImageExists("base-" + im.Short()) {
		t.Fatal("the previous image was not kept")
	}
	_, prev, err = s.Import(ImportOpts{Alias: "base", OS: OSLinux, Files: map[string]string{DiskFile: disk(t, 1<<16, 3)}})
	if err != nil || prev == nil {
		t.Fatalf("%v %v", prev, err)
	}
	if ims, _ := s.Images(); len(ims) != 2 {
		t.Fatalf("%d images: the replaced one stayed", len(ims))
	}
	if err := s.SetImageProperties("base", map[string]string{"rig.built": "then"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Image("base"); got.Properties["rig.built"] != "then" {
		t.Fatalf("%+v", got)
	}
	if _, _, err := s.Import(ImportOpts{Alias: "mac", OS: OSMacOS, Files: map[string]string{DiskFile: first}}); err == nil {
		t.Fatal("a macOS image without its aux and hardware model")
	}
	if err := s.DeleteImage("base"); err != nil || s.ImageExists("base") {
		t.Fatalf("%v", err)
	}
}

func TestVolumesAreSparseAndRemembered(t *testing.T) {
	s := store(t)
	if err := s.CreateVolume("data", 0, "me"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateVolume("data", 0, ""); err == nil {
		t.Fatal("made data twice")
	}
	v, err := s.Volume("data")
	if err != nil || v.Size != DefaultVolumeSize || v.Owner != "me" {
		t.Fatalf("%+v %v", v, err)
	}
	st, err := os.Stat(s.VolumePath("data"))
	if err != nil || st.Size() != DefaultVolumeSize {
		t.Fatalf("%v %v", st, err)
	}
	if err := s.DeleteVolume("data"); err != nil || s.VolumeExists("data") {
		t.Fatalf("%v", err)
	}
}

func TestCreateClonesAndGrowsTheImagesDisk(t *testing.T) {
	s := store(t)
	src := disk(t, 1<<20, 7)
	if _, _, err := s.Import(ImportOpts{Alias: "base", OS: OSLinux, Architecture: hostArch(), Files: map[string]string{DiskFile: src}}); err != nil {
		t.Fatal(err)
	}
	c := &Client{S: s}
	err := c.Create(CreateOpts{Name: "vm", Image: "base", CPUs: 2, Memory: "4GiB", Disk: "2MiB",
		Config: map[string]string{"user.rig.managed": "true", "user.rig.proxy": ""}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Record("vm")
	if err != nil {
		t.Fatal(err)
	}
	im, _ := s.Image("base")
	if r.Config["limits.cpu"] != "2" || r.Config["limits.memory"] != "4GiB" || r.Config[BaseImageKey] != im.Fingerprint {
		t.Fatalf("%v", r.Config)
	}
	if _, ok := r.Config["user.rig.proxy"]; ok {
		t.Fatal("a key the manifest left empty was recorded")
	}
	if !regexp.MustCompile(`^52:54:00(:[0-9a-f]{2}){3}$`).MatchString(r.Config[MACKey]) {
		t.Fatalf("MAC %q", r.Config[MACKey])
	}
	if r.Devices["root"]["size"] != "2MiB" || r.Devices["eth0"]["network"] != nicNetwork {
		t.Fatalf("%v", r.Devices)
	}
	f, err := os.Open(filepath.Join(s.VMDir("vm"), DiskFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if st, _ := f.Stat(); st.Size() != 2<<20 {
		t.Fatalf("the disk is %d bytes", st.Size())
	}
	head := make([]byte, 1<<20)
	want, _ := os.ReadFile(src)
	if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, want) {
		t.Fatalf("the disk is not the image's: %v", err)
	}

	if err := c.Create(CreateOpts{Name: "offline", Image: "base", NoNetwork: true, Disk: "1MiB"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Record("offline"); r.Devices["eth0"] != nil {
		t.Fatal("network: none got a NIC")
	}
	if err := c.Create(CreateOpts{Name: "small", Image: "base", Disk: "512KiB"}); err == nil {
		t.Fatal("a disk smaller than its image")
	}
	if err := c.Create(CreateOpts{Name: "vm", Image: "base"}); err == nil {
		t.Fatal("a second vm")
	}
	other := "x86_64"
	if hostArch() == other {
		other = "aarch64"
	}
	if _, _, err := s.Import(ImportOpts{Alias: "foreign", OS: OSLinux, Architecture: other, Files: map[string]string{DiskFile: src}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(CreateOpts{Name: "foreign", Image: "foreign"}); err == nil || !strings.Contains(err.Error(), other) {
		t.Fatalf("an image for %s: %v", other, err)
	}
	if err := c.Delete("vm"); err != nil || s.Exists("vm") {
		t.Fatalf("%v", err)
	}
}

func TestTheJobIsAPlistLaunchdReads(t *testing.T) {
	b := plist("rig.vm.a", []string{"/opt/rig", HolderVerb, "a&<b>"}, map[string]string{"RIG_HOME": "/r", "A": "1"}, "/log & more")
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = true
	var text []string
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("not XML: %v\n%s", err, b)
		}
		if c, ok := tok.(xml.CharData); ok && strings.TrimSpace(string(c)) != "" {
			text = append(text, string(c))
		}
	}
	joined := strings.Join(text, "|")
	for _, want := range []string{"rig.vm.a", "a&<b>", "/log & more", "ProcessType|Interactive", "A|1|RIG_HOME|/r"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no %q in %s", want, joined)
		}
	}
	if !bytes.Contains(b, []byte("<key>KeepAlive</key><false/>")) || !bytes.Contains(b, []byte("<key>RunAtLoad</key><true/>")) {
		t.Errorf("%s", b)
	}
}
