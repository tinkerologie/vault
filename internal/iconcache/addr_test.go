package iconcache

import (
	"net/netip"
	"testing"
)

// The dial check refuses every address that is not public unicast, in
// IPv4, IPv6 and IPv4-mapped IPv6 form (#949).
func TestCheckAddrRefusesNonPublicAddresses(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "127.8.8.8", "::1", "::ffff:127.0.0.1", // loopback
		"10.0.0.5", "172.16.3.4", "192.168.1.10", "fd00::1", "::ffff:192.168.1.10", // private
		"169.254.169.254", "fe80::1", "::ffff:169.254.169.254", // link-local
		"224.0.0.1", "239.255.255.250", "ff02::1", "ff05::2", // multicast
		"0.0.0.0", "::", "::ffff:0.0.0.0", "0.1.2.3", // unspecified / "this network"
		"100.64.0.1", "100.127.255.254", // shared address space (CGNAT, Tailscale)
		"255.255.255.255", // broadcast
	} {
		if err := checkAddr(netip.AddrPortFrom(netip.MustParseAddr(s), 443)); err == nil {
			t.Errorf("checkAddr(%s) allowed a non-public address", s)
		}
	}
	for _, s := range []string{"185.199.108.133", "140.82.112.3", "2606:50c0:8000::154", "::ffff:185.199.108.133"} {
		if err := checkAddr(netip.AddrPortFrom(netip.MustParseAddr(s), 443)); err != nil {
			t.Errorf("checkAddr(%s) refused a public address: %v", s, err)
		}
	}
}
