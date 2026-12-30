package vz

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

// A holder's states. Starting and Stopping are on their way; a holder that
// has stopped its VM exits, so a VM with no holder is stopped.
const (
	StateStarting = "Starting"
	StateRunning  = "Running"
	StateStopping = "Stopping"
	StateStopped  = "Stopped"
	StateError    = "Error"
)

// Request is one call to a holder: a JSON line on a connection of its own.
type Request struct {
	// Op is one of:
	//   state     how the VM is
	//   stop      stop it: ask the guest, then pull the plug after Timeout,
	//             or at once with Force; answered once it has stopped
	//   guest     relay this connection to rig-guestd in the guest
	//   denials   the flows the network refused, after Since
	//   reach     whether this host reaches Addr by Mech (tcp, udp-dns, icmp),
	//             from the holder: what verify measures a refusal against
	//   forward   carry Ports from 127.0.0.1 here to the guest, until it stops
	//   unforward stop carrying Ports, or every port when none is named
	Op      string        `json:"op"`
	Timeout time.Duration `json:"timeout,omitempty"`
	Force   bool          `json:"force,omitempty"`
	Since   int           `json:"since,omitempty"`
	Mech    string        `json:"mech,omitempty"`
	Addr    string        `json:"addr,omitempty"`
	Ports   []int         `json:"ports,omitempty"`
}

// Response is a holder's answer.
type Response struct {
	Err      string    `json:"err,omitempty"`
	State    string    `json:"state,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	PID      int       `json:"pid,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Denials  []Denial  `json:"denials,omitempty"`
	Last     int       `json:"last,omitempty"`
	Reach    bool      `json:"reach,omitempty"`
	Forwards []int     `json:"forwards,omitempty"`
	// Reboots counts the guest's reboots since the VM started: the
	// framework resets a rebooting guest in place, a panicked one too.
	Reboots int      `json:"reboots,omitempty"`
	Ports   []string `json:"ports,omitempty"` // what is published, as host:port->guest/proto
}

// Denial is a flow from the guest that its network refused.
type Denial struct {
	Seq   int       `json:"seq"`
	Time  time.Time `json:"time"`
	Proto string    `json:"proto"`
	Addr  string    `json:"addr"`
	Why   string    `json:"why"`
}

// ErrNotRunning is a VM with no holder.
var ErrNotRunning = errors.New("not running")

// dialHolder connects to name's holder.
func (s *Store) dialHolder(ctx context.Context, name string) (net.Conn, error) {
	path, err := s.Socket(name)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%s is %w", name, ErrNotRunning)
		}
		return nil, fmt.Errorf("%s's holder: %w", name, err)
	}
	return c, nil
}

// bufConn reads through the reader that read the answer, so nothing it
// buffered is lost.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// openHolder sends req and reads the answer, and returns the connection for
// what follows it.
func (s *Store) openHolder(ctx context.Context, name string, req Request) (net.Conn, Response, error) {
	c, err := s.dialHolder(ctx, name)
	if err != nil {
		return nil, Response{}, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		c.Close()
		return nil, Response{}, ctxOr(ctx, err)
	}
	br := bufio.NewReader(c)
	line, err := br.ReadBytes('\n')
	if err != nil {
		c.Close()
		if errors.Is(err, io.EOF) {
			err = errors.New("the holder hung up")
		}
		return nil, Response{}, ctxOr(ctx, fmt.Errorf("%s's holder: %w", name, err))
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		c.Close()
		return nil, Response{}, fmt.Errorf("%s's holder: %w", name, err)
	}
	if resp.Err != "" {
		c.Close()
		return nil, resp, errors.New(resp.Err)
	}
	return bufConn{c, br}, resp, nil
}

func ctxOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Call makes one request of name's holder and returns its answer.
func (s *Store) Call(ctx context.Context, name string, req Request) (Response, error) {
	c, resp, err := s.openHolder(ctx, name, req)
	if err != nil {
		return resp, err
	}
	c.Close()
	return resp, nil
}

// State is how name is: its holder's state, or Stopped when it has none.
func (s *Store) State(name string) (Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := s.Call(ctx, name, Request{Op: "state"})
	if errors.Is(err, ErrNotRunning) {
		return Response{State: StateStopped}, nil
	}
	if err != nil {
		return Response{State: StateError, Detail: err.Error()}, err
	}
	return resp, nil
}

// DialGuest opens a connection to rig-guestd in name, through its holder.
func (s *Store) DialGuest(ctx context.Context, name string) (net.Conn, error) {
	c, _, err := s.openHolder(ctx, name, Request{Op: "guest"})
	return c, err
}
