package guestd

import (
	"math/rand/v2"
	"net"
	"os"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// icmpProbe sends echo requests and waits for a reply. Root opens a raw
// socket; macOS lets anyone open the datagram kind, which is the fallback.
func icmpProbe(addr string, timeout time.Duration) (bool, string) {
	ip := net.ParseIP(addr)
	if ip == nil || ip.To4() == nil {
		return false, "not an IPv4 address: " + addr
	}
	network, dst := "ip4:icmp", net.Addr(&net.IPAddr{IP: ip})
	c, err := icmp.ListenPacket(network, "0.0.0.0")
	if err != nil {
		network, dst = "udp4", &net.UDPAddr{IP: ip}
		if c, err = icmp.ListenPacket(network, "0.0.0.0"); err != nil {
			return false, "no ICMP socket: " + err.Error()
		}
	}
	defer c.Close()
	id, seq := os.Getpid()&0xffff, rand.IntN(0xffff)
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 1500)
	for try := 0; try < 2 && time.Now().Before(deadline); try++ {
		seq = (seq + 1) & 0xffff
		msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: id, Seq: seq, Data: []byte("rig verify")}}
		b, _ := msg.Marshal(nil)
		if _, err := c.WriteTo(b, dst); err != nil {
			return false, dialDetail(err)
		}
		end := time.Now().Add(timeout / 2)
		if end.After(deadline) {
			end = deadline
		}
		for {
			_ = c.SetReadDeadline(end)
			n, from, err := c.ReadFrom(buf)
			if err != nil {
				break
			}
			if !sameIP(from, ip) {
				continue
			}
			m, err := icmp.ParseMessage(1, buf[:n])
			if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
				continue
			}
			// The kernel rewrites the id of a datagram socket's echo, so the
			// sequence number is what matches.
			if e, ok := m.Body.(*icmp.Echo); ok && e.Seq == seq {
				return true, ""
			}
		}
	}
	return false, "no answer"
}

func sameIP(a net.Addr, ip net.IP) bool {
	switch v := a.(type) {
	case *net.IPAddr:
		return v.IP.Equal(ip)
	case *net.UDPAddr:
		return v.IP.Equal(ip)
	}
	return false
}
