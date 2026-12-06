// Package trustedproxy answers whether a peer is a Trusted proxy: one whose address is in server.trusted_proxies.
package trustedproxy

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

var ErrInvalidEntry = errors.New("neither a CIDR nor an IP address")

// ipv4MappedPrefixBits is the ::ffff:0:0/96 that IPv4-mapped IPv6 addresses share.
const ipv4MappedPrefixBits = 96

// List is the Trusted proxies' ranges, built once from the config; its zero value trusts no peer.
type List struct {
	ranges []netip.Prefix
}

// Parse builds a List from CIDRs and bare IPv4/IPv6 addresses, a bare address meaning that one address.
func Parse(entries []string) (List, error) {
	ranges := make([]netip.Prefix, 0, len(entries))
	for i, entry := range entries {
		trustedRange, ok := parseEntry(entry)
		if !ok {
			return List{}, fmt.Errorf("entry at index %d is %w, got %q", i, ErrInvalidEntry, entry)
		}
		ranges = append(ranges, trustedRange)
	}
	return List{ranges: ranges}, nil
}

func parseEntry(entry string) (netip.Prefix, bool) {
	var trustedRange netip.Prefix
	if strings.Contains(entry, "/") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return netip.Prefix{}, false
		}
		trustedRange = prefix
	} else {
		address, err := netip.ParseAddr(entry)
		// A peer address never carries a zone, so a zoned entry would match nothing.
		if err != nil || address.Zone() != "" {
			return netip.Prefix{}, false
		}
		trustedRange = netip.PrefixFrom(address, address.BitLen())
	}
	// Peers are matched unmapped, so an IPv4-mapped entry is matched as the IPv4 range it names.
	if trustedRange.Addr().Is4In6() && trustedRange.Bits() >= ipv4MappedPrefixBits {
		trustedRange = netip.PrefixFrom(trustedRange.Addr().Unmap(), trustedRange.Bits()-ipv4MappedPrefixBits)
	}
	return trustedRange.Masked(), true
}

func (l List) IsEmpty() bool {
	return len(l.ranges) == 0
}

// Contains reports whether peer is a Trusted proxy; an IPv4-mapped IPv6 peer matches the IPv4 entries.
func (l List) Contains(peer netip.Addr) bool {
	if len(l.ranges) == 0 {
		return false
	}
	peer = peer.Unmap()
	for _, trustedRange := range l.ranges {
		if trustedRange.Contains(peer) {
			return true
		}
	}
	return false
}
