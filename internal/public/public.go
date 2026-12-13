// Package public tells an address on the public internet from one that is not.
// This server can be talked into connecting to an address somebody typed in,
// and must not become a way into the network it stands in.
package public

import "net/netip"

// The ranges that netip has no name for: shared by providers (RFC 6598), "this
// network", and everything from 240.0.0.0 up.
var others = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// Is reports whether ip is on the public internet. It wants the address a name
// resolved to and not the name, because a second lookup can have another answer.
func Is(ip []byte) bool {
	a, ok := netip.AddrFromSlice(ip)
	a = a.Unmap()
	if !ok || a.IsLoopback() || a.IsPrivate() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range others {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
