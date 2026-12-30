package netstack

import (
	"context"
	"io"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	gvipv4 "gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

func addrOf(a tcpip.Address) netip.Addr {
	if a.Len() != 4 {
		return netip.Addr{}
	}
	return netip.AddrFrom4(a.As4())
}

// judge decides a flow to ip. The guest's own network is refused here
// rather than judged: the gateway's services answer before any forwarder
// sees a packet, so a flow that reaches one is to a port with nothing on it.
func (n *Stack) judge(ip netip.Addr) string {
	if !ip.IsValid() {
		return "not IPv4"
	}
	if ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return "broadcast"
	}
	if Subnet.Contains(ip) {
		return "the guest's own network"
	}
	return n.cfg.Judge(ip)
}

// forwardTCP carries a connection the guest opened, if its address is
// allowed. The host's side is dialed first, so a refusal there reaches the
// guest as one.
func (n *Stack) forwardTCP(r *tcp.ForwarderRequest) {
	id := r.ID()
	dst := netip.AddrPortFrom(addrOf(id.LocalAddress), id.LocalPort)
	var to Relay
	relayed := false
	if dst.Addr() == Gateway {
		to, relayed = n.cfg.Relays[dst.Port()]
	}
	if !relayed {
		if why := n.judge(dst.Addr()); why != "" {
			n.deny("tcp", dst.String(), why)
			r.Complete(true)
			return
		}
		to = Relay{Network: "tcp", Address: dst.String()}
	}
	ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
	out, err := n.cfg.Dial(ctx, to.Network, to.Address)
	cancel()
	if err != nil {
		if relayed {
			n.cfg.Logf("netstack: %s leads to %s, which refused: %v", dst, to.Address, err)
		}
		r.Complete(true)
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		out.Close()
		r.Complete(true)
		return
	}
	r.Complete(false)
	in := gonet.NewTCPConn(&wq, ep)
	go splice(n.ctx, in, out)
}

type closeWriter interface{ CloseWrite() error }

// splice copies both ways until both directions end, passing each one's end
// on as a half-close.
func splice(ctx context.Context, a, b net.Conn) {
	stop := context.AfterFunc(ctx, func() { a.Close(); b.Close() })
	defer stop()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}

// forwardUDP carries a flow the guest started, if its address is allowed.
// It runs in the stack's receive path, so it only decides; the relay runs
// on its own.
func (n *Stack) forwardUDP(r *udp.ForwarderRequest) bool {
	id := r.ID()
	if addrOf(id.RemoteAddress) == Gateway {
		// The stack's own broadcast, looped back to it: the DHCP replies.
		return true
	}
	dst := netip.AddrPortFrom(addrOf(id.LocalAddress), id.LocalPort)
	if why := n.judge(dst.Addr()); why != "" {
		n.deny("udp", dst.String(), why)
		return true
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		return true
	}
	in := gonet.NewUDPConn(&wq, ep)
	go func() {
		defer in.Close()
		ctx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
		out, err := n.cfg.Dial(ctx, "udp", dst.String())
		cancel()
		if err != nil {
			return
		}
		relayUDP(n.ctx, in, out)
	}()
	return true
}

// relayUDP copies datagrams both ways until the flow has been idle for a
// while.
func relayUDP(ctx context.Context, a, b net.Conn) {
	stop := context.AfterFunc(ctx, func() { a.Close(); b.Close() })
	defer stop()
	defer b.Close()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		buf := make([]byte, 65535)
		for {
			_ = src.SetReadDeadline(time.Now().Add(idle))
			k, err := src.Read(buf)
			if err != nil {
				break
			}
			if _, err := dst.Write(buf[:k]); err != nil {
				break
			}
			// Traffic either way keeps both directions open.
			_ = dst.SetReadDeadline(time.Now().Add(idle))
		}
		a.Close()
		b.Close()
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

// forwardICMP answers an echo request the guest sent past the gateway with
// the reply this host gets, if the address is allowed. The stack answers
// one to the gateway itself; it hands those here first, and they are left
// to it.
func (n *Stack) forwardICMP(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
	dst := addrOf(id.LocalAddress)
	if dst == Gateway {
		return false
	}
	v := stack.PayloadSince(pkt.TransportHeader())
	msg := append([]byte(nil), v.AsSlice()...)
	v.Release()
	if len(msg) < header.ICMPv4MinimumSize || header.ICMPv4(msg).Type() != header.ICMPv4Echo {
		return true
	}
	if why := n.judge(dst); why != "" {
		n.deny("icmp", dst.String(), why)
		return true
	}
	echo := header.ICMPv4(msg)
	ident, seq, data := echo.Ident(), echo.Sequence(), append([]byte(nil), msg[header.ICMPv4MinimumSize:]...)
	src := addrOf(id.RemoteAddress)
	select {
	case n.pings <- struct{}{}:
	default:
		return true // too many in flight; a lost ping is what ping expects
	}
	go func() {
		defer func() { <-n.pings }()
		ctx, cancel := context.WithTimeout(n.ctx, 4*time.Second)
		defer cancel()
		if n.cfg.Ping(ctx, dst, ident, seq, data) {
			n.replyEcho(dst, src, ident, seq, data)
		}
	}()
	return true
}

// replyEcho writes an echo reply from `from` to the guest.
func (n *Stack) replyEcho(from, to netip.Addr, ident, seq uint16, data []byte) {
	ipLen := header.IPv4MinimumSize + header.ICMPv4MinimumSize + len(data)
	b := make([]byte, ipLen)
	ip := header.IPv4(b)
	ip.Encode(&header.IPv4Fields{
		TotalLength: uint16(ipLen),
		TTL:         64,
		Protocol:    uint8(header.ICMPv4ProtocolNumber),
		SrcAddr:     tcpip.AddrFrom4(from.As4()),
		DstAddr:     tcpip.AddrFrom4(to.As4()),
	})
	ip.SetChecksum(^ip.CalculateChecksum())
	ic := header.ICMPv4(b[header.IPv4MinimumSize:])
	ic.SetType(header.ICMPv4EchoReply)
	ic.SetCode(0)
	ic.SetIdent(ident)
	ic.SetSequence(seq)
	copy(ic[header.ICMPv4MinimumSize:], data)
	ic.SetChecksum(0)
	ic.SetChecksum(^checksum.Checksum(ic, 0))
	if err := n.s.WritePacketToRemote(nicID, tcpip.LinkAddress(n.cfg.GuestMAC), gvipv4.ProtocolNumber, buffer.MakeWithData(b)); err != nil {
		n.cfg.Logf("netstack: echo reply: %s", err)
	}
}

// HostPing sends one echo request through an unprivileged ICMP socket, which
// macOS gives any process, and waits for its reply. The kernel picks the id,
// so the sequence number and the data are what match.
func HostPing(ctx context.Context, ip netip.Addr, id, seq uint16, data []byte) bool {
	ok, _ := Ping(ctx, ip, seq, data)
	return ok
}

// Ping is HostPing, saying why there was no answer: a send this host
// refused (no route, or macOS keeping this program from the local
// network) is an error, where silence is none.
func Ping(ctx context.Context, ip netip.Addr, seq uint16, data []byte) (bool, error) {
	c, err := icmp.ListenPacket("udp4", "0.0.0.0")
	if err != nil {
		return false, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 1, Seq: int(seq), Data: data}}
	b, err := msg.Marshal(nil)
	if err != nil {
		return false, err
	}
	if _, err := c.WriteTo(b, &net.UDPAddr{IP: ip.AsSlice()}); err != nil {
		return false, err
	}
	buf := make([]byte, 65535)
	for {
		k, from, err := c.ReadFrom(buf)
		if err != nil {
			return false, nil
		}
		if u, ok := from.(*net.UDPAddr); !ok || !u.IP.Equal(ip.AsSlice()) {
			continue
		}
		m, err := icmp.ParseMessage(1, buf[:k])
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		if e, ok := m.Body.(*icmp.Echo); ok && e.Seq == int(seq) && string(e.Data) == string(data) {
			return true, nil
		}
	}
}
