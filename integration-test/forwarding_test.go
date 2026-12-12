package integration

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

const publicHostname = "app.example.com:8443"

// TestForwardingHeadersWithTLSAtTheEdge: divisor terminates the client's TLS itself, so the Backend learns the
// scheme and hostname from divisor alone.
func TestForwardingHeadersWithTLSAtTheEdge(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:     "forwarding-tls",
		TLS:      true,
		Backends: []BackendSpec{{ID: "a"}},
	})

	t.Run("ThePublicHostnameReachesTheBackend", func(t *testing.T) {
		echo := s.MustEcho(t, http.MethodGet, "/public-hostname", nil, http.Header{"Host": {publicHostname}}).Echo
		if echo.Host != publicHostname {
			t.Errorf("Host at the Backend is %q, want the client's %q", echo.Host, publicHostname)
		}
		assertOneLine(t, echo, "X-Forwarded-Host", publicHostname)
		assertOneLine(t, echo, "X-Forwarded-Proto", "https")
	})

	t.Run("ClientSentForwardingHeadersNeverReachTheBackend", func(t *testing.T) {
		echo := s.MustEcho(t, http.MethodGet, "/spoofed", nil, http.Header{
			"Host":              {publicHostname},
			"X-Forwarded-Host":  {"evil.example", "evil.example"},
			"X-Forwarded-Proto": {"http", "http"},
			"X-Forwarded-Port":  {"80"},
			"Forwarded":         {"for=192.0.2.60;proto=http;host=evil.example"},
		}).Echo
		assertOneLine(t, echo, "X-Forwarded-Host", publicHostname)
		assertOneLine(t, echo, "X-Forwarded-Proto", "https")
		for _, name := range []string{"X-Forwarded-Port", "Forwarded"} {
			if values := echo.Headers[name]; len(values) > 0 {
				t.Errorf("the client's %s reached the Backend: %q", name, values)
			}
		}
	})
}

// TestForwardingHeadersBehindATrustedProxy: the test client stands in for a proxy that terminated TLS, its address
// inside the Scenario network listed in server.trusted_proxies.
func TestForwardingHeadersBehindATrustedProxy(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:                    "forwarding-trusted",
		Backends:                []BackendSpec{{ID: "a"}},
		TrustTheScenarioNetwork: true,
	})
	requireThePeerDivisorSeesInTheScenarioNetwork(t, s)

	t.Run("TheTrustedProxysForwardingHeadersReachTheBackend", func(t *testing.T) {
		echo := s.MustEcho(t, http.MethodGet, "/trusted", nil, http.Header{
			"Host":              {"divisor.internal"},
			"X-Forwarded-Proto": {"https"},
			"X-Forwarded-Host":  {publicHostname},
			"X-Forwarded-Port":  {"8443"},
			"Forwarded":         {"for=192.0.2.60;proto=https;host=" + publicHostname},
		}).Echo
		assertOneLine(t, echo, "X-Forwarded-Proto", "https")
		assertOneLine(t, echo, "X-Forwarded-Host", publicHostname)
		assertOneLine(t, echo, "X-Forwarded-Port", "8443")
		assertOneLine(t, echo, "Forwarded", "for=192.0.2.60;proto=https;host="+publicHostname)
	})

	t.Run("AMissingXForwardedProtoIsDivisorsHttp", func(t *testing.T) {
		echo := s.MustEcho(t, http.MethodGet, "/trusted-without-proto", nil, http.Header{
			"Host":             {"divisor.internal"},
			"X-Forwarded-Host": {publicHostname},
		}).Echo
		assertOneLine(t, echo, "X-Forwarded-Proto", "http")
		assertOneLine(t, echo, "X-Forwarded-Host", publicHostname)
	})
}

// TestHostHeaderBackendSendsTheBackendAddress: server.host_header: backend
// gives a Backend that routes by its own address the Host it got in 1.0.
func TestHostHeaderBackendSendsTheBackendAddress(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:       "host-header-backend",
		Backends:   []BackendSpec{{ID: "a"}},
		HostHeader: "backend",
	})

	echo := s.MustEcho(t, http.MethodGet, "/backend-address", nil, http.Header{"Host": {publicHostname}}).Echo
	if backendAddress := s.Backend("a").Name + ":" + containerPort; echo.Host != backendAddress {
		t.Errorf("Host at the Backend is %q, want its own address %q", echo.Host, backendAddress)
	}
	assertOneLine(t, echo, "X-Forwarded-Host", publicHostname)
}

func assertOneLine(t *testing.T, echo *EchoResp, name, want string) {
	t.Helper()
	if values := echo.Headers[http.CanonicalHeaderKey(name)]; len(values) != 1 || values[0] != want {
		t.Errorf("%s at the Backend is %q, want the one line %q", name, values, want)
	}
}

// requireThePeerDivisorSeesInTheScenarioNetwork stops the test on a Docker setup whose published ports hand divisor
// a peer outside the Scenario network: trusting the network would then trust nobody. It returns that peer.
func requireThePeerDivisorSeesInTheScenarioNetwork(t *testing.T, s *Scenario) netip.Addr {
	t.Helper()
	hops := strings.Split(s.Get(t, "/peer").Echo.Header("X-Forwarded-For"), ", ")
	peer, err := netip.ParseAddr(hops[len(hops)-1])
	if err != nil {
		t.Fatalf("the peer divisor appended to X-Forwarded-For is not an address: %v", err)
	}
	subnets := scenarioNetworkSubnets(t, s)
	for _, subnet := range subnets {
		if netip.MustParsePrefix(subnet).Contains(peer.Unmap()) {
			return peer
		}
	}
	t.Fatalf("divisor sees the test client as %s, outside the Scenario network %v", peer, subnets)
	return netip.Addr{}
}
