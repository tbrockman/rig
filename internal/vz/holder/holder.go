//go:build darwin

// Package holder runs one VM through Apple's Virtualization.framework, for as
// long as the VM runs: `rig start` launches it under launchd as rig's hidden
// holder verb. It owns everything the VM is given — its disks, the userspace
// network that is the VM's only way out (internal/netstack), its published
// ports and forwards — and answers rig's other verbs on a unix socket
// (internal/vz's Request). When the VM stops, it exits.
package holder

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/Code-Hex/vz/v3"
	"golang.org/x/sys/unix"

	"github.com/tbrockman/rig/internal/guestd"
	"github.com/tbrockman/rig/internal/netstack"
	"github.com/tbrockman/rig/internal/proxy"
	rvz "github.com/tbrockman/rig/internal/vz"
	"github.com/tbrockman/rig/internal/vz/guestdbin"
)

var guestdFor = guestdbin.For

// parseMAC reads the VM's MAC address.
func parseMAC(s string) (net.HardwareAddr, error) {
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		return nil, fmt.Errorf("the VM's MAC address %q: %v", s, err)
	}
	return hw, nil
}

type holder struct {
	s    *rvz.Store
	name string
	dir  string
	rec  *rvz.Record
	logf func(string, ...any)

	vm   *vz.VirtualMachine
	sock *vz.VirtioSocketDevice
	net  *netstack.Stack

	mu      sync.Mutex
	state   string
	detail  string
	started time.Time
	beat    time.Time // the guest agent's last heartbeat
	beating bool      // a heartbeat connection is open
	fwds    map[int]net.Listener
	pubs    []string
	stopWhy string      // who asked for the stop under way, for exit.json
	bootID  string      // the guest's boot, as rig-guestd last named it
	reboots int         // how often the guest has rebooted in this run
	boot    guestd.Boot // what rig-guestd is told when it says hello

	stopped chan struct{} // closed when the VM has stopped
	// replying counts the stop requests still to be answered: the VM's
	// stop ends the holder, which would otherwise hang up on whoever asked.
	replying sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

func (h *holder) set(state, detail string) {
	h.mu.Lock()
	h.state, h.detail = state, detail
	h.mu.Unlock()
	if detail != "" {
		h.logf("%s: %s", state, detail)
	} else {
		h.logf("%s", state)
	}
}

// Run holds name's VM until it stops. It returns once the VM has stopped and
// everything the VM was given has been taken down.
func Run(s *rvz.Store, name string) error {
	logf := func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, "%s rig-holder %s: %s\n", time.Now().Format(time.RFC3339), name, fmt.Sprintf(f, a...))
	}
	dir := s.VMDir(name)
	// One holder per VM, for as long as it runs.
	lk, err := os.OpenFile(filepath.Join(dir, ".holder.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lk.Close()
	if err := unix.Flock(int(lk.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("%s already has a holder", name)
	}
	rec, err := s.Record(name)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &holder{s: s, name: name, dir: dir, rec: rec, logf: logf, state: rvz.StateStarting,
		stopped: make(chan struct{}), ctx: ctx, cancel: cancel, fwds: map[int]net.Listener{}}

	sockPath, err := s.Socket(name)
	if err != nil {
		return err
	}
	_ = os.Remove(sockPath) // the lock says no holder is using it
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	_ = os.Chmod(sockPath, 0o600)
	defer func() {
		ln.Close()
		os.Remove(sockPath)
	}()
	go h.serve(ln)

	err = h.run()
	h.takeDown()
	if err != nil {
		h.set(rvz.StateError, err.Error())
		h.writeExit("could not start: " + err.Error())
		// Answer whoever is waiting on the start a little longer, then go.
		time.Sleep(3 * time.Second)
		return err
	}
	return nil
}

// run starts the VM and waits for it to stop.
func (h *holder) run() error {
	vols, volPaths, err := volumes(h.s, h.rec)
	if err != nil {
		return err
	}
	var serials []string
	for _, v := range vols {
		serials = append(serials, v.Serial)
	}
	if err := share(h.dir, h.rec); err != nil {
		return err
	}
	h.boot = guestd.Boot{Hostname: h.name, Volumes: vols}
	var nicFile *os.File
	if hasNIC(h.rec) {
		mac, err := parseMAC(h.rec.Config[rvz.MACKey])
		if err != nil {
			return err
		}
		link, nicEnd, err := netstack.Link()
		if err != nil {
			return err
		}
		nicFile = nicEnd
		ncfg := netstack.Config{GuestMAC: mac, Judge: netstack.HostJudge, Logf: h.logf}
		if port := recordedProxyPort(h.rec); port != 0 {
			// The guest's proxy listens on a Unix socket only this user can
			// open, which the guest reaches at its gateway through here.
			sock, err := proxy.MacInstanceFor(h.rec.Name, port, netstack.Gateway.String()).Socket()
			if err != nil {
				h.logf("holder: no way to the guest's proxy: %v", err)
			} else {
				ncfg.Relays = map[uint16]netstack.Relay{uint16(port): {Network: "unix", Address: sock}}
				h.logf("holder: %s:%d leads to the guest's proxy, at %s", netstack.Gateway, port, sock)
			}
		}
		h.net, err = netstack.New(link, ncfg)
		if err != nil {
			nicEnd.Close()
			return err
		}
	}
	cfg, err := configure(h.dir, h.rec, nicFile, h.rec.Config[rvz.MACKey], volPaths, serials)
	if err != nil {
		return err
	}
	if h.vm, err = vz.NewVirtualMachine(cfg); err != nil {
		return err
	}
	if nicFile != nil {
		nicFile.Close() // the framework holds its own
	}
	if err := h.vm.Start(); err != nil {
		return fmt.Errorf("the framework did not start it: %w", err)
	}
	if socks := h.vm.SocketDevices(); len(socks) > 0 {
		h.sock = socks[0]
	}
	h.mu.Lock()
	h.started = time.Now()
	h.mu.Unlock()
	h.set(rvz.StateRunning, "")
	if err := h.listenHeartbeat(); err != nil {
		h.logf("heartbeat: %v", err)
	}
	if err := h.publish(); err != nil {
		h.logf("WARNING: %v", err)
		h.set(rvz.StateRunning, err.Error())
	}
	if err := h.startForwards(recordedForwards(h.rec)); err != nil {
		h.logf("WARNING: forwards: %v", err)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sig)
	states := h.vm.StateChangedNotify()
	for {
		select {
		case st := <-states:
			h.logf("the framework says %s", st)
			switch st {
			case vz.VirtualMachineStateStopped:
				h.mu.Lock()
				why := h.stopWhy
				h.mu.Unlock()
				if why == "" {
					// The framework restarts nothing: a guest's reboot, and a
					// panicked kernel's (panic=5), end here too.
					why = "the guest shut down, rebooted or panicked; rig logs " + h.name + " says which"
				}
				h.writeExit(why)
				return nil
			case vz.VirtualMachineStateError:
				h.writeExit("the framework stopped it with an error")
				return errors.New("the framework stopped the VM with an error")
			}
		case s := <-sig:
			h.logf("%s: stopping the VM now", s)
			h.mu.Lock()
			h.stopWhy = "the holder was sent " + s.String()
			h.mu.Unlock()
			h.forceStop()
		case <-h.stopped:
			return nil
		}
	}
}

// takeDown ends what the VM was given.
func (h *holder) takeDown() {
	answered := make(chan struct{})
	go func() { h.replying.Wait(); close(answered) }()
	select {
	case <-answered:
	case <-time.After(3 * time.Second):
	}
	h.cancel()
	h.mu.Lock()
	for p, l := range h.fwds {
		l.Close()
		delete(h.fwds, p)
	}
	h.mu.Unlock()
	if h.net != nil {
		h.net.Close()
	}
}

// exitFile says why the VM last stopped, for `rig status`.
const exitFile = "exit.json"

func (h *holder) writeExit(why string) {
	b, _ := json.Marshal(map[string]any{"time": time.Now().UTC(), "why": why})
	_ = os.WriteFile(filepath.Join(h.dir, exitFile), b, 0o600)
}

func (h *holder) forceStop() {
	if h.vm != nil && h.vm.CanStop() {
		if err := h.vm.Stop(); err != nil {
			h.logf("stop: %v", err)
		}
	}
}

// stop asks the guest to shut down, then pulls the plug when timeout runs
// out, and returns once the VM has stopped.
func (h *holder) stop(timeout time.Duration, force bool) error {
	if h.vm == nil {
		return errors.New("there is no VM to stop")
	}
	h.set(rvz.StateStopping, "")
	h.mu.Lock()
	h.stopWhy = "rig stop"
	if force {
		h.stopWhy = "rig stop --force"
	}
	h.mu.Unlock()
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	if !force && h.vm.CanRequestStop() {
		if _, err := h.vm.RequestStop(); err != nil {
			h.logf("asking the guest to stop: %v", err)
			force = true
		}
	} else {
		force = true
	}
	// A macOS guest takes the framework's request as a press of its power
	// button, which shuts nothing down; asked by rig-guestd, it shuts itself
	// down in seconds.
	if !force && h.rec.OS == rvz.OSMacOS {
		go h.shutdownGuest(timeout)
	}
	deadline := time.After(timeout)
	if force {
		h.forceStop()
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for h.vm.State() != vz.VirtualMachineStateStopped {
		select {
		case <-deadline:
			h.logf("the guest did not stop within %s; pulling the plug", timeout)
			h.mu.Lock()
			h.stopWhy = fmt.Sprintf("rig stop: the guest did not shut down within %s, so the plug was pulled", timeout)
			h.mu.Unlock()
			h.forceStop()
			deadline = time.After(30 * time.Second)
		case <-tick.C:
		}
	}
	return nil
}

// shutdownGuest asks rig-guestd to shut the guest down. Its connection ends
// as the guest goes, so the answer is not what tells: the VM's state is.
func (h *holder) shutdownGuest(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(h.ctx, timeout)
	defer cancel()
	h.logf("asking rig-guestd to shut the guest down")
	_, _ = h.guestClient().Exec(ctx, guestd.ExecRequest{Argv: []string{"/sbin/shutdown", "-h", "now"}},
		guestd.Stdio{Out: io.Discard, Err: io.Discard})
}

// --- the guest agent ------------------------------------------------------------

// listenHeartbeat takes rig-guestd's calls, which say it is there.
func (h *holder) listenHeartbeat() error {
	if h.sock == nil {
		return errors.New("no vsock device")
	}
	l, err := h.sock.Listen(guestd.HeartbeatPort)
	if err != nil {
		return err
	}
	go func() { <-h.ctx.Done(); l.Close() }()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go h.heartbeat(c)
		}
	}()
	return nil
}

func (h *holder) heartbeat(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var hello guestd.Hello
	if err := json.Unmarshal(line, &hello); err != nil {
		return
	}
	// The answer is what rig-guestd needs at boot: its name, its volumes.
	if b, err := json.Marshal(h.boot); err == nil {
		if _, err := c.Write(append(b, '\n')); err != nil {
			return
		}
	}
	h.mu.Lock()
	rebooted := hello.Boot != "" && h.bootID != "" && hello.Boot != h.bootID
	if hello.Boot != "" {
		h.bootID = hello.Boot
	}
	if rebooted {
		h.reboots++
	}
	h.beating, h.beat = true, time.Now()
	h.mu.Unlock()
	if rebooted {
		h.logf("the guest rebooted, inside this run (a panicked kernel reboots too: rig logs %s says which)", h.name)
	}
	h.logf("rig-guestd is up (protocol %d, %s/%s)", hello.Protocol, hello.OS, hello.Arch)
	defer func() {
		h.mu.Lock()
		h.beating = false
		h.mu.Unlock()
	}()
	buf := make([]byte, 64)
	for {
		if _, err := br.Read(buf); err != nil {
			return
		}
		h.mu.Lock()
		h.beat = time.Now()
		h.mu.Unlock()
	}
}

// agentFresh says whether rig-guestd has said it is there lately.
func (h *holder) agentFresh() (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.beat.IsZero():
		return false, "rig-guestd has not started in the guest yet"
	case !h.beating:
		return false, "rig-guestd in the guest went away " + time.Since(h.beat).Round(time.Second).String() + " ago"
	case time.Since(h.beat) > 3*guestd.HeartbeatEvery:
		return false, "the guest has not answered for " + time.Since(h.beat).Round(time.Second).String() + ": hung, or its kernel panicked (rig logs " + h.name + ")"
	}
	return true, ""
}

// connectGuest opens a vsock connection to rig-guestd. The framework never
// answers a connect to a port nothing listens on, so it is tried only while
// the agent's heartbeat is fresh, and bounded even so.
func (h *holder) connectGuest(ctx context.Context) (net.Conn, error) {
	if ok, why := h.agentFresh(); !ok {
		return nil, errors.New(why)
	}
	type result struct {
		c   *vz.VirtioSocketConnection
		err error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := h.sock.Connect(guestd.Port)
		ch <- result{c, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		return r.c, nil
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.c != nil {
				r.c.Close()
			}
		}()
		return nil, errors.New("rig-guestd did not take the connection")
	}
}

func (h *holder) guestClient() *guestd.Client {
	return &guestd.Client{Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return h.connectGuest(ctx)
	}}
}

// --- the control socket ---------------------------------------------------------

func (h *holder) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go h.handle(c)
	}
}

func reply(c net.Conn, r rvz.Response) error {
	b, _ := json.Marshal(r)
	_, err := c.Write(append(b, '\n'))
	return err
}

func (h *holder) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var req rvz.Request
	if err := json.Unmarshal(line, &req); err != nil {
		_ = reply(c, rvz.Response{Err: "a bad request: " + err.Error()})
		return
	}
	switch req.Op {
	case "state":
		h.mu.Lock()
		r := rvz.Response{State: h.state, Detail: h.detail, PID: os.Getpid(), Started: h.started, Reboots: h.reboots}
		for p := range h.fwds {
			r.Forwards = append(r.Forwards, p)
		}
		h.mu.Unlock()
		if r.State == rvz.StateRunning && r.Detail == "" {
			if ok, why := h.agentFresh(); !ok {
				r.Detail = why
			}
		}
		r.Ports = h.published()
		_ = reply(c, r)
	case "stop":
		h.replying.Add(1)
		defer h.replying.Done()
		if err := h.stop(req.Timeout, req.Force); err != nil {
			_ = reply(c, rvz.Response{Err: err.Error()})
			return
		}
		_ = reply(c, rvz.Response{State: rvz.StateStopped})
	case "guest":
		ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
		g, err := h.connectGuest(ctx)
		cancel()
		if err != nil {
			_ = reply(c, rvz.Response{Err: h.name + ": " + err.Error()})
			return
		}
		defer g.Close()
		if err := reply(c, rvz.Response{}); err != nil {
			return
		}
		splice(bufConn{c, br}, g, false)
	case "denials":
		if h.net == nil {
			_ = reply(c, rvz.Response{})
			return
		}
		ds, last := h.net.Denials(req.Since)
		r := rvz.Response{Last: last}
		for _, d := range ds {
			r.Denials = append(r.Denials, rvz.Denial{Seq: d.Seq, Time: d.Time, Proto: d.Proto, Addr: d.Addr, Why: d.Why})
		}
		_ = reply(c, r)
	case "reach":
		ok, detail := reach(h.ctx, req.Mech, req.Addr)
		_ = reply(c, rvz.Response{Reach: ok, Detail: detail})
	case "forward":
		err := h.startForwards(req.Ports)
		r := rvz.Response{}
		if err != nil {
			r.Err = err.Error()
		}
		h.mu.Lock()
		for p := range h.fwds {
			r.Forwards = append(r.Forwards, p)
		}
		h.mu.Unlock()
		_ = reply(c, r)
	case "unforward":
		h.stopForwards(req.Ports)
		_ = reply(c, rvz.Response{})
	default:
		_ = reply(c, rvz.Response{Err: "unknown op " + req.Op})
	}
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

type closeWriter interface{ CloseWrite() error }

// splice carries a client's connection to the guest and back.
//
// When the client's side ends, halfClose says what the guest's side is
// told. A TCP connection is told only that the client sends no more, and
// the answer still comes: a client that sends its request and shuts down
// its sending side is waiting for it. A session with rig-guestd is closed
// outright, which is how rig-guestd learns that its client went away and
// that the command it runs should end.
func splice(client, guest io.ReadWriteCloser, halfClose bool) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(client, guest)
		closeWrite(client)
		close(done)
	}()
	_, _ = io.Copy(guest, client)
	if !halfClose || !closeWrite(guest) {
		guest.Close()
	}
	<-done
	guest.Close()
}

// closeWrite shuts down c's sending side, if it has one to shut.
func closeWrite(c io.ReadWriteCloser) bool {
	switch v := c.(type) {
	case closeWriter:
		return v.CloseWrite() == nil
	case bufConn:
		if cw, ok := v.Conn.(closeWriter); ok {
			return cw.CloseWrite() == nil
		}
	}
	return false
}
