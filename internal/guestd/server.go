package guestd

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Server answers requests. It runs as root in the guest; anything that can
// reach its port is the host, because vsock reaches nothing else.
type Server struct {
	Logf func(format string, args ...any)

	mu      sync.Mutex
	volumes []VolumeState
}

// SetVolumes records how mounting the volumes went, for info to report.
func (s *Server) SetVolumes(v []VolumeState) {
	s.mu.Lock()
	s.volumes = v
	s.mu.Unlock()
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Serve handles each connection accept returns, until it fails.
func (s *Server) Serve(accept func() (io.ReadWriteCloser, error)) error {
	for {
		c, err := accept()
		if err != nil {
			return err
		}
		go s.Handle(c)
	}
}

// Handle serves the one request a connection carries, and closes it.
func (s *Server) Handle(conn io.ReadWriteCloser) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	var req Request
	if err := readLine(br, &req); err != nil {
		s.logf("request: %v", err)
		return
	}
	switch req.Op {
	case "info":
		_ = writeLine(conn, Response{Guest: s.info()})
	case "exec":
		if req.Exec == nil || len(req.Exec.Argv) == 0 {
			_ = writeLine(conn, Response{Err: "exec: no command"})
			return
		}
		s.exec(conn, br, req.Exec)
	case "stat":
		fi, err := stat(req.Path)
		_ = writeLine(conn, errResponse(err, Response{File: fi}))
	case "readdir":
		names, err := readDir(req.Path)
		_ = writeLine(conn, errResponse(err, Response{Names: names}))
	case "tree":
		s.tree(conn, req.Path)
	case "read":
		s.read(conn, req.Path)
	case "write":
		err := write(br, req.Path, req.Size, req.Mode)
		_ = writeLine(conn, errResponse(err, Response{}))
	case "mkdir":
		mode := req.Mode
		if mode == 0 {
			mode = 0o755
		}
		_ = writeLine(conn, errResponse(mkdir(req.Path, mode), Response{}))
	case "probe":
		if req.Probe == nil {
			_ = writeLine(conn, Response{Err: "probe: nothing to probe"})
			return
		}
		reach, detail := probe(*req.Probe)
		_ = writeLine(conn, Response{Reach: reach, Detail: detail})
	case "dial":
		s.dial(conn, br, req.Addr, req.Framed)
	default:
		_ = writeLine(conn, Response{Err: "unknown op " + req.Op})
	}
}

func errResponse(err error, ok Response) Response {
	if err == nil {
		return ok
	}
	return Response{Err: err.Error(), NotFound: errors.Is(err, fs.ErrNotExist)}
}

func (s *Server) info() *Info {
	in := &Info{Protocol: Protocol, OS: runtime.GOOS, Arch: runtime.GOARCH}
	in.Hostname, _ = os.Hostname()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() {
			continue
		}
		if v4 := n.IP.To4(); v4 != nil {
			in.IPv4 = append(in.IPv4, v4.String())
		} else {
			in.IPv6 = append(in.IPv6, n.IP.String())
		}
	}
	s.mu.Lock()
	in.Volumes = append([]VolumeState(nil), s.volumes...)
	s.mu.Unlock()
	return in
}

// --- files ----------------------------------------------------------------

func fileInfo(fi fs.FileInfo) *FileInfo {
	out := &FileInfo{Mode: fi.Mode().Perm() | fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky), Modified: fi.ModTime()}
	switch {
	case fi.Mode().IsRegular():
		out.Type, out.Size = "file", fi.Size()
	case fi.IsDir():
		out.Type = "directory"
	case fi.Mode()&fs.ModeSymlink != 0:
		out.Type = "symlink"
	default:
		out.Type = "other"
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		out.UID, out.GID = int(st.Uid), int(st.Gid)
	}
	return out
}

// stat does not follow a symlink: a link is reported as one, as Incus does.
func stat(path string) (*FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s: not an absolute path", path)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	return fileInfo(fi), nil
}

func readDir(path string) ([]string, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s: not an absolute path", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// tree sends every path under dir, a directory before what it holds and
// each directory's names in order, one line each, then a line saying it is
// done. One line, however many paths: a reply of a million would not fit in
// one.
func (s *Server) tree(conn io.Writer, dir string) {
	if _, err := stat(dir); err != nil {
		_ = writeLine(conn, errResponse(err, Response{}))
		return
	}
	bw := bufio.NewWriterSize(conn, 64<<10)
	if err := writeLine(bw, Response{}); err != nil {
		return
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		return writeLine(bw, Response{Entry: &TreeEntry{Rel: filepath.ToSlash(rel), File: *fileInfo(fi)}})
	})
	if err != nil {
		_ = writeLine(bw, errResponse(err, Response{}))
	} else {
		_ = writeLine(bw, Response{Done: true})
	}
	_ = bw.Flush()
}

// mkdir makes path and the parents it lacks, and gives path the mode asked
// for when it made it, whatever this process's umask.
func mkdir(path string, mode fs.FileMode) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s: not an absolute path", path)
	}
	if fi, err := os.Stat(path); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s exists and is not a directory", path)
		}
		return nil
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// read sends a regular file: its header, then exactly its size in bytes.
// Anything else is answered with what it is and no content.
func (s *Server) read(conn io.Writer, path string) {
	fi, err := stat(path)
	if err != nil {
		_ = writeLine(conn, errResponse(err, Response{}))
		return
	}
	if fi.Type != "file" {
		_ = writeLine(conn, Response{File: fi})
		return
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		_ = writeLine(conn, errResponse(err, Response{}))
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = writeLine(conn, errResponse(fmt.Errorf("%s changed while it was read", path), Response{}))
		return
	}
	fi = fileInfo(st)
	if err := writeLine(conn, Response{File: fi, Size: fi.Size}); err != nil {
		return
	}
	if _, err := io.CopyN(conn, f, fi.Size); err != nil {
		s.logf("read %s: %v", path, err)
	}
}

// write replaces path with the size bytes that follow, atomically: a reader
// in the guest sees the old file or the new one, never half of it. The
// directory has to exist, as it does for Incus.
func write(r io.Reader, path string, size int64, mode fs.FileMode) error {
	if !filepath.IsAbs(path) {
		_, _ = io.CopyN(io.Discard, r, size)
		return fmt.Errorf("%s: not an absolute path", path)
	}
	if mode == 0 {
		mode = 0o644
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rig-write-*")
	if err != nil {
		_, _ = io.CopyN(io.Discard, r, size)
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.CopyN(tmp, r, size); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// --- exec -------------------------------------------------------------------

// frames serialises the frames two output streams write to one connection.
type frames struct {
	mu sync.Mutex
	w  io.Writer
}

func (f *frames) send(typ byte, p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return writeFrame(f.w, typ, p)
}

type stream struct {
	f   *frames
	typ byte
}

func (s stream) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += maxFrame {
		end := min(off+maxFrame, len(p))
		if err := s.f.send(s.typ, p[off:end]); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

// environ is the command's whole environment: a root login's, then what the
// request adds. guestd's own is not passed on.
func environ(req *ExecRequest) []string {
	home := "/root"
	path := "/run/wrappers/bin:/run/current-system/sw/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if runtime.GOOS == "darwin" {
		home = "/var/root"
		path = "/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	env := map[string]string{"HOME": home, "USER": "root", "LOGNAME": "root", "PATH": path, "LANG": "C.UTF-8"}
	if req.TTY {
		env["TERM"] = "xterm-256color"
	}
	for k, v := range req.Env {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// lookPath finds a command the way the command's own environment would:
// guestd's PATH, under systemd, is not a login's.
func lookPath(file string, env []string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	pathEnv := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathEnv = v
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in %s", file, pathEnv)
}

func (s *Server) exec(conn io.ReadWriteCloser, br *bufio.Reader, req *ExecRequest) {
	env := environ(req)
	bin, err := lookPath(req.Argv[0], env)
	if err != nil {
		_ = writeLine(conn, Response{Err: "exec: " + err.Error()})
		return
	}
	cmd := exec.Command(bin, req.Argv[1:]...)
	cmd.Args[0] = req.Argv[0]
	cmd.Env = env
	cmd.Dir = req.Dir
	// Output a background child keeps open does not hold the answer up for
	// longer than this once the command itself has exited.
	cmd.WaitDelay = 2 * time.Second
	out := &frames{w: conn}

	var stdin io.WriteCloser
	var master *os.File
	if req.TTY {
		m, slave, err := openPTY()
		if err != nil {
			_ = writeLine(conn, Response{Err: "exec: no terminal: " + err.Error()})
			return
		}
		master = m
		defer master.Close()
		setWinsize(master, req.Rows, req.Cols)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		err = cmd.Start()
		slave.Close()
		if err != nil {
			_ = writeLine(conn, Response{Err: "exec: " + err.Error()})
			return
		}
		stdin = master
	} else {
		cmd.Stdout = stream{out, frameStdout}
		cmd.Stderr = stream{out, frameStderr}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if req.Stdin {
			w, err := cmd.StdinPipe()
			if err != nil {
				_ = writeLine(conn, Response{Err: "exec: " + err.Error()})
				return
			}
			stdin = w
		}
		// The output waits for the answer that says the command started:
		// exec starts copying it inside Start, and a quick command's first
		// frame would otherwise go ahead of that answer.
		out.mu.Lock()
		if err := cmd.Start(); err != nil {
			out.mu.Unlock()
			_ = writeLine(conn, Response{Err: "exec: " + err.Error()})
			return
		}
	}
	pid := cmd.Process.Pid
	err = writeLine(conn, Response{})
	if !req.TTY {
		out.mu.Unlock()
	}
	if err != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return
	}

	// The client's frames: input, its end, resizes and signals. A client that
	// goes away takes the command with it.
	exited := make(chan struct{})
	go func() {
		for {
			typ, p, err := readFrame(br)
			if err != nil {
				select {
				case <-exited:
				default:
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
				return
			}
			switch typ {
			case frameStdin:
				if stdin != nil {
					_, _ = stdin.Write(p)
				}
			case frameStdinEOF:
				switch {
				case master != nil:
					_, _ = master.Write([]byte{4}) // ^D, which a terminal reads as the end
				case stdin != nil:
					stdin.Close()
				}
			case frameResize:
				if master != nil && len(p) == 4 {
					setWinsize(master, binary.BigEndian.Uint16(p), binary.BigEndian.Uint16(p[2:]))
				}
			case frameSignal:
				if len(p) == 4 {
					_ = syscall.Kill(-pid, syscall.Signal(binary.BigEndian.Uint32(p)))
				}
			}
		}
	}()

	var copied chan struct{}
	if master != nil {
		copied = make(chan struct{})
		go func() {
			defer close(copied)
			_, _ = io.Copy(stream{out, frameStdout}, master)
		}()
	}
	_ = cmd.Wait()
	close(exited)
	if copied != nil {
		// The terminal's last output, unless a background child holds it open.
		select {
		case <-copied:
		case <-time.After(2 * time.Second):
		}
	}
	var code [4]byte
	binary.BigEndian.PutUint32(code[:], uint32(int32(exitCode(cmd.ProcessState))))
	_ = out.send(frameExit, code[:])
}

// --- probes and dials ----------------------------------------------------------

// probe answers whether addr answers mech from here. The detail says why
// not, in words a report can carry.
func probe(p ProbeRequest) (bool, string) {
	timeout := p.Timeout
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 4 * time.Second
	}
	switch p.Mech {
	case "tcp":
		c, err := net.DialTimeout("tcp", p.Addr, timeout)
		if err != nil {
			return false, dialDetail(err)
		}
		c.Close()
		return true, ""
	case "dns":
		return dnsProbe(p.Addr, timeout)
	case "icmp":
		return icmpProbe(p.Addr, timeout)
	}
	return false, "no such probe: " + p.Mech
}

func dialDetail(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "no answer"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "unreachable"
	}
	return err.Error()
}

// dnsQuery is example.com's A record, id 0x1234, recursion desired.
var dnsQuery = []byte("\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01")

// dnsProbe sends a real query and waits for a real answer: UDP gives no other
// signal that the packet arrived.
func dnsProbe(addr string, timeout time.Duration) (bool, string) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "53")
	}
	c, err := net.Dial("udp", addr)
	if err != nil {
		return false, dialDetail(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.Write(dnsQuery); err != nil {
		return false, dialDetail(err)
	}
	buf := make([]byte, 1500)
	n, err := c.Read(buf)
	if err != nil {
		return false, dialDetail(err)
	}
	if n < 2 || buf[0] != 0x12 || buf[1] != 0x34 {
		return false, "an answer to some other query"
	}
	return true, ""
}

// fromFrames writes the client's stdin frames to w until the client ends
// its side, which it reports; a connection that ends first is not an end.
func fromFrames(w io.Writer, br *bufio.Reader) bool {
	for {
		typ, p, err := readFrame(br)
		if err != nil {
			return false
		}
		switch typ {
		case frameStdin:
			if _, err := w.Write(p); err != nil {
				return false
			}
		case frameStdinEOF:
			return true
		}
	}
}

// dial connects to addr from inside the guest and carries the connection's
// bytes both ways, for `rig forward`.
func (s *Server) dial(conn io.ReadWriteCloser, br *bufio.Reader, addr string, framed bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		_ = writeLine(conn, Response{Err: "dial " + addr + ": " + dialDetail(err)})
		return
	}
	defer c.Close()
	if err := writeLine(conn, Response{Framed: framed}); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		if framed {
			if !fromFrames(c, br) {
				// The client went away without ending its side: so does
				// the connection.
				c.Close()
			}
		} else {
			_, _ = io.Copy(c, br)
		}
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, c)
		// The target has said all it will. The host learns so from a
		// shutdown of the connection's sending side, or, where it has none,
		// from its close; waiting for the host to finish first hung every
		// server that closes first.
		if !closeWrite(conn) {
			conn.Close()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// closeWrite shuts down the sending side of c, and says whether it could.
// A vsock connection is an *os.File, whose Fd would make it blocking.
func closeWrite(c any) bool {
	switch c := c.(type) {
	case interface{ CloseWrite() error }:
		return c.CloseWrite() == nil
	case syscall.Conn:
		raw, err := c.SyscallConn()
		if err != nil {
			return false
		}
		var serr error
		if err := raw.Control(func(fd uintptr) { serr = syscall.Shutdown(int(fd), syscall.SHUT_WR) }); err != nil {
			return false
		}
		return serr == nil
	}
	return false
}

// Mount mounts the volumes boot names, and returns how each went.
func (s *Server) Mount(b Boot) []VolumeState {
	var out []VolumeState
	for _, v := range b.Volumes {
		st := VolumeState{Name: v.Name, Target: v.Target}
		formatted, err := mountVolume(v)
		st.Formatted = formatted
		if err != nil {
			st.Err = strings.TrimSpace(err.Error())
			s.logf("volume %s: %v", v.Name, err)
		}
		out = append(out, st)
	}
	s.SetVolumes(out)
	return out
}
