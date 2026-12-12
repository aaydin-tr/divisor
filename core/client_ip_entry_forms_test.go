package core

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheClientIPIsTheBareAddressInOneSpellingHoweverATrustedProxyWroteItsEntries(t *testing.T) {
	tests := []struct {
		name, chainAsTheProxyWroteIt, wantClientIP string
	}{
		{"an IPv4 entry with a port", "203.0.113.9:5678", "203.0.113.9"},
		{"a Trusted proxy's entry with a port is passed over", "198.51.100.7:5678, 127.0.0.2:8443, [::1]:443", "198.51.100.7"},
		{"a bracketed IPv6 entry", "[2001:db8::1]", "2001:db8::1"},
		{"a bracketed IPv6 entry with a port", "[2001:db8::2]:443", "2001:db8::2"},
		{"an IPv6 entry with a zone", "fe80::1%eth0", "fe80::1"},
		{"an IPv4-mapped entry", "::ffff:203.0.113.10", "203.0.113.10"},
		{"an uppercase IPv6 entry written in full", "2001:DB8:0:0:0:0:0:3", "2001:db8::3"},
		{"a hostname with a port stops the walk at the entry to its right", "203.0.113.9, lb.internal:443, 127.0.0.2:8443", "127.0.0.2"},
	}
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		divisorFrontend, backend, accessLog := startDivisorRecordingTheClientIP(t, streaming, trustingTheLoopbackClient, startFrontend)

		for _, test := range tests {
			require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, test.chainAsTheProxyWroteIt), test.name)
		}

		served := backend.servedRequests()
		clientIPs := loggedClientIPs(accessLog)
		require.Len(t, served, len(tests))
		require.Len(t, clientIPs, len(tests))
		for request, test := range tests {
			assert.Equal(t, test.wantClientIP, clientIPs[request], "%s: the Access log's client_ip", test.name)
			assert.Equal(t, test.wantClientIP, served[request].clientAddress, "%s: $remote_addr", test.name)
			assert.Equal(t, test.wantClientIP, served[request].remoteIPAtOnRequest, "%s: a Middleware's ctx.RemoteIP()", test.name)
			assert.Equal(t, []string{test.chainAsTheProxyWroteIt + ", " + loopbackClient}, served[request].forwardedFor,
				"%s: the chain reaches the Backend as the proxy wrote it", test.name)
		}
	})
}

func TestIPHashSendsAClientToOneBackendWhicheverSpellingOfItsAddressATrustedProxyWrote(t *testing.T) {
	clients := []struct {
		address              string
		spellingsAProxyWrote []string
	}{
		{"203.0.113.9", []string{"203.0.113.9", "203.0.113.9:5678", "::ffff:203.0.113.9", "::FFFF:CB00:7109", "[::ffff:203.0.113.9]:443"}},
		{"198.51.100.7", []string{"198.51.100.7", "198.51.100.7:80", "0:0:0:0:0:ffff:198.51.100.7", "[::ffff:c633:6407]"}},
		{"2001:db8::1", []string{"2001:db8::1", "2001:DB8:0:0:0:0:0:1", "[2001:db8::1]", "[2001:0db8::0001]:443", "2001:db8::1%eth0"}},
		{"fe80::2:1", []string{"fe80::2:1", "FE80:0:0:0:0:0:2:1", "[fe80::2:1%eth0]:8443", "fe80::0002:0001%1"}},
	}
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		balancer, backends := newIPHashBalancer(t, streaming, trustingTheLoopbackClient)
		divisorFrontend := startFrontend(t, balancer)

		for _, client := range clients {
			for _, spelling := range client.spellingsAProxyWrote {
				require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, spelling))
			}
		}

		servedBy := backendsServingEachChainClient(backends)
		for _, client := range clients {
			backendOfADirectClient := pickedAddress(balancer, client.address)
			for _, spelling := range client.spellingsAProxyWrote {
				assert.Equal(t, []string{backendOfADirectClient}, servedBy[spelling],
					"%s written as %s reaches the Backend a direct client with that address reaches", client.address, spelling)
			}
		}
	})
}
