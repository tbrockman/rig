// Package guestd is rig's agent inside a guest that Incus does not run: on a
// Mac, the Virtualization.framework backend ships it to every Linux and macOS
// guest, and it is what lets rig run a command, move a file or send a probe
// there. The holder relays one vsock connection per operation and reads none
// of it; this package is both ends.
//
// A connection carries one request: a JSON line, then what the operation
// needs. A file's content follows its header as exactly Size bytes. A
// command's streams are frames, a type byte and a length, both ways, until
// the exit frame.
package guestd

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"
)

// Port is the vsock port guestd listens on. It is past every TCP port, which
// is the range `rig forward` maps one to one.
const Port = 65538

// Protocol changes when a request or a frame does; a guest that runs another
// one is from another rig, and is told to restart.
const Protocol = 1

// HeartbeatPort is where guestd calls the host, once it listens: a hello
// line, then a newline every HeartbeatEvery for as long as it runs. The
// framework never answers a connect to a port nothing in the guest listens
// on, so the holder relays a request only while the heartbeat is fresh; a
// guest that panicked goes quiet, and is reported as not answering.
const HeartbeatPort = 65539

// HeartbeatEvery is how often guestd says it is still there.
const HeartbeatEvery = 5 * time.Second

// Hello is the heartbeat's first line.
type Hello struct {
	Protocol int    `json:"protocol"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	// Boot names this boot of the guest. The framework resets a guest that
	// reboots, a panicked one included, without stopping the VM, so a new
	// Boot is how the holder learns it happened.
	Boot string `json:"boot,omitempty"`
}

// Request is the first line of every connection.
type Request struct {
	Op    string        `json:"op"` // info exec stat readdir tree read write mkdir probe dial
	Path  string        `json:"path,omitempty"`
	Mode  fs.FileMode   `json:"mode,omitempty"`
	Size  int64         `json:"size,omitempty"`
	Exec  *ExecRequest  `json:"exec,omitempty"`
	Probe *ProbeRequest `json:"probe,omitempty"`
	// Addr is what dial connects to inside the guest, host:port.
	Addr string `json:"addr,omitempty"`
	// Framed asks dial to take the client's bytes as frames: stdin, then
	// stdin's end, which is how the client half-closes. The host's end of a
	// Mac's vsock connection cannot shut down only its sending side, and a
	// client that sends all it has and then waits for the answer (nc, any
	// request that ends with a half-close) lost the answer to a close.
	Framed bool `json:"framed,omitempty"`
}

// ExecRequest is a command, run as root. Argv is run as it is: the caller
// chooses the shell.
type ExecRequest struct {
	Argv  []string          `json:"argv"`
	Env   map[string]string `json:"env,omitempty"`
	Dir   string            `json:"dir,omitempty"`
	Stdin bool              `json:"stdin,omitempty"`
	TTY   bool              `json:"tty,omitempty"`
	Rows  uint16            `json:"rows,omitempty"`
	Cols  uint16            `json:"cols,omitempty"`
}

// ProbeRequest asks whether an address answers, from inside the guest. Mech
// is tcp (host:port), dns (an address, port 53) or icmp (an address).
type ProbeRequest struct {
	Mech    string        `json:"mech"`
	Addr    string        `json:"addr"`
	Timeout time.Duration `json:"timeout"`
}

// Response is the server's line: before the streams for exec, read and
// dial, after the content for write, and the whole answer otherwise.
type Response struct {
	Err string `json:"err,omitempty"`
	// NotFound marks an error that is a missing path.
	NotFound bool      `json:"not_found,omitempty"`
	File     *FileInfo `json:"file,omitempty"`
	Names    []string  `json:"names,omitempty"`
	Size     int64     `json:"size,omitempty"`
	Guest    *Info     `json:"guest,omitempty"`
	Reach    bool      `json:"reach,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	// Entry is one line of a tree's answer, which ends with Done.
	Entry *TreeEntry `json:"entry,omitempty"`
	Done  bool       `json:"done,omitempty"`
	// Framed says dial took Request.Framed; an older rig-guestd's answer
	// lacks it, and its client sends raw bytes.
	Framed bool `json:"framed,omitempty"`
}

// TreeEntry is a path under the directory a tree was asked for, relative to
// it, with slashes.
type TreeEntry struct {
	Rel  string   `json:"rel"`
	File FileInfo `json:"file"`
}

// FileInfo is what guestd says about a path. Type is file, directory,
// symlink or other.
type FileInfo struct {
	Type     string      `json:"type"`
	Mode     fs.FileMode `json:"mode"`
	Size     int64       `json:"size"`
	Modified time.Time   `json:"modified"`
	UID      int         `json:"uid"`
	GID      int         `json:"gid"`
}

// Info is the guest as guestd sees it.
type Info struct {
	Protocol int    `json:"protocol"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Hostname string `json:"hostname"`
	// IPv4 and IPv6 are the addresses on the guest's interfaces, loopback and
	// link-local left out.
	IPv4 []string `json:"ipv4"`
	IPv6 []string `json:"ipv6"`
	// Volumes says how each volume the holder attached was mounted.
	Volumes []VolumeState `json:"volumes,omitempty"`
}

// Boot is what the holder hands guestd at each start, as boot.json beside
// it on the share.
type Boot struct {
	// Hostname is the VM's name, which a Linux guest takes as its own.
	Hostname string   `json:"hostname,omitempty"`
	Volumes  []Volume `json:"volumes,omitempty"`
}

// Volume is a disk the holder attached for a volume: the virtio serial it
// carries, where it goes, and the uid:gid its root gets when it is new.
type Volume struct {
	Name   string `json:"name"`
	Serial string `json:"serial"`
	Target string `json:"target"`
	Owner  string `json:"owner,omitempty"`
}

// VolumeState is how mounting a volume went.
type VolumeState struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	// Formatted says the disk was blank and was given a filesystem now.
	Formatted bool   `json:"formatted,omitempty"`
	Err       string `json:"err,omitempty"`
}

// Frame types. The client sends stdin, its end, a window size or a signal;
// the server sends output and, last, the exit status.
const (
	frameStdin    byte = 1
	frameStdinEOF byte = 2
	frameResize   byte = 3
	frameSignal   byte = 4
	frameStdout   byte = 5
	frameStderr   byte = 6
	frameExit     byte = 7
)

// maxFrame bounds a frame's payload, so a bad length cannot make either end
// allocate without limit.
const maxFrame = 1 << 20

func writeFrame(w io.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(append(hdr[:], payload...)); err != nil {
		return err
	}
	return nil
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > maxFrame {
		return 0, nil, fmt.Errorf("frame of %d bytes", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}

func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// maxLine bounds a request or response line.
const maxLine = 1 << 20

func readLine(r *bufio.Reader, v any) error {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		line = append(line, chunk...)
		if len(line) > maxLine {
			return errors.New("line too long")
		}
		if !isPrefix {
			break
		}
	}
	return json.Unmarshal(line, v)
}
