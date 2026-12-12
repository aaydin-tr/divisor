package trustedproxy

import (
	"bytes"
	"net/netip"
	"strconv"

	"github.com/aaydin-tr/divisor/pkg/helper"
)

// ClientIP is the Client IP of a request tcpPeer sent with these X-Forwarded-For lines (ADR 0016): tcpPeer unless it
// is a Trusted proxy, else the rightmost entry that is not a Trusted proxy's address, the leftmost when all are.
func (l List) ClientIP(tcpPeer netip.Addr, forwardedForLines [][]byte) netip.Addr {
	if !l.Contains(tcpPeer) {
		return tcpPeer
	}
	lastAddressReached := tcpPeer
	for lineIndex := len(forwardedForLines) - 1; lineIndex >= 0; lineIndex-- {
		entriesLeft := forwardedForLines[lineIndex]
		if IsAForwardedForLineWithoutEntries(entriesLeft) {
			continue
		}
		for lineHasEntriesLeft := true; lineHasEntriesLeft; {
			var entry []byte
			entriesLeft, entry, lineHasEntriesLeft = cutRightmostEntry(entriesLeft)
			address, isAnAddress := addressOfEntry(entry)
			if !isAnAddress {
				return lastAddressReached
			}
			lastAddressReached = address
			if !l.Contains(address) {
				return lastAddressReached
			}
		}
	}
	return lastAddressReached
}

// IsAForwardedForLineWithoutEntries is the one rule by which a line is dropped, from the chain divisor forwards and
// from the walk alike, so the walk reads the chain the Backend receives.
func IsAForwardedForLineWithoutEntries(line []byte) bool {
	return len(bytes.TrimSpace(line)) == 0
}

func cutRightmostEntry(entries []byte) (entriesLeft, rightmostEntry []byte, hasEntriesLeft bool) {
	lastComma := bytes.LastIndexByte(entries, ',')
	if lastComma < 0 {
		return nil, trimOptionalWhitespace(entries), false
	}
	return entries[:lastComma], trimOptionalWhitespace(entries[lastComma+1:]), true
}

// RFC 9110's OWS, space and horizontal tab, is all an entry is trimmed of: any other character around it, Unicode
// whitespace included, leaves an entry that is not an address.
const optionalWhitespace = " \t"

func trimOptionalWhitespace(entry []byte) []byte {
	return bytes.Trim(entry, optionalWhitespace)
}

// addressOfEntry reads an entry as the IP address it names, without its brackets, port and zone, unmapped as a peer
// is matched.
func addressOfEntry(entry []byte) (address netip.Addr, isAnAddress bool) {
	writtenAddress, isInBrackets, isWellFormed := cutBracketsAndPort(entry)
	if !isWellFormed {
		return netip.Addr{}, false
	}
	hasZone := false
	if zoneSign := bytes.IndexByte(writtenAddress, '%'); zoneSign >= 0 {
		zoneIsEmpty := zoneSign == len(writtenAddress)-1
		if zoneIsEmpty {
			return netip.Addr{}, false
		}
		writtenAddress, hasZone = writtenAddress[:zoneSign], true
	}
	// ParseAddr keeps nothing of its input in an address without a zone.
	address, err := netip.ParseAddr(helper.B2S(writtenAddress))
	if err != nil {
		return netip.Addr{}, false
	}
	// Brackets and a zone are an IPv6 address's, as netip reads them.
	if (isInBrackets || hasZone) && !address.Is6() {
		return netip.Addr{}, false
	}
	return address.Unmap(), true
}

// cutBracketsAndPort returns the address part of an entry written as an address, IPv4:port, [IPv6] or [IPv6]:port.
func cutBracketsAndPort(entry []byte) (writtenAddress []byte, isInBrackets, isWellFormed bool) {
	if len(entry) > 0 && entry[0] == '[' {
		closingBracket := bytes.IndexByte(entry, ']')
		if closingBracket < 0 {
			return nil, true, false
		}
		afterTheBrackets := entry[closingBracket+1:]
		hasNoPortOrAPort := len(afterTheBrackets) == 0 || (afterTheBrackets[0] == ':' && isAPort(afterTheBrackets[1:]))
		return entry[1:closingBracket], true, hasNoPortOrAPort
	}
	// A single colon sets off an IPv4 address's port: an IPv6 address has at least two.
	if colon := bytes.IndexByte(entry, ':'); colon >= 0 && colon == bytes.LastIndexByte(entry, ':') {
		return entry[:colon], false, isAPort(entry[colon+1:])
	}
	return entry, false, true
}

// isAPort reads a port as netip.ParseAddrPort does.
func isAPort(written []byte) bool {
	_, err := strconv.ParseUint(helper.B2S(written), 10, 16)
	return err == nil
}
