package guestd

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"syscall"
)

// Client talks to guestd. Dial opens a new connection to it, one per request;
// the holder's relay is what it dials on a Mac.
type Client struct {
	Dial func(ctx context.Context) (io.ReadWriteCloser, error)
}

// Error is a request guestd refused or failed. A missing path unwraps to
// fs.ErrNotExist.
type Error struct {
	Op, Path, Msg string
	NotFound      bool
}

func (e *Error) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("guest %s %s: %s", e.Op, e.Path, e.Msg)
	}
	return fmt.Sprintf("guest %s: %s", e.Op, e.Msg)
}

func (e *Error) Unwrap() error {
	if e.NotFound {
		return fs.ErrNotExist
	}
	return nil
}

// NotAFile is a path read as a file that is something else.
type NotAFile struct {
	Path string
	Type string
}

func (e *NotAFile) Error() string {
	return fmt.Sprintf("%s is a %s in the guest, not a file", e.Path, e.Type)
}

// conn is one request's connection, closed when ctx ends so a blocked read
// returns.
type conn struct {
	rw   io.ReadWriteCloser
	br   *bufio.Reader
	stop func() bool
}

func (c *conn) Read(p []byte) (int, error)  { return c.br.Read(p) }
func (c *conn) Write(p []byte) (int, error) { return c.rw.Write(p) }
func (c *conn) Close() error {
	c.stop()
	return c.rw.Close()
}

func (c *Client) open(ctx context.Context, req Request) (*conn, error) {
	if c == nil || c.Dial == nil {
		return nil, errors.New("guestd: no way to reach the guest")
	}
	rw, err := c.Dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { rw.Close() })
	cn := &conn{rw: rw, br: bufio.NewReader(rw), stop: stop}
	if err := writeLine(rw, req); err != nil {
		cn.Close()
		return nil, ctxErr(ctx, err)
	}
	return cn, nil
}

func ctxErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// answer reads the response line and turns a refusal into an *Error.
func answer(ctx context.Context, cn *conn, op, path string) (Response, error) {
	var resp Response
	if err := readLine(cn.br, &resp); err != nil {
		return resp, ctxErr(ctx, fmt.Errorf("guest %s: %w", op, err))
	}
	if resp.Err != "" {
		return resp, &Error{Op: op, Path: path, Msg: resp.Err, NotFound: resp.NotFound}
	}
	return resp, nil
}

func (c *Client) simple(ctx context.Context, req Request) (Response, error) {
	cn, err := c.open(ctx, req)
	if err != nil {
		return Response{}, err
	}
	defer cn.Close()
	return answer(ctx, cn, req.Op, req.Path)
}

// Info asks guestd what it sees.
func (c *Client) Info(ctx context.Context) (*Info, error) {
	resp, err := c.simple(ctx, Request{Op: "info"})
	if err != nil {
		return nil, err
	}
	if resp.Guest == nil {
		return nil, errors.New("guest info: empty answer")
	}
	return resp.Guest, nil
}

func (c *Client) Stat(ctx context.Context, path string) (*FileInfo, error) {
	resp, err := c.simple(ctx, Request{Op: "stat", Path: path})
	if err != nil {
		return nil, err
	}
	if resp.File == nil {
		return nil, &Error{Op: "stat", Path: path, Msg: "empty answer"}
	}
	return resp.File, nil
}

func (c *Client) ReadDir(ctx context.Context, path string) ([]string, error) {
	resp, err := c.simple(ctx, Request{Op: "readdir", Path: path})
	return resp.Names, err
}

// Mkdir makes path and any parent it lacks; one that exists is left alone.
func (c *Client) Mkdir(ctx context.Context, path string, mode fs.FileMode) error {
	_, err := c.simple(ctx, Request{Op: "mkdir", Path: path, Mode: mode})
	return err
}

// Read copies a regular file to w and returns what it was.
func (c *Client) Read(ctx context.Context, path string, w io.Writer) (*FileInfo, error) {
	cn, err := c.open(ctx, Request{Op: "read", Path: path})
	if err != nil {
		return nil, err
	}
	defer cn.Close()
	resp, err := answer(ctx, cn, "read", path)
	if err != nil {
		return nil, err
	}
	if resp.File == nil {
		return nil, &Error{Op: "read", Path: path, Msg: "empty answer"}
	}
	if resp.File.Type != "file" {
		return resp.File, &NotAFile{Path: path, Type: resp.File.Type}
	}
	n, err := io.CopyN(w, cn.br, resp.Size)
	if err != nil {
		return resp.File, ctxErr(ctx, fmt.Errorf("guest read %s: %d of %d bytes: %w", path, n, resp.Size, err))
	}
	return resp.File, nil
}

// Write replaces path with size bytes from r, at mode. Its directory has to
// exist.
func (c *Client) Write(ctx context.Context, path string, r io.Reader, size int64, mode fs.FileMode) error {
	cn, err := c.open(ctx, Request{Op: "write", Path: path, Size: size, Mode: mode})
	if err != nil {
		return err
	}
	defer cn.Close()
	if _, err := io.CopyN(cn, r, size); err != nil {
		// A guest that refused early has said why; prefer its reason.
		if _, aerr := answer(ctx, cn, "write", path); aerr != nil {
			return aerr
		}
		return ctxErr(ctx, fmt.Errorf("guest write %s: %w", path, err))
	}
	_, err = answer(ctx, cn, "write", path)
	return err
}

// Tree lists every path under dir, each directory before what it holds.
func (c *Client) Tree(ctx context.Context, dir string) ([]TreeEntry, error) {
	cn, err := c.open(ctx, Request{Op: "tree", Path: dir})
	if err != nil {
		return nil, err
	}
	defer cn.Close()
	if _, err := answer(ctx, cn, "tree", dir); err != nil {
		return nil, err
	}
	var out []TreeEntry
	for {
		resp, err := answer(ctx, cn, "tree", dir)
		if err != nil {
			return out, err
		}
		if resp.Done {
			return out, nil
		}
		if resp.Entry == nil {
			return out, &Error{Op: "tree", Path: dir, Msg: "an empty line"}
		}
		out = append(out, *resp.Entry)
	}
}

// Probe asks the guest whether p's address answers.
func (c *Client) Probe(ctx context.Context, p ProbeRequest) (reach bool, detail string, err error) {
	resp, err := c.simple(ctx, Request{Op: "probe", Probe: &p})
	return resp.Reach, resp.Detail, err
}

// DialGuest connects to addr inside the guest; the connection carries its
// bytes until either end closes.
func (c *Client) DialGuest(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	cn, err := c.open(ctx, Request{Op: "dial", Addr: addr, Framed: true})
	if err != nil {
		return nil, err
	}
	resp, err := answer(ctx, cn, "dial", "")
	if err != nil {
		cn.Close()
		return nil, err
	}
	// The connection now outlives the request's context.
	cn.stop()
	if !resp.Framed {
		return cn, nil // an older rig-guestd: no half-close
	}
	return &framedConn{conn: cn}, nil
}

// framedConn is a dialed connection whose sending side goes as frames, so
// that it can end without the connection's: CloseWrite.
type framedConn struct {
	*conn
	mu    sync.Mutex
	ended bool
}

func (f *framedConn) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended {
		return 0, errors.New("write after CloseWrite")
	}
	for off := 0; off < len(p); off += maxFrame {
		end := min(off+maxFrame, len(p))
		if err := writeFrame(f.conn.rw, frameStdin, p[off:end]); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

// CloseWrite ends what is sent; what the guest's side sends still comes.
func (f *framedConn) CloseWrite() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended {
		return nil
	}
	f.ended = true
	return writeFrame(f.conn.rw, frameStdinEOF, nil)
}

// Stdio is where a command's streams go. In nil means no input; Resize
// carries a terminal's new rows and columns; Signal is sent to the command's
// process group.
type Stdio struct {
	In       io.Reader
	Out, Err io.Writer
	Resize   <-chan [2]uint16
	Signal   <-chan syscall.Signal
}

// Exec runs a command and returns its exit status once it has ended and its
// output has been written.
func (c *Client) Exec(ctx context.Context, req ExecRequest, s Stdio) (int, error) {
	req.Stdin = req.Stdin || s.In != nil
	cn, err := c.open(ctx, Request{Op: "exec", Exec: &req})
	if err != nil {
		return -1, err
	}
	defer cn.Close()
	if _, err := answer(ctx, cn, "exec", ""); err != nil {
		return -1, err
	}
	out := &frames{w: cn}
	done := make(chan struct{})
	defer close(done)
	if s.In != nil {
		go func() {
			_, _ = io.Copy(stream{out, frameStdin}, s.In)
			_ = out.send(frameStdinEOF, nil)
		}()
	}
	if s.Resize != nil || s.Signal != nil {
		go func() {
			for {
				select {
				case <-done:
					return
				case sz, ok := <-s.Resize:
					if !ok {
						s.Resize = nil
						continue
					}
					var b [4]byte
					binary.BigEndian.PutUint16(b[:], sz[0])
					binary.BigEndian.PutUint16(b[2:], sz[1])
					_ = out.send(frameResize, b[:])
				case sig, ok := <-s.Signal:
					if !ok {
						s.Signal = nil
						continue
					}
					var b [4]byte
					binary.BigEndian.PutUint32(b[:], uint32(sig))
					_ = out.send(frameSignal, b[:])
				}
			}
		}()
	}
	for {
		typ, p, err := readFrame(cn.br)
		if err != nil {
			return -1, ctxErr(ctx, fmt.Errorf("guest exec: the connection ended before the command did: %w", err))
		}
		switch typ {
		case frameStdout:
			if s.Out != nil {
				_, _ = s.Out.Write(p)
			}
		case frameStderr:
			if s.Err != nil {
				_, _ = s.Err.Write(p)
			}
		case frameExit:
			if len(p) != 4 {
				return -1, errors.New("guest exec: a bad exit frame")
			}
			return int(int32(binary.BigEndian.Uint32(p))), nil
		}
	}
}
