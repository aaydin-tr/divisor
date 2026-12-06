// Package trustedproxy answers whether a peer is a Trusted proxy: one whose address is in server.trusted_proxies.
package trustedproxy

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

var (
	ErrInvalidEntry = errors.New("neither a CIDR nor an IP address")
	// ErrIPv4MappedEntryWiderThanTheMappedRange: such an entry would mask to an IPv6 range (::ffff:0:0/80 is ::/80).
	ErrIPv4MappedEntryWiderThanTheMappedRange = errors.New("an IPv4-mapped CIDR wider than ::ffff:0:0/96")
)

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
		trustedRange, err := parseEntry(entry)
		if err != nil {
			return List{}, fmt.Errorf("entry at index %d is %w, got %q", i, err, entry)
		}
		ranges = append(ranges, trustedRange)
	}
	return List{ranges: ranges}, nil
}

func parseEntry(entry string) (netip.Prefix, error) {
	var trustedRange netip.Prefix
	if strings.Contains(entry, "/") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return netip.Prefix{}, ErrInvalidEntry
		}
		trustedRange = prefix
	} else {
		address, err := netip.ParseAddr(entry)
		// A peer address never carries a zone, so a zoned entry would match nothing.
		if err != nil || address.Zone() != "" {
			return netip.Prefix{}, ErrInvalidEntry
		}
		trustedRange = netip.PrefixFrom(address, address.BitLen())
	}
	// Peers are matched unmapped, so an IPv4-mapped entry is matched as the IPv4 range it names.
	if trustedRange.Addr().Is4In6() {
		if trustedRange.Bits() < ipv4MappedPrefixBits {
			return netip.Prefix{}, ErrIPv4MappedEntryWiderThanTheMappedRange
		}
		trustedRange = netip.PrefixFrom(trustedRange.Addr().Unmap(), trustedRange.Bits()-ipv4MappedPrefixBits)
	}
	return trustedRange.Masked(), nil
}

func (l List) IsEmpty() bool {
	return len(l.ranges) == 0
}

// Contains reports whether peer is a Trusted proxy; an IPv4-mapped IPv6 peer matches the IPv4 entries.
func (l List) Contains(peer netip.Addr) bool {
	if l.IsEmpty() {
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
