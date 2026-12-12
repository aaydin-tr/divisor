package lookup

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubAnswer is what the stub resolver answers for one address family, after delay.
type stubAnswer struct {
	addresses []netip.Addr
	err       error
	delay     time.Duration
}

// stubResolver answers each family as told and records which families were asked, honoring ctx as net.Resolver does.
type stubResolver struct {
	answers       map[string]stubAnswer
	askedFamilies []string
}

func (s *stubResolver) LookupNetIP(ctx context.Context, network, _ string) ([]netip.Addr, error) {
	s.askedFamilies = append(s.askedFamilies, network)
	answer := s.answers[network]
	select {
	case <-time.After(answer.delay):
		return answer.addresses, answer.err
	case <-ctx.Done():
		return nil, &net.DNSError{Err: ctx.Err().Error(), UnwrapErr: ctx.Err(), IsTimeout: true}
	}
}

var (
	notFound     = &net.DNSError{Err: "no such host", Name: "app", IsNotFound: true}
	serverFailed = &net.DNSError{Err: "server misbehaving", Name: "app", IsTemporary: true}
	ipv4Answer   = []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("10.0.0.1")}
	ipv6Answer   = []netip.Addr{netip.MustParseAddr("fd00::1")}
)

func TestLookupTakesOneAddressFamily(t *testing.T) {
	for _, test := range []struct {
		name                  string
		ipv4, ipv6            stubAnswer
		expectedAddresses     []netip.Addr
		expectedFailure       bool
		expectedAskedFamilies []string
	}{
		{
			name:                  "IPv4 found: IPv6 is not asked",
			ipv4:                  stubAnswer{addresses: ipv4Answer},
			ipv6:                  stubAnswer{addresses: ipv6Answer},
			expectedAddresses:     ipv4Answer,
			expectedAskedFamilies: []string{"ip4"},
		},
		{
			name:                  "IPv4 not found, IPv6 found",
			ipv4:                  stubAnswer{err: notFound},
			ipv6:                  stubAnswer{addresses: ipv6Answer},
			expectedAddresses:     ipv6Answer,
			expectedAskedFamilies: []string{"ip4", "ip6"},
		},
		{
			name:                  "both not found: no address, not a failure",
			ipv4:                  stubAnswer{err: notFound},
			ipv6:                  stubAnswer{err: notFound},
			expectedAskedFamilies: []string{"ip4", "ip6"},
		},
		{
			name:                  "IPv4 failed while IPv6 would answer: failed, IPv6 not used",
			ipv4:                  stubAnswer{err: serverFailed},
			ipv6:                  stubAnswer{addresses: ipv6Answer},
			expectedFailure:       true,
			expectedAskedFamilies: []string{"ip4"},
		},
		{
			name:                  "IPv4 not found, IPv6 failed",
			ipv4:                  stubAnswer{err: notFound},
			ipv6:                  stubAnswer{err: serverFailed},
			expectedFailure:       true,
			expectedAskedFamilies: []string{"ip4", "ip6"},
		},
		{
			name:                  "IPv4 slower than the Lookup timeout: failed",
			ipv4:                  stubAnswer{addresses: ipv4Answer, delay: Timeout + time.Second},
			expectedFailure:       true,
			expectedAskedFamilies: []string{"ip4"},
		},
		{
			name:                  "IPv4 then IPv6 slower than the Lookup timeout together: failed",
			ipv4:                  stubAnswer{err: notFound, delay: 3 * time.Second},
			ipv6:                  stubAnswer{addresses: ipv6Answer, delay: 3 * time.Second},
			expectedFailure:       true,
			expectedAskedFamilies: []string{"ip4", "ip6"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resolver := &stubResolver{answers: map[string]stubAnswer{"ip4": test.ipv4, "ip6": test.ipv6}}

				outcome := New(resolver)("app")

				assert.Equal(t, test.expectedAskedFamilies, resolver.askedFamilies)
				if test.expectedFailure {
					assert.Error(t, outcome.Err)
					assert.Empty(t, outcome.Addresses)
					return
				}
				assert.NoError(t, outcome.Err)
				assert.Equal(t, test.expectedAddresses, outcome.Addresses)
			})
		})
	}
}

func TestLookupFailsWithTheResolversError(t *testing.T) {
	resolver := &stubResolver{answers: map[string]stubAnswer{"ip4": {err: serverFailed}}}

	outcome := New(resolver)("app")

	assert.ErrorIs(t, outcome.Err, serverFailed)
}

func TestLookupReportsIPv4AddressesAsIPv4(t *testing.T) {
	mapped := netip.AddrFrom16(netip.MustParseAddr("10.0.0.1").As16())
	resolver := &stubResolver{answers: map[string]stubAnswer{"ip4": {addresses: []netip.Addr{mapped}}}}

	outcome := New(resolver)("app")

	require.NoError(t, outcome.Err)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.1")}, outcome.Addresses)
}

func TestLookupWithTheSystemResolverTakesLocalhostsIPv4AddressOnly(t *testing.T) {
	outcome := NewSystemLookup()("localhost")

	require.NoError(t, outcome.Err)
	require.NotEmpty(t, outcome.Addresses)
	for _, address := range outcome.Addresses {
		assert.True(t, address.Is4(), "no IPv6 address beside an IPv4 one, got %v", outcome.Addresses)
	}
}
