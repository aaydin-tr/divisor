package trustedproxy

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContainsAnswersWhetherAPeerIsATrustedProxy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		entries   []string
		peer      string
		isTrusted bool
	}{
		{"an IPv4 peer inside an IPv4 CIDR", []string{"10.0.0.0/8"}, "10.20.30.40", true},
		{"an IPv4 peer just outside an IPv4 CIDR", []string{"10.0.0.0/8"}, "11.0.0.0", false},
		{"an IPv4 peer just below an IPv4 CIDR", []string{"192.168.1.0/24"}, "192.168.0.255", false},
		{"an IPv4 peer equal to a bare IPv4 address", []string{"10.0.0.5"}, "10.0.0.5", true},
		{"an IPv4 peer next to a bare IPv4 address", []string{"10.0.0.5"}, "10.0.0.6", false},
		{"an IPv6 peer inside an IPv6 CIDR", []string{"fd00::/8"}, "fd12:3456::1", true},
		{"an IPv6 peer just outside an IPv6 CIDR", []string{"fd00::/8"}, "fe00::", false},
		{"an IPv6 peer equal to a bare IPv6 address", []string{"::1"}, "::1", true},
		{"an IPv6 peer next to a bare IPv6 address", []string{"::1"}, "::2", false},
		{"an IPv4-mapped IPv6 peer inside an IPv4 CIDR", []string{"10.0.0.0/8"}, "::ffff:10.0.0.5", true},
		{"an IPv4-mapped IPv6 peer equal to a bare IPv4 address", []string{"10.0.0.5"}, "::ffff:10.0.0.5", true},
		{"an IPv4-mapped IPv6 peer outside an IPv4 CIDR", []string{"10.0.0.0/8"}, "::ffff:11.0.0.5", false},
		{"an IPv4 peer inside an IPv4-mapped IPv6 CIDR", []string{"::ffff:10.0.0.0/104"}, "10.0.0.5", true},
		{"an IPv4 peer equal to a bare IPv4-mapped IPv6 address", []string{"::ffff:10.0.0.5"}, "10.0.0.5", true},
		{"an IPv4 peer against IPv6 entries only", []string{"::/0"}, "10.0.0.5", false},
		{"an IPv6 peer against IPv4 entries only", []string{"0.0.0.0/0"}, "fd00::1", false},
		{"a peer matching the second of several entries", []string{"10.0.0.0/8", "fd00::/8", "192.168.1.1"}, "192.168.1.1", true},
		{"a CIDR written with host bits set", []string{"10.1.2.3/8"}, "10.200.0.1", true},
		{"a peer and an empty list", nil, "10.0.0.5", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			trustedProxies, err := Parse(test.entries)
			require.NoError(t, err)
			assert.Equal(t, test.isTrusted, trustedProxies.Contains(netip.MustParseAddr(test.peer)))
		})
	}
}

func TestAnEmptyListTrustsNoPeerWhateverItsAddress(t *testing.T) {
	t.Parallel()

	var trustedProxies List
	assert.True(t, trustedProxies.IsEmpty())
	assert.False(t, trustedProxies.Contains(netip.Addr{}))
	assert.False(t, trustedProxies.Contains(netip.MustParseAddr("127.0.0.1")))
}

func TestAnInvalidPeerIsNeverATrustedProxy(t *testing.T) {
	t.Parallel()

	trustedProxies, err := Parse([]string{"0.0.0.0/0", "::/0"})
	require.NoError(t, err)
	assert.False(t, trustedProxies.Contains(netip.Addr{}))
}

func TestAnIPv4MappedEntryWiderThanTheMappedRangeFailsNamingItsIndex(t *testing.T) {
	t.Parallel()

	// ::ffff:0:0/80 would mask to ::/80: it matches ::1 and no IPv4 peer.
	_, err := Parse([]string{"10.0.0.0/8", "::ffff:0:0/80"})
	assert.ErrorIs(t, err, ErrIPv4MappedEntryWiderThanTheMappedRange)
	assert.ErrorContains(t, err, "entry at index 1")
	assert.ErrorContains(t, err, `"::ffff:0:0/80"`)

	_, err = Parse([]string{"::ffff:0:0/96", "::ffff:10.0.0.0/104"})
	assert.NoError(t, err, "the whole mapped range and narrower stay valid")
}

func TestAnEntryThatIsNotACIDROrAnAddressFailsNamingItsIndex(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		entry string
	}{
		{"an empty entry", ""},
		{"a hostname", "lb.internal"},
		{"an IPv4 octet out of range", "10.0.0.300"},
		{"an IPv4 address missing an octet", "10.0.0"},
		{"an IPv4 prefix length above 32", "10.0.0.0/33"},
		{"an IPv6 prefix length above 128", "fd00::/129"},
		{"a negative prefix length", "10.0.0.0/-1"},
		{"a prefix length without an address", "/8"},
		{"an address with an empty prefix length", "10.0.0.0/"},
		{"a malformed IPv6 address", "fd00:::1"},
		{"a bracketed IPv6 address", "[::1]"},
		{"an address with a port", "10.0.0.5:8080"},
		{"an IPv6 address with a zone", "fe80::1%eth0"},
		{"surrounding whitespace", " 10.0.0.5"},
		{"an IPv4 range written as a range", "10.0.0.1-10.0.0.9"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]string{"10.0.0.0/8", test.entry})
			assert.ErrorIs(t, err, ErrInvalidEntry)
			assert.ErrorContains(t, err, "entry at index 1")
			assert.ErrorContains(t, err, `"`+test.entry+`"`)
		})
	}
}
