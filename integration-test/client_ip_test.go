package integration

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

const (
	clientsBehindTheTrustedProxy = 24
	requestsPerClient            = 3

	chainClientPathPrefix = "/chain-client/"
	withoutAChainPath     = "/without-a-chain"
)

// TestIPHashBehindATrustedProxyBalancesByTheClientIP: the test client stands in for a proxy inside the Scenario
// network, listed in server.trusted_proxies, so the X-Forwarded-For it sends is the whole chain divisor reads.
func TestIPHashBehindATrustedProxyBalancesByTheClientIP(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:                    "ih-trusted",
		Type:                    "ip-hash",
		Backends:                []BackendSpec{{ID: "a"}, {ID: "b"}, {ID: "c"}},
		TrustTheScenarioNetwork: true,
		AccessLog:               true,
	})
	trustedProxy := requireThePeerDivisorSeesInTheScenarioNetwork(t, s).String()

	clients := make([]string, clientsBehindTheTrustedProxy)
	for i := range clients {
		clients[i] = fmt.Sprintf("203.0.113.%d", i+1)
	}

	// Rounds interleave the clients: no client's requests follow one another.
	echoesOf := map[string][]*EchoResp{}
	for range requestsPerClient {
		for _, client := range clients {
			echo := s.MustEcho(t, http.MethodGet, chainClientPathPrefix+client, nil, http.Header{"X-Forwarded-For": {client}}).Echo
			echoesOf[client] = append(echoesOf[client], echo)
		}
	}

	t.Run("EachClientStaysOnOneEchoBackendAndTheClientsSpreadOverAllOfThem", func(t *testing.T) {
		clientsServedBy := map[string]int{}
		for _, client := range clients {
			first := echoesOf[client][0].Backend
			clientsServedBy[first]++
			for _, echo := range echoesOf[client][1:] {
				if echo.Backend != first {
					t.Errorf("client %s was served by %s and by %s, want one Echo backend", client, first, echo.Backend)
				}
			}
		}
		if len(clientsServedBy) != len(s.Backends) {
			t.Errorf("%d clients were served by %v, want every one of the %d Echo backends to serve some",
				len(clients), clientsServedBy, len(s.Backends))
		}
	})

	t.Run("TheEchoBackendReceivesTheClientFollowedByTheAddressDivisorSaw", func(t *testing.T) {
		for _, client := range clients {
			for _, echo := range echoesOf[client] {
				assertOneLine(t, echo, "X-Forwarded-For", client+", "+trustedProxy)
			}
		}
	})

	t.Run("TheAccessLogNamesTheClientAndTheTrustedProxy", func(t *testing.T) {
		linesByPath := accessLogLinesOfEveryRequest(t, s, chainClientPathPrefix, len(clients)*requestsPerClient)
		var wrong []string
		for _, client := range clients {
			lines := linesByPath[chainClientPathPrefix+client]
			if len(lines) != requestsPerClient {
				wrong = append(wrong, fmt.Sprintf("client %s has %d lines, want %d", client, len(lines), requestsPerClient))
			}
			for _, line := range lines {
				if line["client_ip"] != client || line["trusted_proxy"] != trustedProxy {
					wrong = append(wrong, fmt.Sprintf("client %s behind %s is logged with client_ip %v and trusted_proxy %v",
						client, trustedProxy, line["client_ip"], line["trusted_proxy"]))
				}
			}
		}
		if len(wrong) > 0 {
			t.Errorf("%d Access log mismatches; first ones: %v", len(wrong), wrong[:min(5, len(wrong))])
		}
	})

	t.Run("WithoutXForwardedForTheClientIPIsTheTrustedProxy", func(t *testing.T) {
		s.Get(t, withoutAChainPath)
		line := accessLogLinesOfEveryRequest(t, s, withoutAChainPath, 1)[withoutAChainPath][0]
		if line["client_ip"] != trustedProxy || line["trusted_proxy"] != trustedProxy {
			t.Errorf("a request without X-Forwarded-For from %s is logged with client_ip %v and trusted_proxy %v, want both %s",
				trustedProxy, line["client_ip"], line["trusted_proxy"], trustedProxy)
		}
	})
}

// accessLogLinesOfEveryRequest waits for the lines: docker delivers divisor's stdout with a lag.
func accessLogLinesOfEveryRequest(t *testing.T, s *Scenario, pathPrefix string, requestCount int) map[string][]map[string]any {
	t.Helper()
	var linesByPath map[string][]map[string]any
	eventually(t, 10*time.Second, "the Access log lines arrive on stdout", func() error {
		linesByPath = accessLogLinesByPath(t, s, pathPrefix)
		lineCount := 0
		for _, lines := range linesByPath {
			lineCount += len(lines)
		}
		if lineCount != requestCount {
			return fmt.Errorf("got %d Access log lines under %s, want %d", lineCount, pathPrefix, requestCount)
		}
		return nil
	})
	return linesByPath
}
