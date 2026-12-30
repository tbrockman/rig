//go:build darwin

package holder

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tbrockman/rig/internal/manifest"
	rvz "github.com/tbrockman/rig/internal/vz"
)

// Keys the record keeps the manifest's ports and forwards under, as rig
// does on an Incus instance.
const (
	portsKey    = "user.rig.ports"
	forwardsKey = "user.rig.forwards"
)

func recordedForwards(r *rvz.Record) []int {
	var ports []int
	if raw := r.Config[forwardsKey]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &ports)
	}
	return ports
}

// recordedProxyPort is the port of the guest's own proxy, which its gateway
// relays to the proxy's Unix socket here; 0 for a guest that proxies
// nothing.
func recordedProxyPort(r *rvz.Record) int {
	p, err := strconv.Atoi(r.Config[rvz.ProxyPortKey])
	if err != nil || p < 1 || p > 65535 {
		return 0
	}
	return p
}

// published is what the holder publishes, for `rig status`.
func (h *holder) published() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]string(nil), h.pubs...)
	sort.Strings(out)
	return out
}

// DefaultRouteIP is this host's address on its default route: where a port
// with no host_ip is published, as it is on Incus.
func DefaultRouteIP() (netip.Addr, error) {
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9})
	if err != nil {
		return netip.Addr{}, fmt.Errorf("this host has no default route: %w", err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}

func expand(r string) ([]int, error) {
	lo, hi, isRange := strings.Cut(r, "-")
	a, err := strconv.Atoi(lo)
	if err != nil {
		return nil, err
	}
	b := a
	if isRange {
		if b, err = strconv.Atoi(hi); err != nil {
			return nil, err
		}
	}
	var out []int
	for p := a; p <= b; p++ {
		out = append(out, p)
	}
	return out, nil
}

// publish listens on this host for each of the manifest's ports and carries
// what arrives to the guest's port through its network: the guest sees it
// come from its gateway, as it would from Incus's proxy.
func (h *holder) publish() error {
	raw := h.rec.Config[portsKey]
	if raw == "" || raw == "[]" {
		return nil
	}
	if h.net == nil {
		return fmt.Errorf("%s has no network, so its ports cannot be published", h.name)
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return fmt.Errorf("%s is not a port list: %w", portsKey, err)
	}
	var errs []string
	for _, s := range list {
		p, err := manifest.ParsePort(s)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		hostIP := p.HostIP
		if hostIP == "" {
			ip, err := DefaultRouteIP()
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			hostIP = ip.String()
		}
		pubs, err := expand(p.Published)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		targets, err := expand(p.Target)
		if err != nil || len(targets) != len(pubs) {
			errs = append(errs, fmt.Sprintf("port %s: the ranges differ in size", s))
			continue
		}
		for i := range pubs {
			addr := net.JoinHostPort(hostIP, strconv.Itoa(pubs[i]))
			if err := h.publishOne(p.Protocol, addr, uint16(targets[i])); err != nil {
				errs = append(errs, err.Error())
				continue
			}
			h.mu.Lock()
			h.pubs = append(h.pubs, fmt.Sprintf("%s->%d/%s", addr, targets[i], p.Protocol))
			h.mu.Unlock()
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("publishing ports: %s", strings.Join(errs, "; "))
	}
	return nil
}

func (h *holder) publishOne(proto, addr string, target uint16) error {
	switch proto {
	case "tcp":
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		go func() { <-h.ctx.Done(); ln.Close() }()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
					g, err := h.net.DialGuest(ctx, "tcp", target)
					cancel()
					if err != nil {
						return
					}
					splice(c, g, true)
				}()
			}
		}()
	case "udp":
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		go func() { <-h.ctx.Done(); pc.Close() }()
		go h.relayUDP(pc, target)
	default:
		return fmt.Errorf("no such protocol %q", proto)
	}
	return nil
}

// relayUDP carries each sender's datagrams to the guest's port on a flow of
// its own, and the guest's answers back to that sender, until it falls quiet.
func (h *holder) relayUDP(pc net.PacketConn, target uint16) {
	var mu sync.Mutex
	flows := map[string]net.Conn{}
	buf := make([]byte, 65535)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		key := from.String()
		mu.Lock()
		g := flows[key]
		if g == nil {
			if g, err = h.net.DialGuest(h.ctx, "udp", target); err != nil {
				mu.Unlock()
				continue
			}
			flows[key] = g
			go func(g net.Conn, to net.Addr) {
				defer func() {
					mu.Lock()
					delete(flows, key)
					mu.Unlock()
					g.Close()
				}()
				b := make([]byte, 65535)
				for {
					_ = g.SetReadDeadline(time.Now().Add(60 * time.Second))
					k, err := g.Read(b)
					if err != nil {
						return
					}
					_, _ = pc.WriteTo(b[:k], to)
				}
			}(g, from)
		}
		mu.Unlock()
		_, _ = g.Write(buf[:n])
	}
}

// startForwards carries each port from 127.0.0.1 here to 127.0.0.1 in the
// guest, through rig-guestd: `rig forward`, held for as long as the VM runs.
func (h *holder) startForwards(ports []int) error {
	var errs []string
	for _, p := range ports {
		h.mu.Lock()
		_, held := h.fwds[p]
		h.mu.Unlock()
		if held {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		h.mu.Lock()
		h.fwds[p] = ln
		h.mu.Unlock()
		h.logf("forwarding 127.0.0.1:%d to the guest's port %d", p, p)
		go func(p int) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					ctx, cancel := context.WithTimeout(h.ctx, 15*time.Second)
					g, err := h.guestClient().DialGuest(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
					cancel()
					if err != nil {
						h.logf("forward %d: %v", p, err)
						return
					}
					splice(c, g, true)
				}()
			}
		}(p)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (h *holder) stopForwards(ports []int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(ports) == 0 {
		for p := range h.fwds {
			ports = append(ports, p)
		}
	}
	for _, p := range ports {
		if l, ok := h.fwds[p]; ok {
			l.Close()
			delete(h.fwds, p)
			h.logf("no longer forwarding %d", p)
		}
	}
}
