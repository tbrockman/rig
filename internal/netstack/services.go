package netstack

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// lease is how long the guest keeps its address. It is the only address
// there is, so this only decides how often it asks again.
const lease = 24 * time.Hour

// serveDHCP gives the guest its address, the gateway as its router and its
// resolver, and the MTU.
func (n *Stack) serveDHCP() error {
	var wq waiter.Queue
	ep, terr := n.s.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if terr != nil {
		return fmt.Errorf("netstack: dhcp: %s", terr)
	}
	ep.SocketOptions().SetBroadcast(true)
	if terr := ep.Bind(tcpip.FullAddress{NIC: nicID, Port: 67}); terr != nil {
		ep.Close()
		return fmt.Errorf("netstack: dhcp: %s", terr)
	}
	conn := gonet.NewUDPConn(&wq, ep)
	srv, err := server4.NewServer("", nil, n.dhcpHandler, server4.WithConn(conn),
		server4.WithLogger(server4.ShortSummaryLogger{Printfer: log.New(io.Discard, "", 0)}))
	if err != nil {
		conn.Close()
		return fmt.Errorf("netstack: dhcp: %w", err)
	}
	n.goPump(func() {
		go func() { <-n.ctx.Done(); srv.Close() }()
		_ = srv.Serve()
	})
	return nil
}

func (n *Stack) dhcpHandler(conn net.PacketConn, peer net.Addr, m *dhcpv4.DHCPv4) {
	reply, err := dhcpReply(m)
	if err != nil || reply == nil {
		return
	}
	if _, err := conn.WriteTo(reply.ToBytes(), peer); err != nil {
		n.cfg.Logf("netstack: dhcp reply: %v", err)
	}
}

// dhcpReply is the offer or acknowledgement for m, nil for what needs no
// answer.
func dhcpReply(m *dhcpv4.DHCPv4) (*dhcpv4.DHCPv4, error) {
	var typ dhcpv4.MessageType
	switch m.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		typ = dhcpv4.MessageTypeOffer
	case dhcpv4.MessageTypeRequest:
		typ = dhcpv4.MessageTypeAck
	default:
		return nil, nil
	}
	gw := net.IP(Gateway.AsSlice())
	return dhcpv4.NewReplyFromRequest(m,
		dhcpv4.WithMessageType(typ),
		dhcpv4.WithYourIP(net.IP(GuestIP.AsSlice())),
		dhcpv4.WithServerIP(gw),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(gw)),
		dhcpv4.WithOption(dhcpv4.OptIPAddressLeaseTime(lease)),
		dhcpv4.WithOption(dhcpv4.OptSubnetMask(net.CIDRMask(Subnet.Bits(), 32))),
		dhcpv4.WithOption(dhcpv4.OptRouter(gw)),
		dhcpv4.WithOption(dhcpv4.OptDNS(gw)),
		dhcpv4.WithOption(dhcpv4.Option{Code: dhcpv4.OptionInterfaceMTU, Value: dhcpv4.Uint16(mtu)}),
	)
}

// serveDNS relays the guest's queries, on the gateway's port 53, to this
// host's resolvers as they are: the packets, not a lookup through this
// host's resolver library. So the guest gets what the network's DNS says,
// and not this host's /etc/hosts or the names Bonjour knows on the LAN.
func (n *Stack) serveDNS() error {
	gw := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(Gateway.As4()), Port: 53}
	pc, err := gonet.DialUDP(n.s, &gw, nil, ipv4.ProtocolNumber)
	if err != nil {
		return fmt.Errorf("netstack: dns: %w", err)
	}
	ln, err := gonet.ListenTCP(n.s, gw, ipv4.ProtocolNumber)
	if err != nil {
		pc.Close()
		return fmt.Errorf("netstack: dns: %w", err)
	}
	n.goPump(func() {
		go func() { <-n.ctx.Done(); pc.Close(); ln.Close() }()
		buf := make([]byte, 65535)
		for {
			k, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := append([]byte(nil), buf[:k]...)
			go func() {
				if a := n.resolveUDP(q); a != nil {
					_, _ = pc.WriteTo(a, from)
				}
			}()
		}
	})
	n.goPump(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go n.serveDNSConn(c)
		}
	})
	return nil
}

// resolveUDP asks each resolver in turn; the first answer is the answer.
// With none to ask, or none answering, the guest is told the server failed
// rather than left to time out.
func (n *Stack) resolveUDP(q []byte) []byte {
	if len(q) < 12 {
		return nil
	}
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()
	for _, r := range n.cfg.Resolvers() {
		c, err := n.cfg.Dial(ctx, "udp", r)
		if err != nil {
			continue
		}
		deadline, _ := ctx.Deadline()
		_ = c.SetDeadline(earlier(deadline, time.Now().Add(2*time.Second)))
		buf := make([]byte, 65535)
		_, err = c.Write(q)
		k := 0
		for err == nil {
			if k, err = c.Read(buf); err == nil && k >= 2 && buf[0] == q[0] && buf[1] == q[1] {
				break
			}
		}
		c.Close()
		if err == nil {
			return buf[:k]
		}
	}
	return servfail(q)
}

func earlier(a, b time.Time) time.Time {
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// servfail turns a query into its "server failure" answer: the same id and
// question, the response bit, and rcode 2.
func servfail(q []byte) []byte {
	a := append([]byte(nil), q...)
	a[2] = a[2] | 0x80          // QR
	a[3] = (a[3] & 0xf0) | 0x02 // RCODE SERVFAIL
	return a
}

// serveDNSConn relays DNS over TCP: each query a two-byte length and the
// message, one resolver connection per query.
func (n *Stack) serveDNSConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
		var l [2]byte
		if _, err := io.ReadFull(br, l[:]); err != nil {
			return
		}
		q := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(br, q); err != nil || len(q) < 12 {
			return
		}
		a := n.resolveTCP(q)
		var out [2]byte
		binary.BigEndian.PutUint16(out[:], uint16(len(a)))
		if _, err := c.Write(append(out[:], a...)); err != nil {
			return
		}
	}
}

func (n *Stack) resolveTCP(q []byte) []byte {
	ctx, cancel := context.WithTimeout(n.ctx, 8*time.Second)
	defer cancel()
	for _, r := range n.cfg.Resolvers() {
		a, err := n.exchangeTCP(ctx, r, q)
		if err == nil {
			return a
		}
	}
	return servfail(q)
}

func (n *Stack) exchangeTCP(ctx context.Context, resolver string, q []byte) ([]byte, error) {
	c, err := n.cfg.Dial(ctx, "tcp", resolver)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(d)
	}
	var l [2]byte
	binary.BigEndian.PutUint16(l[:], uint16(len(q)))
	if _, err := c.Write(append(l[:], q...)); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	a := make([]byte, binary.BigEndian.Uint16(l[:]))
	if _, err := io.ReadFull(c, a); err != nil {
		return nil, err
	}
	if len(a) < 2 || a[0] != q[0] || a[1] != q[1] {
		return nil, errors.New("an answer to another query")
	}
	return a, nil
}

// HostResolvers are the nameservers in /etc/resolv.conf, which macOS keeps
// as the primary resolvers of its current network: the router's, or a
// VPN's while one is up.
func HostResolvers() []string {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip := net.ParseIP(fields[1]); ip != nil {
				out = append(out, net.JoinHostPort(ip.String(), "53"))
			}
		}
	}
	return out
}
