package netstack

import (
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/tbrockman/rig/internal/policy"
)

// Judge says why the guest may not reach ip, or "" when it may. It runs at
// every new flow, before anything is dialed.
type Judge func(ip netip.Addr) string

// refused are the ranges no guest reaches: the policy's, which the Incus ACL
// rejects too, and what matters only because this process dials from the
// host itself: loopback, 0/8 (macOS dials 0.0.0.0 as loopback), multicast
// and the reserved block with the broadcast address.
var refused = func() []netip.Prefix {
	var out []netip.Prefix
	for _, r := range append(append([]string{}, policy.RejectRanges...),
		"127.0.0.0/8", "0.0.0.0/8", "224.0.0.0/4", "240.0.0.0/4") {
		out = append(out, netip.MustParsePrefix(r))
	}
	return out
}()

// HostJudge is the judge a holder uses: a refused range, an address of this
// host, or an address this host reaches by another route than the default
// one, which is a VPN's or a tunnel's.
func HostJudge(ip netip.Addr) string {
	if why := rangeJudge(ip); why != "" {
		return why
	}
	// Read at each flow: Wi-Fi roams, and a VPN comes up after the VM.
	own, err := net.InterfaceAddrs()
	if err != nil {
		return "this host's addresses cannot be read"
	}
	for _, a := range own {
		if n, ok := a.(*net.IPNet); ok {
			if o, ok := netip.AddrFromSlice(n.IP); ok && o.Unmap() == ip {
				return "an address of this host"
			}
		}
	}
	// Connecting a UDP socket picks a route and sends nothing. 192.0.2.1 is
	// TEST-NET-1, which only ever follows the default route.
	src, err := source(ip)
	if err != nil {
		return "no route"
	}
	if def, err := source(netip.MustParseAddr("192.0.2.1")); err != nil || src != def {
		return "not by the default route"
	}
	return ""
}

// rangeJudge refuses what is not IPv4, and the refused ranges.
func rangeJudge(ip netip.Addr) string {
	ip = ip.Unmap()
	if !ip.Is4() {
		return "not IPv4"
	}
	for _, r := range refused {
		if r.Contains(ip) {
			return "in " + r.String()
		}
	}
	return ""
}

func source(ip netip.Addr) (netip.Addr, error) {
	c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 9)))
	if err != nil {
		return netip.Addr{}, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}

// Denial is one flow the guest opened and the judge refused.
type Denial struct {
	Seq   int       `json:"seq"`
	Time  time.Time `json:"time"`
	Proto string    `json:"proto"` // tcp, udp or icmp
	Addr  string    `json:"addr"`  // ip:port, or an address for icmp
	Why   string    `json:"why"`
}

// denials keeps the most recent refusals. Seq only grows, so a reader asks
// for what came after the last one it saw.
type denials struct {
	mu   sync.Mutex
	next int
	ring []Denial
	// logged is when each flow's refusal was last logged: a guest retrying
	// one blocked address would otherwise fill the holder's log.
	logged map[string]time.Time
}

// logEvery is how often one flow's refusals are logged; all are recorded.
const logEvery = time.Minute

func (d *denials) firstInAWhile(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if last, ok := d.logged[key]; ok && now.Sub(last) < logEvery {
		return false
	}
	if d.logged == nil || len(d.logged) >= 1024 {
		d.logged = map[string]time.Time{}
	}
	d.logged[key] = now
	return true
}

const keepDenials = 4096

func (d *denials) add(proto, addr, why string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	if len(d.ring) == keepDenials {
		d.ring = d.ring[1:]
	}
	d.ring = append(d.ring, Denial{Seq: d.next, Time: time.Now(), Proto: proto, Addr: addr, Why: why})
}

func (d *denials) since(seq int) ([]Denial, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Denial
	for _, x := range d.ring {
		if x.Seq > seq {
			out = append(out, x)
		}
	}
	return out, d.next
}
