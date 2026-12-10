// Package lookup is the real Lookup of a Resolved entry's hostname (ADR 0015).
package lookup

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
)

// Timeout bounds a Lookup's queries together.
const Timeout = 5 * time.Second

// Resolver is the part of *net.Resolver a Lookup asks.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// NewSystemLookup asks the system resolver.
func NewSystemLookup() types.Lookup {
	return New(net.DefaultResolver)
}

// New asks for the IPv4 addresses, and for the IPv6 ones only when the name has no IPv4 address. The two are
// separate queries: one combined query answers IPv6 alone, with no error, when the IPv4 query times out.
func New(resolver Resolver) types.Lookup {
	return func(hostname string) types.LookupOutcome {
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()

		for _, addressFamily := range []string{"ip4", "ip6"} {
			addresses, err := resolver.LookupNetIP(ctx, addressFamily, hostname)
			if err != nil && !isNotFound(err) {
				return types.LookupOutcome{Err: err}
			}
			if len(addresses) > 0 {
				return types.LookupOutcome{Addresses: unmapped(addresses)}
			}
		}
		return types.LookupOutcome{}
	}
}

// isNotFound is a name that does not exist or has no record of the family: Go reports both alike.
func isNotFound(err error) bool {
	var dnsError *net.DNSError
	return errors.As(err, &dnsError) && dnsError.IsNotFound
}

// Failure is what Lookups that failed alike share. Go's resolver writes the query's source port into a DNS error's
// text, so that text changes on every Lookup.
type Failure struct {
	name, server                       string
	isTimeout, isTemporary, isNotFound bool
	errorText                          string
}

func FailureOf(lookupError error) Failure {
	var dnsError *net.DNSError
	if !errors.As(lookupError, &dnsError) {
		return Failure{errorText: lookupError.Error()}
	}
	return Failure{
		name:        dnsError.Name,
		server:      dnsError.Server,
		isTimeout:   dnsError.IsTimeout,
		isTemporary: dnsError.IsTemporary,
		isNotFound:  dnsError.IsNotFound,
		errorText:   afterTheLastSeparator(dnsError.Err),
	}
}

// afterTheLastSeparator drops a socket error's operation and addresses: "read udp 10.0.0.2:41000->10.0.0.53:53: i/o
// timeout" is "i/o timeout".
func afterTheLastSeparator(errorText string) string {
	if separator := strings.LastIndex(errorText, ": "); separator >= 0 {
		return errorText[separator+len(": "):]
	}
	return errorText
}

// unmapped turns an IPv4 address the resolver reported in its IPv6 form back into IPv4.
func unmapped(addresses []netip.Addr) []netip.Addr {
	for i, address := range addresses {
		addresses[i] = address.Unmap()
	}
	return addresses
}
