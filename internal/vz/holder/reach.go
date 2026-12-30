//go:build darwin

package holder

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/tbrockman/rig/internal/netstack"
)

// dnsQuery is example.com's A record, as rig-guestd's DNS probe asks it.
var dnsQuery = []byte("\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01")

// reach says whether this host, from the holder, reaches addr by mech: the
// other half of a refusal. A guest's probe that fails proves its network
// refused it only where this side gets through.
func reach(ctx context.Context, mech, addr string) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	switch mech {
	case "tcp":
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false, err.Error()
		}
		c.Close()
		return true, ""
	case "dns":
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, "53")
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "udp", addr)
		if err != nil {
			return false, err.Error()
		}
		defer c.Close()
		dl, _ := ctx.Deadline()
		_ = c.SetDeadline(dl)
		if _, err := c.Write(dnsQuery); err != nil {
			return false, err.Error()
		}
		buf := make([]byte, 1500)
		n, err := c.Read(buf)
		if err != nil {
			return false, err.Error()
		}
		return n >= 2 && buf[0] == 0x12 && buf[1] == 0x34, ""
	case "icmp":
		ip, err := netip.ParseAddr(addr)
		if err != nil {
			return false, err.Error()
		}
		ok, err := netstack.Ping(ctx, ip, 1, []byte("rig verify"))
		if err != nil {
			return false, err.Error()
		}
		if !ok {
			return false, "no answer"
		}
		return true, ""
	}
	return false, "no such mechanism: " + mech
}
