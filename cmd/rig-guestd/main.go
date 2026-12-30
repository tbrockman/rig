// Command rig-guestd is rig's agent in a guest on a Mac: what the
// Virtualization.framework backend runs commands, moves files and sends
// probes through. The holder puts the build for the guest's system on a
// read-only share at every start, so it is always the build of the rig that
// started the VM, and answers its heartbeat's hello with the guest's name
// and volumes. See internal/guestd.
package main

import (
	"flag"
	"io"
	"log"
	"time"

	"github.com/tbrockman/rig/internal/guestd"
	"github.com/tbrockman/rig/internal/vsock"
)

func main() {
	port := flag.Uint("port", guestd.Port, "vsock port to listen on")
	flag.Parse()
	log.SetFlags(0)

	s := &guestd.Server{Logf: log.Printf}
	// The vsock device can come up after this does.
	var ln *vsock.Listener
	for i := 0; ; i++ {
		var err error
		if ln, err = vsock.ListenNonblock(uint32(*port)); err == nil {
			break
		}
		if i%30 == 0 {
			log.Printf("listen on vsock port %d: %v", *port, err)
		}
		time.Sleep(time.Second)
	}
	log.Printf("rig-guestd: protocol %d, on vsock port %d", guestd.Protocol, *port)
	go guestd.Heartbeat(func() (io.ReadWriteCloser, error) {
		return vsock.Dial(vsock.CIDHost, guestd.HeartbeatPort)
	}, nil, log.Printf, func(b guestd.Boot) {
		if b.Hostname != "" {
			setHostname(b.Hostname)
		}
		if len(b.Volumes) > 0 {
			s.Mount(b)
		}
	})
	log.Fatal(s.Serve(func() (io.ReadWriteCloser, error) { return ln.AcceptConn() }))
}
