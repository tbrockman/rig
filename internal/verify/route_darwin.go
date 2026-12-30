package verify

import (
	"net"
	"os/exec"
	"strings"
)

// defaultRoute reads the interface and gateway of the default route that
// leads to the LAN. A VPN puts its own default first, on a utun with no
// gateway address; the LAN's is the first with one.
func defaultRoute() (iface, gateway string) {
	out, err := exec.Command("netstat", "-rn", "-f", "inet").Output()
	if err != nil {
		return "", ""
	}
	return parseNetstatDefault(string(out))
}

func parseNetstatDefault(out string) (iface, gateway string) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		// Destination, Gateway, Flags, Netif[, Expire]
		if len(f) < 4 || f[0] != "default" {
			continue
		}
		if ip := net.ParseIP(f[1]); ip != nil && ip.To4() != nil {
			return f[3], f[1]
		}
	}
	return "", ""
}

// neighbours lists the answered entries of the ARP table on iface (any
// interface when it is empty), in the table's order.
func neighbours(iface string) []string {
	out, err := exec.Command("arp", "-an").Output()
	if err != nil {
		return nil
	}
	return parseARP(string(out), iface)
}

// parseARP reads arp -an:
//
//	? (192.0.2.7) at 52:54:0:12:34:56 on en0 ifscope [ethernet]
//
// leaving out what nothing answered for, broadcast and multicast, and this
// host's own addresses, which macOS lists as permanent.
func parseARP(out, iface string) []string {
	var ips []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[2] != "at" || f[4] != "on" {
			continue
		}
		ip := net.ParseIP(strings.Trim(f[1], "()"))
		if ip == nil || ip.To4() == nil || ip.IsMulticast() || f[3] == "(incomplete)" ||
			f[3] == "ff:ff:ff:ff:ff:ff" || strings.Contains(line, " permanent ") {
			continue
		}
		if iface != "" && f[5] != iface {
			continue
		}
		ips = append(ips, ip.String())
	}
	return ips
}
