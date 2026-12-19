package iconcache

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

// errBlockedAddr is returned when a connection would reach an address that
// is not public unicast.
var errBlockedAddr = errors.New("address is not public")

var (
	thisNetwork  = netip.MustParsePrefix("0.0.0.0/8")
	sharedSpace  = netip.MustParsePrefix("100.64.0.0/10")
	ipv4Broadcst = netip.MustParseAddr("255.255.255.255")
)

// checkAddr refuses loopback, private, link-local, multicast, unspecified,
// "this network", shared (CGNAT) and broadcast addresses. IPv4-mapped IPv6
// addresses are judged as the IPv4 address they carry.
func checkAddr(ap netip.AddrPort) error {
	ip := ap.Addr().Unmap()
	switch {
	case !ip.IsValid(),
		ip.IsLoopback(),
		ip.IsPrivate(),
		ip.IsLinkLocalUnicast(),
		ip.IsLinkLocalMulticast(),
		ip.IsInterfaceLocalMulticast(),
		ip.IsMulticast(),
		ip.IsUnspecified(),
		thisNetwork.Contains(ip),
		sharedSpace.Contains(ip),
		ip == ipv4Broadcst:
		return fmt.Errorf("%w: %s", errBlockedAddr, ip)
	}
	return nil
}

// dialControl adapts an address check to net.Dialer.Control, which runs for
// every connection the client opens, redirects included, after DNS
// resolution and before connecting.
func dialControl(check func(netip.AddrPort) error) func(network, address string, _ syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("%w: unparseable %q", errBlockedAddr, address)
		}
		return check(ap)
	}
}
