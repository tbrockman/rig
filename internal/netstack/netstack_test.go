package netstack

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"gvisor.dev/gvisor/pkg/buffer"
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
	"gvisor.dev/gvisor/pkg/waiter"
)

var guestMAC = net.HardwareAddr{0x52, 0x54, 0x00, 0x72, 0x69, 0x67}

// Addresses the tests' host side pretends are out there. TEST-NET-3 is
// allowed; TEST-NET-2 is what the test judge refuses.
var (
	allowed = netip.MustParseAddr("203.0.113.5")
	denied  = netip.MustParseAddr("198.51.100.7")
)

// guest is a second gvisor stack on the other end of the link, standing in
// for the VM's kernel.
type guest struct {
	s *stack.Stack
}

func newGuest(t *testing.T, link net.Conn) *guest {
	t.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4},
	})
	ch := channel.New(256, mtu+header.EthernetMinimumSize, tcpip.LinkAddress(guestMAC))
	if err := s.CreateNIC(1, ethernet.New(ch)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(GuestIP.As4()), PrefixLen: Subnet.Bits()},
	}, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	subnet, _ := tcpip.NewSubnet(tcpip.AddrFrom4(Subnet.Addr().As4()), tcpip.MaskFromBytes(net.CIDRMask(Subnet.Bits(), 32)))
	s.SetRouteTable([]tcpip.Route{
		{Destination: subnet, NIC: 1},
		{Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(Gateway.As4()), NIC: 1},
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		buf := make([]byte, 65536)
		for {
			k, err := link.Read(buf)
			if err != nil {
				return
			}
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), buf[:k]...))})
			ch.InjectInbound(0, pkt)
			pkt.DecRef()
		}
	}()
	go func() {
		for {
			pkt := ch.ReadContext(ctx)
			if pkt == nil {
				return
			}
			v := pkt.ToView()
			_, _ = link.Write(v.AsSlice())
			v.Release()
			pkt.DecRef()
		}
	}()
	t.Cleanup(func() { cancel(); link.Close(); s.Close() })
	return &guest{s: s}
}

func full(a netip.AddrPort) tcpip.FullAddress {
	return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(a.Addr().As4()), Port: a.Port()}
}

func (g *guest) dialTCP(ctx context.Context, a netip.AddrPort) (net.Conn, error) {
	return gonet.DialContextTCP(ctx, g.s, full(a), ipv4.ProtocolNumber)
}

func (g *guest) dialUDP(a netip.AddrPort) (*gonet.UDPConn, error) {
	dst := full(a)
	return gonet.DialUDP(g.s, nil, &dst, ipv4.ProtocolNumber)
}

// ping sends one echo request and reports whether its reply came back.
func (g *guest) ping(t *testing.T, dst netip.Addr, seq uint16) bool {
	t.Helper()
	var wq waiter.Queue
	ep, terr := g.s.NewEndpoint(icmp.ProtocolNumber4, ipv4.ProtocolNumber, &wq)
	if terr != nil {
		t.Fatal(terr)
	}
	defer ep.Close()
	we, ready := waiter.NewChannelEntry(waiter.ReadableEvents)
	wq.EventRegister(&we)
	defer wq.EventUnregister(&we)
	msg := make([]byte, header.ICMPv4MinimumSize+4)
	h := header.ICMPv4(msg)
	h.SetType(header.ICMPv4Echo)
	h.SetSequence(seq)
	copy(msg[header.ICMPv4MinimumSize:], "ping")
	if _, terr := ep.Write(bytes.NewReader(msg), tcpip.WriteOptions{To: &tcpip.FullAddress{Addr: tcpip.AddrFrom4(dst.As4())}}); terr != nil {
		t.Fatalf("ping %s: %s", dst, terr)
	}
	for {
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			return false
		}
		var b bytes.Buffer
		if _, terr := ep.Read(&b, tcpip.ReadOptions{}); terr != nil {
			continue
		}
		r := header.ICMPv4(b.Bytes())
		if len(r) >= header.ICMPv4MinimumSize && r.Type() == header.ICMPv4EchoReply && r.Sequence() == seq {
			return true
		}
	}
}

// world is the host side: what the stack's Dial reaches, standing in for
// the Internet.
type world struct {
	mu     sync.Mutex
	routes map[string]string // the address the guest asked for → a local listener
	dialed []string
}

func (w *world) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	w.mu.Lock()
	w.dialed = append(w.dialed, network+" "+addr)
	to, ok := w.routes[network+" "+addr]
	w.mu.Unlock()
	if !ok {
		return nil, errors.New("connection refused")
	}
	var d net.Dialer
	return d.DialContext(ctx, network, to)
}

func (w *world) route(network, from, to string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.routes[network+" "+from] = to
}

func testJudge(ip netip.Addr) string {
	if netip.MustParsePrefix("198.51.100.0/24").Contains(ip) {
		return "test refusal"
	}
	return rangeJudge(ip)
}

type rig struct {
	n     *Stack
	g     *guest
	w     *world
	pings chan netip.Addr
}

func setup(t *testing.T, mod func(*Config)) *rig {
	t.Helper()
	ours, theirs, err := Link()
	if err != nil {
		t.Fatal(err)
	}
	guestEnd, err := net.FileConn(theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{w: &world{routes: map[string]string{}}, pings: make(chan netip.Addr, 8)}
	cfg := Config{
		GuestMAC:  guestMAC,
		Judge:     testJudge,
		Dial:      r.w.dial,
		Resolvers: func() []string { return nil },
		Ping: func(_ context.Context, ip netip.Addr, _, _ uint16, _ []byte) bool {
			r.pings <- ip
			return true
		},
		Logf: t.Logf,
	}
	if mod != nil {
		mod(&cfg)
	}
	if r.n, err = New(ours, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.n.Close)
	r.g = newGuest(t, guestEnd)
	return r
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// shortTempDir is a temporary directory short enough to hold a Unix socket:
// t.TempDir's carries the test's name, past macOS's 103 bytes.
func shortTempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "ns")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// echoUnix is a Unix socket that echoes, as echoTCP; its path.
func echoUnix(t *testing.T) string {
	path := filepath.Join(shortTempDir(t), "echo.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go serveEcho(ln)
	return path
}

func echoTCP(t *testing.T) net.Listener {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go serveEcho(ln)
	return ln
}

// serveEcho sends each connection to ln back what it reads, until its
// writer closes.
func serveEcho(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			_, _ = io.Copy(c, c)
		}()
	}
}

// waitDenial waits for a refusal of proto to addr.
func waitDenial(t *testing.T, n *Stack, proto, addr string) Denial {
	t.Helper()
	for i := 0; i < 100; i++ {
		ds, _ := n.Denials(0)
		for _, d := range ds {
			if d.Proto == proto && d.Addr == addr {
				return d
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	ds, _ := n.Denials(0)
	t.Fatalf("no refusal of %s %s; have %+v", proto, addr, ds)
	return Denial{}
}

func TestAnAllowedConnectionCarriesBothWays(t *testing.T) {
	r := setup(t, nil)
	dst := netip.AddrPortFrom(allowed, 80)
	r.w.route("tcp", dst.String(), echoTCP(t).Addr().String())
	c, err := r.g.dialTCP(testCtx(t), dst)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	big := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB, past every window
	go func() {
		_, _ = c.Write(big)
		_ = c.(*gonet.TCPConn).CloseWrite()
	}()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("echo: %d of %d bytes, %v", len(got), len(big), err)
	}
	if ds, _ := r.n.Denials(0); len(ds) != 0 {
		t.Fatalf("refusals of an allowed flow: %+v", ds)
	}
}

func TestARefusedConnectionIsResetAndKept(t *testing.T) {
	r := setup(t, nil)
	dst := netip.AddrPortFrom(denied, 22)
	start := time.Now()
	_, err := r.g.dialTCP(testCtx(t), dst)
	if err == nil {
		t.Fatal("a refused address was reached")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("the refusal took %v: want a reset, not a timeout", time.Since(start))
	}
	d := waitDenial(t, r.n, "tcp", dst.String())
	if d.Why != "test refusal" || d.Seq != 1 {
		t.Fatalf("denial %+v", d)
	}
	for _, x := range r.w.dialed {
		if strings.Contains(x, denied.String()) {
			t.Fatalf("the host dialed a refused address: %v", r.w.dialed)
		}
	}
}

func TestAConnectionTheHostCannotMakeIsResetNotKept(t *testing.T) {
	r := setup(t, nil)
	if _, err := r.g.dialTCP(testCtx(t), netip.AddrPortFrom(allowed, 81)); err == nil {
		t.Fatal("a connection the host could not make was accepted")
	}
	if ds, _ := r.n.Denials(0); len(ds) != 0 {
		t.Fatalf("a failed dial was kept as a refusal: %+v", ds)
	}
}

func TestTheGuestsOwnNetworkIsRefused(t *testing.T) {
	r := setup(t, nil)
	for _, dst := range []netip.AddrPort{
		netip.AddrPortFrom(Gateway, 22), // nothing listens there
		netip.AddrPortFrom(netip.MustParseAddr("10.1.2.3"), 443),
		netip.AddrPortFrom(netip.MustParseAddr("100.64.0.7"), 22),
	} {
		if _, err := r.g.dialTCP(testCtx(t), dst); err == nil {
			t.Fatalf("%s was reached", dst)
		}
		waitDenial(t, r.n, "tcp", dst.String())
	}
	// A guest's kernel keeps loopback to itself; a frame that claims it
	// anyway is dropped before any forwarder sees it.
	short, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := r.g.dialTCP(short, netip.MustParseAddrPort("127.0.0.1:22")); err == nil {
		t.Fatal("loopback was reached")
	}
	if len(r.w.dialed) != 0 {
		t.Fatalf("the host dialed %v", r.w.dialed)
	}
}

// A relayed port of the gateway leads where the holder says, unjudged, with
// both halves of the conversation; the gateway's other ports stay refused,
// and a relay whose far end is down resets the guest at once.
func TestTheGatewayRelaysItsRelayedPortAndNothingElse(t *testing.T) {
	// The proxy's socket, as a holder relays it; and a relay whose far end
	// has nothing listening.
	sock := filepath.Join(shortTempDir(t), "witmproxy.sock")
	r := setup(t, func(c *Config) {
		c.Relays = map[uint16]Relay{
			3105: {Network: "unix", Address: sock},
			3107: {Network: "tcp", Address: "127.0.0.1:3107"},
		}
	})
	r.w.route("unix", sock, echoUnix(t))
	c, err := r.g.dialTCP(testCtx(t), netip.AddrPortFrom(Gateway, 3105))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		_, _ = c.Write([]byte("CONNECT api.example.com:443 HTTP/1.1\r\n\r\n"))
		_ = c.(*gonet.TCPConn).CloseWrite()
	}()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if got, err := io.ReadAll(c); err != nil || string(got) != "CONNECT api.example.com:443 HTTP/1.1\r\n\r\n" {
		t.Fatalf("relayed %q, %v", got, err)
	}
	start := time.Now()
	if _, err := r.g.dialTCP(testCtx(t), netip.AddrPortFrom(Gateway, 3107)); err == nil {
		t.Fatal("a relay with nothing at its far end accepted")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("the reset took %v", time.Since(start))
	}
	if _, err := r.g.dialTCP(testCtx(t), netip.AddrPortFrom(Gateway, 3106)); err == nil {
		t.Fatal("a port of the gateway that is not relayed was reached")
	}
	waitDenial(t, r.n, "tcp", netip.AddrPortFrom(Gateway, 3106).String())
	if ds, _ := r.n.Denials(0); len(ds) != 1 {
		t.Fatalf("refusals %+v: want only the unrelayed port's", ds)
	}
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	if strings.Join(r.w.dialed, ",") != "unix "+sock+",tcp 127.0.0.1:3107" {
		t.Fatalf("the host dialed %v", r.w.dialed)
	}
}

func TestUDP(t *testing.T) {
	r := setup(t, nil)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			k, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(append([]byte("echo "), buf[:k]...), from)
		}
	}()
	dst := netip.AddrPortFrom(allowed, 9999)
	r.w.route("udp", dst.String(), pc.LocalAddr().String())
	c, err := r.g.dialUDP(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 2048)
	for i, msg := range []string{"one", "two"} {
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		k, err := c.Read(buf)
		if err != nil || string(buf[:k]) != "echo "+msg {
			t.Fatalf("datagram %d: %q %v", i, buf[:k], err)
		}
	}

	refused := netip.AddrPortFrom(denied, 53)
	c2, err := r.g.dialUDP(refused)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	_, _ = c2.Write([]byte("x"))
	waitDenial(t, r.n, "udp", refused.String())
}

func TestPing(t *testing.T) {
	r := setup(t, nil)
	if !r.g.ping(t, allowed, 7) {
		t.Fatal("no reply from an allowed address")
	}
	if got := <-r.pings; got != allowed {
		t.Fatalf("the host pinged %s", got)
	}
	if r.g.ping(t, denied, 8) {
		t.Fatal("a reply from a refused address")
	}
	waitDenial(t, r.n, "icmp", denied.String())
	if !r.g.ping(t, Gateway, 9) {
		t.Fatal("the gateway did not answer")
	}
	select {
	case ip := <-r.pings:
		t.Fatalf("the host pinged %s, which it had no need to", ip)
	default:
	}
}

func TestAPingTheHostGetsNoAnswerToIsNotAnswered(t *testing.T) {
	r := setup(t, func(c *Config) {
		c.Ping = func(context.Context, netip.Addr, uint16, uint16, []byte) bool { return false }
	})
	if r.g.ping(t, allowed, 1) {
		t.Fatal("an echo the host got no reply to was answered")
	}
}

// fakeResolver answers every query with its question and one A record.
func fakeResolver(t *testing.T) (udpAddr, tcpAddr string) {
	t.Helper()
	answer := func(q []byte) []byte {
		a := append([]byte(nil), q...)
		a[2] |= 0x80
		a[7] = 1 // ANCOUNT 1
		return append(a, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 10)
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			k, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(answer(buf[:k]), from)
		}
	}()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var l [2]byte
				if _, err := io.ReadFull(c, l[:]); err != nil {
					return
				}
				q := make([]byte, int(l[0])<<8|int(l[1]))
				if _, err := io.ReadFull(c, q); err != nil {
					return
				}
				a := answer(q)
				_, _ = c.Write(append([]byte{byte(len(a) >> 8), byte(len(a))}, a...))
			}()
		}
	}()
	return pc.LocalAddr().String(), ln.Addr().String()
}

var query = []byte("\xab\xcd\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01")

func TestDNSIsRelayedToTheHostsResolvers(t *testing.T) {
	udpAddr, tcpAddr := fakeResolver(t)
	r := setup(t, func(c *Config) {
		c.Resolvers = func() []string { return []string{"192.0.2.53:53"} }
	})
	r.w.route("udp", "192.0.2.53:53", udpAddr)
	r.w.route("tcp", "192.0.2.53:53", tcpAddr)
	gw := netip.AddrPortFrom(Gateway, 53)

	c, err := r.g.dialUDP(gw)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(query); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	k, err := c.Read(buf)
	if err != nil || k != len(query)+16 || buf[0] != 0xab || buf[3]&0x0f != 0 || buf[k-1] != 10 {
		t.Fatalf("udp answer % x, %v", buf[:k], err)
	}

	tc, err := r.g.dialTCP(testCtx(t), gw)
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	if _, err := tc.Write(append([]byte{0, byte(len(query))}, query...)); err != nil {
		t.Fatal(err)
	}
	_ = tc.SetReadDeadline(time.Now().Add(5 * time.Second))
	var l [2]byte
	if _, err := io.ReadFull(tc, l[:]); err != nil {
		t.Fatal(err)
	}
	a := make([]byte, int(l[0])<<8|int(l[1]))
	if _, err := io.ReadFull(tc, a); err != nil || a[0] != 0xab || a[len(a)-1] != 10 {
		t.Fatalf("tcp answer % x, %v", a, err)
	}
}

func TestDNSWithNoResolverFailsFast(t *testing.T) {
	r := setup(t, nil)
	c, err := r.g.dialUDP(netip.AddrPortFrom(Gateway, 53))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write(query)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	k, err := c.Read(buf)
	if err != nil || k != len(query) || buf[2]&0x80 == 0 || buf[3]&0x0f != 2 {
		t.Fatalf("want SERVFAIL, got % x, %v", buf[:k], err)
	}
}

func TestDialGuest(t *testing.T) {
	r := setup(t, nil)
	ln, err := gonet.ListenTCP(r.g.s, tcpip.FullAddress{NIC: 1, Port: 8080}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("from the guest"))
	}()
	c, err := r.n.DialGuest(testCtx(t), "tcp", 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "from the guest" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestDHCPOffersTheOneAddress(t *testing.T) {
	disc, err := dhcpv4.NewDiscovery(guestMAC)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := dhcpReply(disc)
	if err != nil || offer == nil {
		t.Fatalf("%v %v", offer, err)
	}
	if offer.MessageType() != dhcpv4.MessageTypeOffer || !offer.YourIPAddr.Equal(GuestIP.AsSlice()) {
		t.Fatalf("offer %s", offer.Summary())
	}
	if r := offer.Router(); len(r) != 1 || !r[0].Equal(Gateway.AsSlice()) {
		t.Fatalf("router %v", r)
	}
	if d := offer.DNS(); len(d) != 1 || !d[0].Equal(Gateway.AsSlice()) {
		t.Fatalf("dns %v", d)
	}
	req, err := dhcpv4.NewRequestFromOffer(offer)
	if err != nil {
		t.Fatal(err)
	}
	if ack, err := dhcpReply(req); err != nil || ack.MessageType() != dhcpv4.MessageTypeAck {
		t.Fatalf("ack %v %v", ack, err)
	}
	rel, _ := dhcpv4.New(dhcpv4.WithMessageType(dhcpv4.MessageTypeRelease))
	if r, _ := dhcpReply(rel); r != nil {
		t.Fatalf("an answer to a release: %s", r.Summary())
	}
}

func TestRangeJudge(t *testing.T) {
	for ip, refused := range map[string]bool{
		"1.1.1.1": false, "203.0.113.5": false,
		"10.0.0.1": true, "172.17.0.1": true, "192.168.1.1": true, "100.64.0.7": true,
		"169.254.169.254": true, "127.0.0.1": true, "0.0.0.0": true, "224.0.0.251": true,
		"255.255.255.255": true, "::1": true, "2001:db8::1": true,
	} {
		if got := rangeJudge(netip.MustParseAddr(ip)) != ""; got != refused {
			t.Errorf("%s: refused %v, want %v", ip, got, refused)
		}
	}
}

func TestDenialsAreReadOnce(t *testing.T) {
	var d denials
	d.add("tcp", "a", "x")
	d.add("udp", "b", "y")
	all, last := d.since(0)
	if len(all) != 2 || last != 2 {
		t.Fatalf("%+v %d", all, last)
	}
	d.add("icmp", "c", "z")
	more, last := d.since(last)
	if len(more) != 1 || more[0].Proto != "icmp" || last != 3 {
		t.Fatalf("%+v %d", more, last)
	}
}

// A guest that probes its lease before taking it (dhcpcd, RFC 5227) must
// hear nothing back: an answer means the address is someone else's, and
// the lease is declined. The gateway still answers for itself.
func TestOnlyTheGatewayAnswersARP(t *testing.T) {
	ours, theirs, err := Link()
	if err != nil {
		t.Fatal(err)
	}
	link, err := net.FileConn(theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	n, err := New(ours, Config{GuestMAC: guestMAC, Judge: testJudge,
		Dial: (&world{routes: map[string]string{}}).dial, Resolvers: func() []string { return nil }, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	answered := func(target netip.Addr) bool {
		frame := make([]byte, header.EthernetMinimumSize+header.ARPSize)
		header.Ethernet(frame).Encode(&header.EthernetFields{SrcAddr: tcpip.LinkAddress(guestMAC),
			DstAddr: header.EthernetBroadcastAddress, Type: header.ARPProtocolNumber})
		req := header.ARP(frame[header.EthernetMinimumSize:])
		req.SetIPv4OverEthernet()
		req.SetOp(header.ARPRequest)
		copy(req.HardwareAddressSender(), guestMAC)
		tpa := target.As4() // the sender's address stays 0.0.0.0: a probe
		copy(req.ProtocolAddressTarget(), tpa[:])
		if _, err := link.Write(frame); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 2048)
		_ = link.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		for {
			k, err := link.Read(buf)
			if err != nil {
				return false
			}
			f := buf[:k]
			if k < header.EthernetMinimumSize+header.ARPSize || header.Ethernet(f).Type() != header.ARPProtocolNumber {
				continue
			}
			r := header.ARP(f[header.EthernetMinimumSize:])
			if r.Op() == header.ARPReply && netip.AddrFrom4([4]byte(r.ProtocolAddressSender())) == target {
				return true
			}
		}
	}
	if !answered(Gateway) {
		t.Fatal("the gateway did not answer for itself")
	}
	for _, a := range []netip.Addr{GuestIP, netip.MustParseAddr("192.168.127.9"), allowed} {
		if answered(a) {
			t.Fatalf("something answered for %s", a)
		}
	}
}
