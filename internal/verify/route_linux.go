//go:build !darwin

package verify

import (
	"bufio"
	"os"
	"strings"
)

// defaultRoute reads the interface and gateway of the default route.
func defaultRoute() (iface, gateway string) {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return "", ""
	}
	defer f.Close()

	scan := bufio.NewScanner(f)
	scan.Scan() // header
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		if ip := hexLEToIP(fields[2]); ip != "" {
			return fields[0], ip
		}
	}
	return "", ""
}

// neighbours lists the complete entries of the ARP table on iface (any
// interface when it is empty), in the table's order.
func neighbours(iface string) []string {
	f, err := os.Open("/proc/net/arp")
	if err != nil {
		return nil
	}
	defer f.Close()

	scan := bufio.NewScanner(f)
	scan.Scan() // header
	var out []string
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		// IP, HW type, flags, HW address, mask, device. Flags 0x0 is an
		// incomplete entry — an address nothing answered for.
		if len(fields) < 6 || fields[2] == "0x0" {
			continue
		}
		if iface != "" && fields[5] != iface {
			continue
		}
		out = append(out, fields[0])
	}
	return out
}
