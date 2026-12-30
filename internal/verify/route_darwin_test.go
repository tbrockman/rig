package verify

import (
	"slices"
	"testing"
)

func TestNetstatDefaultSkipsAVPNsRoute(t *testing.T) {
	out := `Routing tables

Internet:
Destination        Gateway            Flags               Netif Expire
default            link#23            UCSIg               utun4
default            192.0.2.1          UGScg                 en0
127                127.0.0.1          UCS                   lo0
`
	if iface, gw := parseNetstatDefault(out); iface != "en0" || gw != "192.0.2.1" {
		t.Fatalf("%q %q", iface, gw)
	}
	if iface, gw := parseNetstatDefault("Internet:\ndefault link#23 UCSIg utun4\n"); iface != "" || gw != "" {
		t.Fatalf("a VPN's route alone: %q %q", iface, gw)
	}
}

func TestARPTableLeavesOutWhatNothingAnswered(t *testing.T) {
	out := `? (192.0.2.1) at 52:54:0:12:34:56 on en0 ifscope [ethernet]
? (192.0.2.7) at (incomplete) on en0 ifscope [ethernet]
? (192.0.2.9) at 52:54:0:ab:cd:ef on en0 ifscope [ethernet]
? (192.0.2.20) at 52:54:0:aa:bb:cc on en0 ifscope permanent [ethernet]
? (192.0.2.255) at ff:ff:ff:ff:ff:ff on en0 ifscope [ethernet]
? (224.0.0.251) at 1:0:5e:0:0:fb on en0 ifscope permanent [ethernet]
? (198.51.100.4) at 52:54:0:11:22:33 on bridge100 ifscope [bridge]
`
	if got := parseARP(out, "en0"); !slices.Equal(got, []string{"192.0.2.1", "192.0.2.9"}) {
		t.Fatalf("en0: %v", got)
	}
	if got := parseARP(out, ""); !slices.Equal(got, []string{"192.0.2.1", "192.0.2.9", "198.51.100.4"}) {
		t.Fatalf("any: %v", got)
	}
}
