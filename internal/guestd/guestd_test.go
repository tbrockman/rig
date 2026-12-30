package guestd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pair is a client whose every connection is served by a fresh Handle on the
// other end of a pipe, as the holder's relay would give it.
func pair(t *testing.T) *Client {
	t.Helper()
	s := &Server{Logf: t.Logf}
	return &Client{Dial: func(context.Context) (io.ReadWriteCloser, error) {
		a, b := net.Pipe()
		go s.Handle(b)
		return a, nil
	}}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestExecCarriesStreamsAndTheExitStatus(t *testing.T) {
	c := pair(t)
	var out, errOut bytes.Buffer
	code, err := c.Exec(ctx(t), ExecRequest{Argv: []string{"/bin/sh", "-c", "echo out; echo err >&2; exit 3"}},
		Stdio{Out: &out, Err: &errOut})
	if err != nil {
		t.Fatal(err)
	}
	if code != 3 || out.String() != "out\n" || errOut.String() != "err\n" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

func TestExecFeedsStdinAndEndsIt(t *testing.T) {
	c := pair(t)
	var out bytes.Buffer
	code, err := c.Exec(ctx(t), ExecRequest{Argv: []string{"/bin/cat"}},
		Stdio{In: strings.NewReader("hello\n"), Out: &out})
	if err != nil || code != 0 || out.String() != "hello\n" {
		t.Fatalf("code %d, err %v, stdout %q", code, err, out.String())
	}
}

func TestExecWithoutStdinReadsNothing(t *testing.T) {
	c := pair(t)
	var out bytes.Buffer
	code, err := c.Exec(ctx(t), ExecRequest{Argv: []string{"/bin/cat"}}, Stdio{Out: &out})
	if err != nil || code != 0 || out.Len() != 0 {
		t.Fatalf("cat with no input: code %d, err %v, stdout %q", code, err, out.String())
	}
}

func TestExecSetsTheEnvironmentAndDirectory(t *testing.T) {
	c := pair(t)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	var out bytes.Buffer
	code, err := c.Exec(ctx(t), ExecRequest{
		Argv: []string{"/bin/sh", "-c", `echo "$FOO $USER"; pwd -P`},
		Env:  map[string]string{"FOO": "bar"}, Dir: dir,
	}, Stdio{Out: &out})
	if err != nil || code != 0 {
		t.Fatalf("code %d, err %v", code, err)
	}
	if want := "bar root\n" + dir + "\n"; out.String() != want {
		t.Fatalf("stdout %q, want %q", out.String(), want)
	}
}

func TestExecOnATerminalHasItsSize(t *testing.T) {
	c := pair(t)
	var out bytes.Buffer
	code, err := c.Exec(ctx(t), ExecRequest{
		Argv: []string{"/bin/sh", "-c", "tty; stty size"}, TTY: true, Rows: 40, Cols: 100,
	}, Stdio{Out: &out})
	if err != nil || code != 0 {
		t.Fatalf("code %d, err %v, output %q", code, err, out.String())
	}
	if !strings.Contains(out.String(), "/dev/") || !strings.Contains(out.String(), "40 100") {
		t.Fatalf("output %q: want a terminal of 40 rows and 100 columns", out.String())
	}
}

func TestExecResizesTheTerminal(t *testing.T) {
	c := pair(t)
	resize := make(chan [2]uint16, 1)
	resize <- [2]uint16{30, 90}
	var out bytes.Buffer
	_, err := c.Exec(ctx(t), ExecRequest{
		Argv: []string{"/bin/sh", "-c", "sleep 1; stty size"}, TTY: true, Rows: 10, Cols: 10,
	}, Stdio{Out: &out, Resize: resize})
	if err != nil || !strings.Contains(out.String(), "30 90") {
		t.Fatalf("err %v, output %q: want the size it was resized to", err, out.String())
	}
}

func TestExecOfAMissingCommandIsRefused(t *testing.T) {
	c := pair(t)
	_, err := c.Exec(ctx(t), ExecRequest{Argv: []string{"/no/such/command"}}, Stdio{})
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("err %v: want guestd's refusal", err)
	}
}

func TestACommandEndsWithItsClient(t *testing.T) {
	c := pair(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	cctx, cancel := context.WithCancel(ctx(t))
	go func() {
		for i := 0; i < 100; i++ {
			if b, err := os.ReadFile(pidFile); err == nil && len(bytes.TrimSpace(b)) > 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()
	_, err := c.Exec(cctx, ExecRequest{Argv: []string{"/bin/sh", "-c", "echo $$ > " + pidFile + "; exec sleep 30"}}, Stdio{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v: want the cancellation", err)
	}
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for i := 0; ; i++ {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if i == 50 {
			t.Fatalf("pid %d still runs after its client went away", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestFilesRoundTrip(t *testing.T) {
	c, x := pair(t), ctx(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "a", "b", "f.txt")
	if err := c.Mkdir(x, filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := c.Mkdir(x, filepath.Dir(p), 0o750); err != nil {
		t.Fatalf("a directory that exists: %v", err)
	}
	body := []byte("content\n")
	if err := c.Write(x, p, bytes.NewReader(body), int64(len(body)), 0o640); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	fi, err := c.Read(x, p, &got)
	if err != nil || got.String() != string(body) || fi.Type != "file" || fi.Mode != 0o640 || fi.Size != int64(len(body)) {
		t.Fatalf("read: %+v %q %v", fi, got.String(), err)
	}
	if fi, err := c.Stat(x, filepath.Dir(p)); err != nil || fi.Type != "directory" || fi.Mode != 0o750 {
		t.Fatalf("stat dir: %+v %v", fi, err)
	}
	if err := os.Symlink(p, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if fi, err := c.Stat(x, filepath.Join(dir, "link")); err != nil || fi.Type != "symlink" {
		t.Fatalf("stat link: %+v %v", fi, err)
	}
	var nf *NotAFile
	if _, err := c.Read(x, filepath.Join(dir, "a"), io.Discard); !errors.As(err, &nf) || nf.Type != "directory" {
		t.Fatalf("reading a directory: %v", err)
	}
	if names, err := c.ReadDir(x, dir); err != nil || strings.Join(names, ",") != "a,link" {
		t.Fatalf("readdir: %v %v", names, err)
	}
}

func TestTreeListsEverythingInOrder(t *testing.T) {
	c, x := pair(t), ctx(t)
	dir := t.TempDir()
	for _, p := range []string{"b/c", "a"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "b", "c", "f"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := c.Tree(x, dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Rel+":"+e.File.Type)
	}
	if want := "a:directory b:directory b/c:directory b/c/f:file"; strings.Join(got, " ") != want {
		t.Fatalf("tree %q, want %q", strings.Join(got, " "), want)
	}
	if entries[3].File.Size != 5 || entries[3].File.Mode != 0o600 {
		t.Fatalf("file entry %+v", entries[3])
	}
	if _, err := c.Tree(x, filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("tree of a missing directory: %v", err)
	}
}

func TestMkdirGivesTheModeAskedFor(t *testing.T) {
	c, x := pair(t), ctx(t)
	p := filepath.Join(t.TempDir(), "open")
	if err := c.Mkdir(x, p, 0o777); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o777 {
		t.Fatalf("mode %v, %v: want 0777 whatever the umask", fi.Mode().Perm(), err)
	}
}

func TestACommandIsFoundOnItsOwnPath(t *testing.T) {
	c := pair(t)
	var out bytes.Buffer
	code, err := c.Exec(ctx(t), ExecRequest{Argv: []string{"sh", "-c", "echo found"},
		Env: map[string]string{"PATH": "/usr/bin:/bin"}}, Stdio{Out: &out})
	if err != nil || code != 0 || out.String() != "found\n" {
		t.Fatalf("%d %v %q", code, err, out.String())
	}
}

func TestMissingPathsAreNotExist(t *testing.T) {
	c, x := pair(t), ctx(t)
	missing := filepath.Join(t.TempDir(), "nope", "f")
	if _, err := c.Stat(x, missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat: %v", err)
	}
	if err := c.Write(x, missing, strings.NewReader("x"), 1, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("write into a missing directory: %v", err)
	}
	if _, err := c.Read(x, missing, io.Discard); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read: %v", err)
	}
	if _, err := c.Stat(x, "relative/path"); err == nil {
		t.Fatal("a relative path was accepted")
	}
}

func TestProbeAndDial(t *testing.T) {
	c, x := pair(t), ctx(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	if reach, detail, err := c.Probe(x, ProbeRequest{Mech: "tcp", Addr: ln.Addr().String()}); err != nil || !reach {
		t.Fatalf("probe a listener: %v %q %v", reach, detail, err)
	}
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := closed.Addr().String()
	closed.Close()
	if reach, detail, err := c.Probe(x, ProbeRequest{Mech: "tcp", Addr: addr}); err != nil || reach || detail != "refused" {
		t.Fatalf("probe a closed port: %v %q %v", reach, detail, err)
	}
	conn, err := c.DialGuest(x, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo: %q %v", buf, err)
	}
	if _, err := c.DialGuest(x, addr); err == nil {
		t.Fatal("dialing a closed port succeeded")
	}
}

func TestInfoSaysWhatItIs(t *testing.T) {
	c := pair(t)
	in, err := c.Info(ctx(t))
	if err != nil || in.Protocol != Protocol || in.OS == "" {
		t.Fatalf("%+v %v", in, err)
	}
}

// A server in the guest that answers and closes first (HTTP/1.0, most
// one-shot servers) must end the host's connection: over a pipe, which has
// no half-close, and over a socket file, as a vsock connection is.
func TestATargetThatClosesFirstEndsTheConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("bye"))
			c.Close()
		}
	}()
	s := &Server{Logf: t.Logf}
	transports := map[string]func() (io.ReadWriteCloser, error){
		"pipe": func() (io.ReadWriteCloser, error) {
			a, b := net.Pipe()
			go s.Handle(b)
			return a, nil
		},
		"socket file": func() (io.ReadWriteCloser, error) {
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
			if err != nil {
				return nil, err
			}
			if err := syscall.SetNonblock(fds[1], true); err != nil {
				return nil, err
			}
			go s.Handle(os.NewFile(uintptr(fds[1]), "guest end"))
			f := os.NewFile(uintptr(fds[0]), "host end")
			defer f.Close()
			return net.FileConn(f)
		},
	}
	for name, dial := range transports {
		t.Run(name, func(t *testing.T) {
			c := &Client{Dial: func(context.Context) (io.ReadWriteCloser, error) { return dial() }}
			conn, err := c.DialGuest(ctx(t), ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if d, ok := conn.(interface{ SetReadDeadline(time.Time) error }); ok {
				_ = d.SetReadDeadline(time.Now().Add(5 * time.Second))
			}
			got, err := io.ReadAll(conn)
			if err != nil || string(got) != "bye" {
				t.Fatalf("%q %v: the host never heard the target finish", got, err)
			}
		})
	}
}

// The host answers the heartbeat's hello with the boot settings, which are
// applied once, however often the call is made again.
func TestTheHeartbeatsAnswerIsTheBoot(t *testing.T) {
	want := Boot{Hostname: "t1", Volumes: []Volume{{Name: "data", Serial: "rigvol-0123456789ab", Target: "/srv/data"}}}
	calls := make(chan struct{}, 4)
	dial := func() (io.ReadWriteCloser, error) {
		guest, host := net.Pipe()
		go func() {
			defer host.Close()
			br := bufio.NewReader(host)
			var hello Hello
			if err := readLine(br, &hello); err != nil || hello.Protocol != Protocol {
				t.Errorf("hello %+v %v", hello, err)
				return
			}
			if err := writeLine(host, want); err != nil {
				return
			}
			calls <- struct{}{}
			// Hang up, so it calls again.
		}()
		return guest, nil
	}
	got := make(chan Boot, 4)
	stop := make(chan struct{})
	defer close(stop)
	go Heartbeat(dial, stop, t.Logf, func(b Boot) { got <- b })
	for i := 0; i < 2; i++ {
		select {
		case <-calls:
		case <-time.After(10 * time.Second):
			t.Fatalf("call %d never came", i+1)
		}
	}
	select {
	case b := <-got:
		if b.Hostname != want.Hostname || len(b.Volumes) != 1 || b.Volumes[0] != want.Volumes[0] {
			t.Fatalf("%+v", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the boot settings were never applied")
	}
	select {
	case b := <-got:
		t.Fatalf("applied twice: %+v", b)
	case <-time.After(300 * time.Millisecond):
	}
}

// A client that sends its request, ends its sending side and waits gets its
// answer, over a connection with no half-close of its own (a pipe here, a
// Mac's vsock connection on the host).
func TestADialedClientCanEndItsSideAndStillHear(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// Answers only once its client has said all it will.
				b, _ := io.ReadAll(c)
				_, _ = c.Write([]byte("heard " + strconv.Itoa(len(b)) + " bytes"))
			}()
		}
	}()
	g, err := pair(t).DialGuest(ctx(t), ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	cw, ok := g.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("%T cannot end its side", g)
	}
	big := bytes.Repeat([]byte("x"), maxFrame+5) // more than one frame
	if _, err := g.Write(big); err != nil {
		t.Fatal(err)
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Write([]byte("late")); err == nil {
		t.Error("a write after CloseWrite went through")
	}
	got, err := io.ReadAll(g)
	if want := "heard " + strconv.Itoa(len(big)) + " bytes"; string(got) != want {
		t.Fatalf("got %q (%v), want %q", got, err, want)
	}
}

// An older rig-guestd, which does not answer Framed, is sent raw bytes.
func TestDialFallsBackForAnOlderGuestd(t *testing.T) {
	c := &Client{Dial: func(context.Context) (io.ReadWriteCloser, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			br := bufio.NewReader(b)
			var req Request
			if err := readLine(br, &req); err != nil || req.Op != "dial" || !req.Framed {
				t.Errorf("request %+v %v", req, err)
				return
			}
			_, _ = b.Write([]byte("{}\n")) // protocol 1's answer: no framed
			line, _ := br.ReadString('\n')
			_, _ = b.Write([]byte(line))
		}()
		return a, nil
	}}
	g, err := c.DialGuest(ctx(t), "127.0.0.1:9")
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if _, ok := g.(*framedConn); ok {
		t.Fatal("framed against a guestd that did not agree to it")
	}
	if _, err := g.Write([]byte("raw\n")); err != nil {
		t.Fatal(err)
	}
	if got, _ := bufio.NewReader(g).ReadString('\n'); got != "raw\n" {
		t.Fatalf("echoed %q, want the bytes as they were sent", got)
	}
}
