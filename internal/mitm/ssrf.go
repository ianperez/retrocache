package mitm

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

var errSSRFBlocked = errors.New("passthrough target IP blocked by SSRF policy")

var blockedSSRFPrefixes = []netip.Prefix{
	// IPv4 special-use / non-public ranges
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// IPv6 special-use / translation / documentation / deprecated ranges
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

func checkSSRFAddr(addr netip.Addr) error {
	// Reject zoned IPv6 addresses BEFORE Unmap()/Prefix.Contains because netip.Prefix.Contains
	// unconditionally returns false for any zoned IP (e.g. fe80::1%eth0).
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned IP %q", errSSRFBlocked, addr)
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return fmt.Errorf("%w: non-public IP %s", errSSRFBlocked, addr)
	}
	for _, pfx := range blockedSSRFPrefixes {
		if pfx.Contains(addr) {
			return fmt.Errorf("%w: special-use IP %s in %s", errSSRFBlocked, addr, pfx)
		}
	}
	return nil
}

func ssrfDialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: unparseable target %q", errSSRFBlocked, address)
	}
	return checkSSRFAddr(ap.Addr())
}
