package guestd

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Heartbeat calls the host with dial and keeps the call open, a newline
// every HeartbeatEvery, until stop is closed. A failed call is made again a
// second later: the host side is there only while its holder runs.
//
// The host answers the hello with what this guest needs at boot, which
// onBoot is given once: its name and its volumes.
func Heartbeat(dial func() (io.ReadWriteCloser, error), stop <-chan struct{}, logf func(string, ...any), onBoot func(Boot)) {
	hello := Hello{Protocol: Protocol, OS: runtime.GOOS, Arch: runtime.GOARCH, Boot: bootID()}
	failing := false
	var once sync.Once
	for {
		c, err := dial()
		if err == nil {
			if failing {
				logf("heartbeat: through to the host again")
				failing = false
			}
			go func() {
				// The answer, then whatever else comes, until the call ends.
				br := bufio.NewReader(c)
				var b Boot
				if err := readLine(br, &b); err != nil {
					if !errors.Is(err, io.EOF) {
						logf("heartbeat: the host's answer: %v", err)
					}
					return
				}
				if onBoot != nil {
					once.Do(func() { onBoot(b) })
				}
				_, _ = io.Copy(io.Discard, br)
			}()
			err = beat(c, hello, stop)
			c.Close()
		}
		if err != nil && !failing {
			logf("heartbeat: %v", err)
			failing = true
		}
		select {
		case <-stop:
			return
		case <-time.After(time.Second):
		}
	}
}

// bootID names this boot: Linux's random boot id, macOS's boot session.
func bootID() string {
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		return strings.TrimSpace(string(b))
	}
	if out, err := exec.Command("/usr/sbin/sysctl", "-n", "kern.bootsessionuuid").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func beat(w io.Writer, hello Hello, stop <-chan struct{}) error {
	if err := writeLine(w, hello); err != nil {
		return err
	}
	t := time.NewTicker(HeartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-t.C:
			if _, err := w.Write([]byte{'\n'}); err != nil {
				return err
			}
		}
	}
}
