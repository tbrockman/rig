package vz

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/tbrockman/rig/internal/backend"
	"github.com/tbrockman/rig/internal/guestd"
	"github.com/tbrockman/rig/internal/tty"
)

// GuestSubnet is the network every guest is alone on; internal/netstack
// serves it.
var GuestSubnet = netip.MustParsePrefix("192.168.127.0/24")

// Gateway is the guest's router, resolver and DHCP server: the holder.
var Gateway = netip.MustParseAddr("192.168.127.1")

// Client is the backend: the store, and the guests through their holders.
type Client struct {
	S *Store
}

var _ backend.Backend = (*Client)(nil)

// New opens the store at its default place.
func New() (*Client, error) {
	root, err := DefaultRoot()
	if err != nil {
		return nil, err
	}
	s, err := Open(root)
	if err != nil {
		return nil, err
	}
	return &Client{S: s}, nil
}

func (c *Client) Kind() string { return "vz" }

// instance is a record as rig's verbs read an Incus instance.
func (c *Client) instance(r *Record) *backend.Instance {
	st, _ := c.S.State(r.Name)
	inst := &backend.Instance{
		Name:            r.Name,
		Status:          st.State,
		Architecture:    r.Architecture,
		Config:          map[string]string{},
		Devices:         map[string]backend.Device{},
		ExpandedDevices: map[string]backend.Device{},
	}
	for k, v := range r.Config {
		inst.Config[k] = v
	}
	inst.Config[OSKey] = r.OS
	for k, d := range r.Devices {
		inst.Devices[k] = d
		inst.ExpandedDevices[k] = d
	}
	return inst
}

// OSKey is where a VM's guest system shows in its config, for the verbs
// that care: it is a fact about the VM's disk, set when it is made.
const OSKey = "volatile.rig.os"

func (c *Client) Instances() ([]backend.Instance, error) {
	recs, err := c.S.Records()
	if err != nil {
		return nil, err
	}
	out := make([]backend.Instance, 0, len(recs))
	for _, r := range recs {
		out = append(out, *c.instance(r))
	}
	return out, nil
}

func (c *Client) Instance(name string) (*backend.Instance, string, error) {
	r, err := c.S.Record(name)
	if err != nil {
		return nil, "", err
	}
	return c.instance(r), "", nil
}

func (c *Client) Exists(name string) bool { return c.S.Exists(name) }

func (c *Client) SetConfigKey(name, key, value string) error {
	return c.S.SetConfig(name, map[string]string{key: value})
}

func (c *Client) SetConfigKeys(name string, kv map[string]string) error {
	return c.S.SetConfig(name, kv)
}

// Guest is a client for rig-guestd in name.
func (c *Client) Guest(name string) *guestd.Client {
	return &guestd.Client{Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return c.S.DialGuest(ctx, name)
	}}
}

func (c *Client) guestOS(name string) (string, error) {
	r, err := c.S.Record(name)
	if err != nil {
		return "", err
	}
	return r.OS, nil
}

// Exec runs command as Incus does on Linux: in a root login shell, the
// command in the environment rather than in quotes, and a non-zero exit as
// an ExitError. A macOS guest's shell is zsh.
func (c *Client) Exec(name, command string, o backend.ExecOpts) (string, error) {
	gos, err := c.guestOS(name)
	if err != nil {
		return "", err
	}
	ctx := context.Background()
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	env := map[string]string{}
	for k, v := range o.Env {
		env[k] = v
	}
	env["RIG_COMMAND"] = command
	shell := "bash"
	if gos == OSMacOS {
		shell = "/bin/zsh"
	}
	script := "exec " + shell + ` -c "$RIG_COMMAND"`
	if o.Dir != "" {
		env["RIG_DIR"] = o.Dir
		script = `cd "$RIG_DIR" && ` + script
	}
	var out bytes.Buffer
	stdio := guestd.Stdio{Out: &out, Err: &out}
	if o.Streaming {
		stdio.Out, stdio.Err = os.Stdout, os.Stderr
	}
	if o.Stdin {
		stdio.In = os.Stdin
	}
	code, err := c.Guest(name).Exec(ctx, guestd.ExecRequest{Argv: []string{shell, "-lc", script}, Env: env}, stdio)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return out.String(), fmt.Errorf("exec in %s timed out after %s", name, o.Timeout)
		}
		return out.String(), err
	}
	text := strings.TrimRight(out.String(), "\n")
	if code != 0 {
		return text, &backend.ExitError{Code: code, Output: text}
	}
	return text, nil
}

// Shell runs an interactive login shell in the guest, on a terminal.
func (c *Client) Shell(name string) error {
	gos, err := c.guestOS(name)
	if err != nil {
		return err
	}
	argv := []string{"bash", "-l"}
	if gos == OSMacOS {
		argv = []string{"/bin/zsh", "-l"}
	}
	rows, cols := tty.Size(os.Stdout)
	resize := make(chan [2]uint16, 1)
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			r, c := tty.Size(os.Stdout)
			select {
			case resize <- [2]uint16{uint16(r), uint16(c)}:
			default:
			}
		}
	}()
	if restore, err := tty.MakeRaw(os.Stdin); err == nil {
		defer restore()
	}
	code, err := c.Guest(name).Exec(context.Background(), guestd.ExecRequest{
		Argv: argv, TTY: true, Rows: uint16(rows), Cols: uint16(cols),
	}, guestd.Stdio{In: os.Stdin, Out: os.Stdout, Resize: resize})
	if err != nil {
		return err
	}
	if code != 0 {
		return &backend.ExitError{Code: code}
	}
	return nil
}

// WaitAgent polls until rig-guestd answers.
func (c *Client) WaitAgent(name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := c.Guest(name).Info(ctx)
		cancel()
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrNotRunning) {
			return fmt.Errorf("%s stopped while rig waited for its agent; look at:  rig logs %s", name, name)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("guest agent in %s did not come up within %s: %v", name, timeout, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// WaitAddress polls until the guest holds its address.
func (c *Client) WaitAddress(name string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		addr, err := c.GlobalIPv4(name)
		if err == nil && addr != "" {
			return addr, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("%s had no IPv4 address within %s", name, timeout)
		}
		time.Sleep(2 * time.Second)
	}
}

// GlobalIPv4 is the guest's address on its network, as the guest reports it.
// It is not an address this host can reach: only the holder's stack can.
func (c *Client) GlobalIPv4(name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in, err := c.Guest(name).Info(ctx)
	if err != nil {
		return "", err
	}
	var fallback string
	for _, a := range in.IPv4 {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			continue
		}
		if GuestSubnet.Contains(ip) {
			return a, nil
		}
		if fallback == "" || a < fallback {
			fallback = a
		}
	}
	return fallback, nil
}

// consoleMax is as much of the console log as ConsoleLog returns: the end.
const consoleMax = 4 << 20

func (c *Client) ConsoleLog(name string) (string, error) {
	if !c.S.Exists(name) {
		return "", fmt.Errorf("%w: %s", ErrNoVM, name)
	}
	f, err := os.Open(filepath.Join(c.S.VMDir(name), ConsoleFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > consoleMax {
		_, _ = f.Seek(st.Size()-consoleMax, io.SeekStart)
	}
	b, err := io.ReadAll(f)
	return string(b), err
}

// --- files ---------------------------------------------------------------------

func fileInfo(fi *guestd.FileInfo) backend.FileInfo {
	if fi == nil {
		return backend.FileInfo{}
	}
	return backend.FileInfo{Type: fi.Type, Mode: fi.Mode, Size: fi.Size, Modified: fi.Modified}
}

func bg() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Minute)
}

// PushDir copies the contents of hostDir into guestDir, making it, as the
// Incus backend does.
func (c *Client) PushDir(name, hostDir, guestDir string) (int, error) {
	info, err := os.Stat(hostDir)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", hostDir)
	}
	if err := c.Mkdir(name, guestDir, 0o755); err != nil {
		return 0, err
	}
	var dirs, files []string
	err = filepath.WalkDir(hostDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(hostDir, p)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, rel)
		} else if d.Type().IsRegular() {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	sort.Strings(dirs)
	for _, rel := range dirs {
		if err := c.Mkdir(name, path.Join(guestDir, filepath.ToSlash(rel)), 0o755); err != nil {
			return 0, err
		}
	}
	for _, rel := range files {
		src := filepath.Join(hostDir, rel)
		st, err := os.Stat(src)
		if err != nil {
			return 0, err
		}
		if err := c.PushFile(name, src, path.Join(guestDir, filepath.ToSlash(rel)), st.Mode().Perm()); err != nil {
			return 0, fmt.Errorf("pushing %s: %w", rel, err)
		}
	}
	return len(files), nil
}

func (c *Client) PushFile(name, hostPath, guestPath string, mode fs.FileMode) error {
	f, err := os.Open(hostPath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	ctx, cancel := bg()
	defer cancel()
	return c.Guest(name).Write(ctx, guestPath, f, st.Size(), mode.Perm())
}

func (c *Client) WriteFile(name, guestPath string, content []byte, mode fs.FileMode) error {
	ctx, cancel := bg()
	defer cancel()
	return c.Guest(name).Write(ctx, guestPath, bytes.NewReader(content), int64(len(content)), mode.Perm())
}

func (c *Client) Mkdir(name, guestPath string, mode fs.FileMode) error {
	ctx, cancel := bg()
	defer cancel()
	return c.Guest(name).Mkdir(ctx, guestPath, mode.Perm())
}

func (c *Client) Stat(name, guestPath string) (backend.FileInfo, error) {
	ctx, cancel := bg()
	defer cancel()
	fi, err := c.Guest(name).Stat(ctx, guestPath)
	if err != nil {
		return backend.FileInfo{}, err
	}
	return fileInfo(fi), nil
}

func (c *Client) ReadDir(name, guestDir string) ([]string, error) {
	ctx, cancel := bg()
	defer cancel()
	return c.Guest(name).ReadDir(ctx, guestDir)
}

func (c *Client) PullTo(name, guestPath string, w io.Writer) (backend.FileInfo, error) {
	ctx, cancel := bg()
	defer cancel()
	bw := bufio.NewWriterSize(w, 1<<20)
	fi, err := c.Guest(name).Read(ctx, guestPath, bw)
	var naf *guestd.NotAFile
	if errors.As(err, &naf) {
		return fileInfo(fi), &backend.NotAFileError{Path: guestPath, Type: naf.Type}
	}
	if err != nil {
		return fileInfo(fi), err
	}
	return fileInfo(fi), bw.Flush()
}

func (c *Client) Pull(name, guestPath string) ([]byte, error) {
	var b bytes.Buffer
	if _, err := c.PullTo(name, guestPath, &b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Tree lists everything under guestDir, each directory before what it
// contains, in one request however many entries there are.
func (c *Client) Tree(name, guestDir string) ([]backend.GuestEntry, error) {
	ctx, cancel := bg()
	defer cancel()
	entries, err := c.Guest(name).Tree(ctx, guestDir)
	if err != nil {
		return nil, err
	}
	out := make([]backend.GuestEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, backend.GuestEntry{Rel: e.Rel, FileInfo: fileInfo(&e.File)})
	}
	return out, nil
}
