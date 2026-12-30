// Package netstack is a guest's whole network on a Mac: the other end of its
// one NIC is a userspace TCP/IP stack (gvisor's) in the holder process, and
// nothing the guest sends leaves except as a connection that process opens
// for it after Judge allowed the address. That is the isolation; there is no
// route, bridge or packet filter in the host to get right.
//
// The stack is the guest's gateway and the only other machine on its
// network. It answers DHCP, relays DNS to this host's resolvers, and carries
// TCP, UDP and ICMP echo to whatever Judge allows. Every refusal is kept, so
// `rig verify` can tell a refusal from a target that was not there.
package netstack

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	gvlog "gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// The guest's network. Every guest has the same one: each is alone on it.
var (
	Subnet  = netip.MustParsePrefix("192.168.127.0/24")
	Gateway = netip.MustParseAddr("192.168.127.1")
	GuestIP = netip.MustParseAddr("192.168.127.2")
	// GatewayMAC is the stack's; a locally administered address.
	GatewayMAC = net.HardwareAddr{0x5a, 0x94, 0xef, 0xe4, 0x0c, 0xdd}
)

const (
	nicID = 1
	// mtu is the guest's; a frame is that and its Ethernet header.
	mtu = 1500
)

// Config is one guest's network.
type Config struct {
	// GuestMAC is the address the VM's NIC was given.
	GuestMAC net.HardwareAddr
	// Judge decides each flow; nil refuses everything outside the guest's
	// own network, which is the safe default and never what a holder wants.
	Judge Judge
	// Dial opens the host's side of an allowed flow. Defaults to net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Resolvers lists the DNS servers to relay to, as ip:port. Defaults to
	// this host's, from /etc/resolv.conf.
	Resolvers func() []string
	// Ping sends one echo request from this host and reports a reply.
	// Defaults to an unprivileged ICMP socket.
	Ping func(ctx context.Context, ip netip.Addr, id, seq uint16, data []byte) bool
	// Relays are ports of the gateway that lead somewhere on this host: a
	// connection the guest opens to the gateway at one of them is carried
	// to where the relay names, dialed first as an allowed flow's is, and
	// never judged, since this host is what the judge refuses. A holder
	// relays one: the port of the guest's own proxy, to the proxy's Unix
	// socket. Every other port of the gateway but DNS's is refused, as
	// before.
	Relays map[uint16]Relay
	Logf   func(format string, args ...any)
}

// A Relay is where a relayed port of the gateway leads, as net.Dial names
// it: "unix" and a socket's path, or "tcp" and an address.
type Relay struct{ Network, Address string }

// Stack is a running guest network.
type Stack struct {
	cfg  Config
	s    *stack.Stack
	ch   *channel.Endpoint
	link net.Conn
	den  denials

	ctx    context.Context
	cancel context.CancelFunc
	pings  chan struct{}
	// wg counts the pumps and the services, which Close waits for. A flow
	// ends with ctx, and is not waited for.
	wg sync.WaitGroup
}

// New builds the stack. link carries the guest's frames, one datagram each:
// the holder's end of the socket pair the VM's NIC is attached to.
func New(link net.Conn, cfg Config) (*Stack, error) {
	if len(cfg.GuestMAC) != 6 {
		return nil, errors.New("netstack: the guest's MAC address is required")
	}
	if cfg.Judge == nil {
		cfg.Judge = func(netip.Addr) string { return "no judge" }
	}
	if cfg.Dial == nil {
		var d net.Dialer
		cfg.Dial = d.DialContext
	}
	if cfg.Resolvers == nil {
		cfg.Resolvers = HostResolvers
	}
	if cfg.Ping == nil {
		cfg.Ping = HostPing
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	// The stack's own notes (a martian packet dropped, say) are not the
	// holder's log's business; its warnings are.
	gvlog.SetLevel(gvlog.Warning)
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4},
		HandleLocal:        false,
	})
	ch := channel.New(1024, mtu+header.EthernetMinimumSize, tcpip.LinkAddress(GatewayMAC))
	if err := s.CreateNICWithOptions(nicID, ethernet.New(ch), stack.NICOptions{Name: "guest"}); err != nil {
		return nil, fmt.Errorf("netstack: nic: %s", err)
	}
	// Promiscuous, so the stack takes a packet for any address as its own and
	// hands it to the forwarders; spoofing, so it answers from that address.
	if err := s.SetPromiscuousMode(nicID, true); err != nil {
		return nil, fmt.Errorf("netstack: promiscuous: %s", err)
	}
	if err := s.SetSpoofing(nicID, true); err != nil {
		return nil, fmt.Errorf("netstack: spoofing: %s", err)
	}
	if err := s.AddProtocolAddress(nicID, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddrFrom4(Gateway.As4()).WithPrefix(),
	}, stack.AddressProperties{}); err != nil {
		return nil, fmt.Errorf("netstack: address: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})

	ctx, cancel := context.WithCancel(context.Background())
	n := &Stack{cfg: cfg, s: s, ch: ch, link: link, ctx: ctx, cancel: cancel, pings: make(chan struct{}, 64)}
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(s, 0, 1024, n.forwardTCP).HandlePacket)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(s, n.forwardUDP).HandlePacket)
	s.SetTransportProtocolHandler(icmp.ProtocolNumber4, n.forwardICMP)
	if err := n.serveDHCP(); err != nil {
		n.Close()
		return nil, err
	}
	if err := n.serveDNS(); err != nil {
		n.Close()
		return nil, err
	}
	n.goPump(n.fromGuest)
	n.goPump(n.toGuest)
	return n, nil
}

func (n *Stack) goPump(f func()) {
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		f()
	}()
}

// Close stops the stack; every flow it carries ends.
func (n *Stack) Close() {
	n.cancel()
	n.link.Close()
	n.ch.Close()
	n.s.Close()
	n.wg.Wait()
}

// Done is closed when the stack stops.
func (n *Stack) Done() <-chan struct{} { return n.ctx.Done() }

// fromGuest hands each frame the guest sends to the stack.
func (n *Stack) fromGuest() {
	buf := make([]byte, 65536)
	for {
		k, err := n.link.Read(buf)
		if err != nil {
			if n.ctx.Err() == nil {
				n.cfg.Logf("netstack: the guest's link: %v", err)
				n.cancel()
			}
			return
		}
		if k < header.EthernetMinimumSize || foreignARP(buf[:k]) {
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), buf[:k]...))})
		n.ch.InjectInbound(0, pkt)
		pkt.DecRef()
	}
}

// foreignARP says whether frame asks who has an address other than the
// gateway's. A promiscuous stack would answer for every address, the
// guest's own included, so a client that probes its lease before using it
// (dhcpcd does, RFC 5227) found it taken and declined it, forever. The
// gateway is the one neighbour the guest has; it learns its own MAC from
// the gateway's request, which this lets through.
func foreignARP(frame []byte) bool {
	const arpTPA = header.EthernetMinimumSize + 24 // the target protocol address
	if header.Ethernet(frame).Type() != header.ARPProtocolNumber {
		return false
	}
	if len(frame) < arpTPA+4 {
		return true
	}
	h := header.ARP(frame[header.EthernetMinimumSize:])
	return h.Op() == header.ARPRequest && netip.AddrFrom4([4]byte(frame[arpTPA:arpTPA+4])) != Gateway
}

// toGuest sends the guest each frame the stack writes.
func (n *Stack) toGuest() {
	for {
		pkt := n.ch.ReadContext(n.ctx)
		if pkt == nil {
			return
		}
		v := pkt.ToView()
		_, err := n.link.Write(v.AsSlice())
		v.Release()
		pkt.DecRef()
		if err != nil && n.ctx.Err() == nil {
			n.cfg.Logf("netstack: write to the guest: %v", err)
		}
	}
}

// Denials returns the refusals after seq, and the last seq there is.
func (n *Stack) Denials(seq int) ([]Denial, int) { return n.den.since(seq) }

func (n *Stack) deny(proto, addr, why string) {
	n.den.add(proto, addr, why)
	if n.den.firstInAWhile(proto + " " + addr) {
		n.cfg.Logf("refused %s %s: %s", proto, addr, why)
	}
}

// DialGuest connects to a port in the guest, from the gateway's address:
// the host side of a published port.
func (n *Stack) DialGuest(ctx context.Context, network string, port uint16) (net.Conn, error) {
	addr := tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(GuestIP.As4()), Port: port}
	switch network {
	case "tcp":
		return gonet.DialContextTCP(ctx, n.s, addr, ipv4.ProtocolNumber)
	case "udp":
		return gonet.DialUDP(n.s, nil, &addr, ipv4.ProtocolNumber)
	}
	return nil, fmt.Errorf("netstack: no such network %q", network)
}

// idle is how long a UDP flow lasts with nothing in either direction.
const idle = 60 * time.Second
