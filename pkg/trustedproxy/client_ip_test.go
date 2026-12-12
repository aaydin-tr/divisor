package trustedproxy

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func forwardedForLines(lines ...string) [][]byte {
	asBytes := make([][]byte, len(lines))
	for i, line := range lines {
		asBytes[i] = []byte(line)
	}
	return asBytes
}

func TestClientIPIsReadFromATrustedProxysXForwardedFor(t *testing.T) {
	t.Parallel()

	trusted := []string{"10.0.0.0/8", "fd00::/8"}
	const trustedPeer = "10.0.0.5"
	tests := []struct {
		name             string
		trustedProxyList []string
		tcpPeer          string
		lines            [][]byte
		wantClientIP     string
	}{
		{"the only entry", trusted, trustedPeer, forwardedForLines("203.0.113.9"), "203.0.113.9"},
		{"the rightmost untrusted entry among trusted ones", trusted, trustedPeer, forwardedForLines("198.51.100.7, 203.0.113.9, 10.0.0.6, fd00::7"), "203.0.113.9"},
		{"an IPv6 client", trusted, trustedPeer, forwardedForLines("2001:db8::1, 10.0.0.6"), "2001:db8::1"},
		{"entries without a space after the comma, or padded with spaces and tabs", trusted, trustedPeer, forwardedForLines("198.51.100.7,203.0.113.9 ,\t10.0.0.6  "), "203.0.113.9"},
		{"entries padded with tabs only", trusted, trustedPeer, forwardedForLines("\t203.0.113.9\t,\t10.0.0.6\t"), "203.0.113.9"},
		{"what is left of the first untrusted entry is never read", trusted, trustedPeer, forwardedForLines("not an address,, 203.0.113.9, 10.0.0.6"), "203.0.113.9"},

		{"a no-break space before an entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.6, 10.0.0.7"), "10.0.0.7"},
		{"a no-break space after an entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.6 , 10.0.0.7"), "10.0.0.7"},
		{"a line that starts with a no-break space: the TCP peer", trusted, trustedPeer, forwardedForLines("203.0.113.9", " 6.6.6.6"), trustedPeer},
		{"a line that ends with a no-break space: the TCP peer", trusted, trustedPeer, forwardedForLines("203.0.113.9", "6.6.6.6 "), trustedPeer},
		{"a next-line character before an entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, \u008510.0.0.6"), trustedPeer},
		{"an em space after an entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.6 "), trustedPeer},
		{"a vertical tab before an entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, \v10.0.0.6"), trustedPeer},
		{"a form feed after an entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.6\f"), trustedPeer},

		{"every entry is a Trusted proxy's: the leftmost", trusted, trustedPeer, forwardedForLines("10.0.0.7, fd00::8, 10.0.0.6"), "10.0.0.7"},
		{"the only entry is the Trusted proxy itself", trusted, trustedPeer, forwardedForLines(trustedPeer), trustedPeer},

		{"an entry that is not an address at the right end: the TCP peer", trusted, trustedPeer, forwardedForLines("203.0.113.9, unknown"), trustedPeer},
		{"an entry that is not an address in the middle: the entry to its right", trusted, trustedPeer, forwardedForLines("203.0.113.9, unknown, 10.0.0.6"), "10.0.0.6"},
		{"a hostname stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, lb.internal, 10.0.0.6"), "10.0.0.6"},
		{"an empty element between two commas stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9,, 10.0.0.6"), "10.0.0.6"},
		{"a blank element between two commas stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, , 10.0.0.6"), "10.0.0.6"},
		{"an empty element at the right end: the TCP peer", trusted, trustedPeer, forwardedForLines("203.0.113.9,"), trustedPeer},
		{"an empty element at the left end, every other entry trusted", trusted, trustedPeer, forwardedForLines(", 10.0.0.7, 10.0.0.6"), "10.0.0.7"},
		{"only a comma", trusted, trustedPeer, forwardedForLines(","), trustedPeer},
		{"an IPv4 entry with a port is read as its address", trusted, trustedPeer, forwardedForLines("198.51.100.7, 203.0.113.9:5678, 10.0.0.6"), "203.0.113.9"},
		{"a bracketed IPv6 entry is read as its address", trusted, trustedPeer, forwardedForLines("198.51.100.7, [2001:db8::1], 10.0.0.6"), "2001:db8::1"},
		{"a bracketed IPv6 entry with a port is read as its address", trusted, trustedPeer, forwardedForLines("198.51.100.7, [2001:db8::1]:443, 10.0.0.6"), "2001:db8::1"},
		{"an IPv6 entry's zone is dropped", trusted, trustedPeer, forwardedForLines("198.51.100.7, fe80::1%eth0, 10.0.0.6"), "fe80::1"},
		{"a bracketed IPv6 entry's zone is dropped", trusted, trustedPeer, forwardedForLines("198.51.100.7, [fe80::1%eth0]:443, 10.0.0.6"), "fe80::1"},
		{"an IPv6 entry without brackets has no port: it is read whole", trusted, trustedPeer, forwardedForLines("198.51.100.7, 2001:db8::1:443, 10.0.0.6"), "2001:db8::1:443"},
		{"a Trusted proxy's entry written with a port is passed over", trusted, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.7:8443, [fd00::7]:443, [fd00::8], fd00::9%eth0"), "203.0.113.9"},
		{"every entry is a Trusted proxy's, written with ports: the leftmost, without its port", trusted, trustedPeer, forwardedForLines("10.0.0.7:8443, [fd00::7]:443"), "10.0.0.7"},
		{"an IPv4-mapped entry in brackets with a port, inside an IPv4 range, is passed over", trusted, trustedPeer, forwardedForLines("203.0.113.9, [::ffff:10.0.0.6]:443"), "203.0.113.9"},
		{"an IPv4-mapped entry in brackets with a port, outside every range, is the Client IP", trusted, trustedPeer, forwardedForLines("198.51.100.7, [::ffff:203.0.113.9]:443, 10.0.0.6"), "203.0.113.9"},

		{"a hostname with a port stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, lb.internal:443, 10.0.0.6"), "10.0.0.6"},
		{"a port without an address stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, :5678, 10.0.0.6"), "10.0.0.6"},
		{"an IPv4 entry with a colon and no port stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 198.51.100.7:, 10.0.0.6"), "10.0.0.6"},
		{"a port that is not a number stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 198.51.100.7:http, 10.0.0.6"), "10.0.0.6"},
		{"a port above 65535 stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 198.51.100.7:65536, 10.0.0.6"), "10.0.0.6"},
		{"an unclosed bracket stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, [2001:db8::1, 10.0.0.6"), "10.0.0.6"},
		{"a closing bracket without an opening one stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 2001:db8::1], 10.0.0.6"), "10.0.0.6"},
		{"empty brackets stop the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, []:443, 10.0.0.6"), "10.0.0.6"},
		{"a bracketed entry with a colon and no port stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, [2001:db8::1]:, 10.0.0.6"), "10.0.0.6"},
		{"a bracketed entry followed by anything but a port stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, [2001:db8::1]443, 10.0.0.6"), "10.0.0.6"},
		{"a bracketed hostname stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, [lb.internal]:443, 10.0.0.6"), "10.0.0.6"},
		{"a bracketed IPv4 entry stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, [198.51.100.7]:443, 10.0.0.6"), "10.0.0.6"},
		{"an IPv4 entry with a zone stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, 198.51.100.7%eth0, 10.0.0.6"), "10.0.0.6"},
		{"an empty zone stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, fe80::1%, 10.0.0.6"), "10.0.0.6"},
		{"a zone without an address stops the walk", trusted, trustedPeer, forwardedForLines("203.0.113.9, %eth0, 10.0.0.6"), "10.0.0.6"},
		{"a malformed entry at the right end: the TCP peer", trusted, trustedPeer, forwardedForLines("203.0.113.9, lb.internal:443"), trustedPeer},

		{"no lines: the TCP peer", trusted, trustedPeer, nil, trustedPeer},
		{"only an empty line: the TCP peer", trusted, trustedPeer, forwardedForLines(""), trustedPeer},
		{"several lines are one chain in arrival order", trusted, trustedPeer, forwardedForLines("198.51.100.7, 203.0.113.9", "10.0.0.6", "fd00::7, 10.0.0.8"), "203.0.113.9"},
		{"several lines, the client on the last", trusted, trustedPeer, forwardedForLines("198.51.100.7", "10.0.0.6, 203.0.113.9"), "203.0.113.9"},
		{"several lines, every entry trusted: the first line's leftmost", trusted, trustedPeer, forwardedForLines("10.0.0.7, 10.0.0.8", "10.0.0.6"), "10.0.0.7"},
		{"an empty line among lines is dropped", trusted, trustedPeer, forwardedForLines("203.0.113.9", "", "10.0.0.6"), "203.0.113.9"},
		{"a line of whitespace among lines is dropped", trusted, trustedPeer, forwardedForLines("203.0.113.9", " \t ", "10.0.0.6"), "203.0.113.9"},
		{"an empty last line is dropped", trusted, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.6", ""), "203.0.113.9"},
		{"a line of only a no-break space is dropped, as from the chain divisor forwards", trusted, trustedPeer, forwardedForLines("203.0.113.9", "\u00a0", "10.0.0.6"), "203.0.113.9"},
		{"a line ending in a comma stops the walk there", trusted, trustedPeer, forwardedForLines("203.0.113.9,", "10.0.0.6"), "10.0.0.6"},

		{"an IPv4-mapped entry inside an IPv4 range is passed over", trusted, trustedPeer, forwardedForLines("203.0.113.9, ::ffff:10.0.0.6"), "203.0.113.9"},
		{"an IPv4-mapped entry outside every range is the Client IP", trusted, trustedPeer, forwardedForLines("198.51.100.7, ::ffff:203.0.113.9, 10.0.0.6"), "203.0.113.9"},
		{"an IPv4-mapped Trusted proxy", trusted, "::ffff:10.0.0.5", forwardedForLines("203.0.113.9"), "203.0.113.9"},
		{"an IPv6 Trusted proxy", trusted, "fd00::5", forwardedForLines("203.0.113.9, 10.0.0.6"), "203.0.113.9"},

		{"a peer that is not a Trusted proxy: the TCP peer, whatever its chain", trusted, "192.0.2.4", forwardedForLines("203.0.113.9, 10.0.0.6"), "192.0.2.4"},
		{"a peer that is not a Trusted proxy and names itself last", trusted, "192.0.2.4", forwardedForLines("203.0.113.9, 192.0.2.4"), "192.0.2.4"},
		{"an empty list: the TCP peer, whatever its chain", nil, trustedPeer, forwardedForLines("203.0.113.9, 10.0.0.6"), trustedPeer},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			trustedProxies, err := Parse(test.trustedProxyList)
			require.NoError(t, err)
			clientIP := trustedProxies.ClientIP(netip.MustParseAddr(test.tcpPeer), test.lines)
			assert.Equal(t, netip.MustParseAddr(test.wantClientIP), clientIP)
		})
	}
}

func TestTheClientIPOfAnAddressIsWrittenOneWayHoweverTheEntrySpelledIt(t *testing.T) {
	t.Parallel()

	trustedProxies, err := Parse([]string{"10.0.0.0/8"})
	require.NoError(t, err)
	tcpPeer := netip.MustParseAddr("10.0.0.5")
	tests := []struct {
		name, entry, wantWritten string
	}{
		{"an IPv4 address", "203.0.113.9", "203.0.113.9"},
		{"an IPv4 address with a port", "203.0.113.9:5678", "203.0.113.9"},
		{"an IPv4-mapped address as IPv4", "::ffff:203.0.113.9", "203.0.113.9"},
		{"an IPv4-mapped address in uppercase as IPv4", "::FFFF:203.0.113.9", "203.0.113.9"},
		{"an IPv4-mapped address written in hexadecimal as IPv4", "::ffff:cb00:7109", "203.0.113.9"},
		{"an IPv4-mapped address written in full as IPv4", "0:0:0:0:0:ffff:203.0.113.9", "203.0.113.9"},
		{"an IPv4-mapped address in brackets with a port as IPv4", "[::ffff:203.0.113.9]:443", "203.0.113.9"},
		{"an IPv6 address already lowercase and compressed", "2001:db8::1", "2001:db8::1"},
		{"an uppercase IPv6 address written in full", "2001:DB8:0:0:0:0:0:1", "2001:db8::1"},
		{"an IPv6 address with leading zeros", "2001:0db8:0000:0000:0000:0000:0000:0001", "2001:db8::1"},
		{"an IPv6 address compressed elsewhere than its longest run of zeros", "2001:db8:0:0:1::1", "2001:db8::1:0:0:1"},
		{"an uppercase IPv6 address in brackets", "[2001:DB8::1]", "2001:db8::1"},
		{"an uppercase IPv6 address in brackets with a port", "[2001:DB8::1]:443", "2001:db8::1"},
		{"an uppercase IPv6 address with a zone", "FE80::1%eth0", "fe80::1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			clientIP := trustedProxies.ClientIP(tcpPeer, forwardedForLines(test.entry))
			assert.Equal(t, test.wantWritten, clientIP.String())
			assert.Equal(t, test.wantWritten, net.IP(clientIP.AsSlice()).String(), "as a TCP peer's address is written")
		})
	}
}

func TestTheWalkHasNoCapOnTheNumberOfEntries(t *testing.T) {
	t.Parallel()

	trustedProxies, err := Parse([]string{"10.0.0.0/8"})
	require.NoError(t, err)
	const trustedEntryCount = 5000
	everyEntryTrusted := "10.9.9.9" + strings.Repeat(", 10.0.0.6", trustedEntryCount)

	tcpPeer := netip.MustParseAddr("10.0.0.5")
	assert.Equal(t, netip.MustParseAddr("10.9.9.9"), trustedProxies.ClientIP(tcpPeer, forwardedForLines(everyEntryTrusted)))
	assert.Equal(t, netip.MustParseAddr("203.0.113.9"), trustedProxies.ClientIP(tcpPeer, forwardedForLines("203.0.113.9, "+everyEntryTrusted)))
}

func TestTheWalkReadsItsLinesWithoutAllocating(t *testing.T) {
	trustedProxies, err := Parse([]string{"10.0.0.0/8"})
	require.NoError(t, err)
	tcpPeer := netip.MustParseAddr("10.0.0.5")
	lines := forwardedForLines("198.51.100.7, 203.0.113.9", "10.0.0.6, 10.0.0.7")

	allocations := testing.AllocsPerRun(100, func() { trustedProxies.ClientIP(tcpPeer, lines) })
	assert.Zero(t, allocations)
}

func TestEveryEntryFormIsReadWithoutAllocating(t *testing.T) {
	trustedProxies, err := Parse([]string{"10.0.0.0/8", "fd00::/8"})
	require.NoError(t, err)
	tcpPeer := netip.MustParseAddr("10.0.0.5")
	lines := forwardedForLines("198.51.100.7, [2001:DB8::1%eth0]:443, 10.0.0.6:8443", "[fd00::7]:443, [fd00::8], fd00::9%eth0, ::ffff:10.0.0.7")

	var clientIP netip.Addr
	allocations := testing.AllocsPerRun(100, func() { clientIP = trustedProxies.ClientIP(tcpPeer, lines) })
	assert.Zero(t, allocations)
	assert.Equal(t, "2001:db8::1", clientIP.String(), "the walk reached past every trusted form")
}
