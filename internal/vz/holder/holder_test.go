//go:build darwin

package holder

import (
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/tbrockman/rig/internal/netstack"
	rvz "github.com/tbrockman/rig/internal/vz"
)

// internal/vz names the guest's network without importing gvisor; the
// netstack is what serves it.
func TestTheGuestNetworkIsNamedOnce(t *testing.T) {
	if rvz.GuestSubnet != netstack.Subnet || rvz.Gateway != netstack.Gateway {
		t.Fatalf("vz says %s via %s, the netstack %s via %s", rvz.GuestSubnet, rvz.Gateway, netstack.Subnet, netstack.Gateway)
	}
}

// tcpPair is both ends of one loopback TCP connection.
func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		acc <- c
	}()
	a, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b := <-acc
	if b == nil {
		t.Fatal("no connection accepted")
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a.(*net.TCPConn), b.(*net.TCPConn)
}

// A service that answers once its client has said all it will.
func answerAtTheEnd(c *net.TCPConn) {
	b, _ := io.ReadAll(c)
	_, _ = c.Write([]byte("heard " + strconv.Itoa(len(b))))
	c.Close()
}

// A TCP client that ends its sending side and waits hears its answer: the
// guest's side is half-closed, not closed (rig forward, published ports).
func TestSpliceHalfClosesATCPConnection(t *testing.T) {
	client, inClient := tcpPair(t)
	inGuest, service := tcpPair(t)
	go splice(inClient, inGuest, true)
	go answerAtTheEnd(service)
	_, _ = client.Write([]byte("hello"))
	_ = client.CloseWrite()
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	if got, err := io.ReadAll(client); string(got) != "heard 5" {
		t.Fatalf("got %q (%v), want the answer", got, err)
	}
}

// A session with rig-guestd ends when its client's side does: that is how
// rig-guestd learns its client went away.
func TestSpliceClosesASessionOutright(t *testing.T) {
	client, inClient := tcpPair(t)
	inGuest, service := tcpPair(t)
	go splice(inClient, inGuest, false)
	go answerAtTheEnd(service)
	_ = client.CloseWrite()
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	if got, err := io.ReadAll(client); len(got) != 0 {
		t.Fatalf("got %q (%v) after the session's end", got, err)
	}
}
