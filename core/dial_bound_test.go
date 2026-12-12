package core

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// blackHoledAddress is never dialed: blackHolingAt gives its Backend a dial that never connects.
const blackHoledAddress = "192.0.2.1:80"

// blackHoledDial is a TCP dial to an address that drops every packet: like fasthttp's TCPDialer, it gives up when the
// timeout it is passed runs out.
func blackHoledDial(_ string, timeout time.Duration) (net.Conn, error) {
	time.Sleep(timeout)
	return nil, fasthttp.ErrDialTimeout
}

// blackHolingAt makes every dial to the Backend at address black-holed.
func blackHolingAt(address string) proxy.ProxyFunc {
	return func(backend *config.Backend, dialedAddress string, customHeaders map[string]string) proxy.IProxyClient {
		if backend.Url == address {
			return proxy.NewProxyClientDialing(backend, dialedAddress, customHeaders, blackHoledDial)
		}
		return proxy.NewProxyClient(backend, dialedAddress, customHeaders)
	}
}

func failuresAt(balancer LoadBalancer, backendIndex int) types.BackendFailureCounts {
	return balancer.Metrics().Backends[backendIndex].Failures
}

func TestADialCutShortByTheProxyTimeoutBudgetAnswers504(t *testing.T) {
	const proxyTimeout = 300 * time.Millisecond
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		t.Parallel()
		answering := newRecordingBackend(t)
		cfg := withProxyTimeout(streamingBalancerConfig(streaming, alwaysAlive, refusedAddress(t), blackHoledAddress, answering.address()), proxyTimeout)
		balancer := NewBalancer(cfg, nil, blackHolingAt(blackHoledAddress))
		t.Cleanup(func() { _ = balancer.Shutdown() })
		divisorFrontend := startFrontend(t, balancer)

		const refusedIndex, blackHoledIndex, answeringIndex = 0, 1, 2
		firstAttemptsCut, retriesCut := 0, 0
		for request := 0; firstAttemptsCut == 0 || retriesCut == 0; request++ {
			require.Less(t, request, 30, "round-robin sends a first Attempt and a Retry to the black-holed Backend")
			refusedBefore, blackHoledBefore, answeringBefore := requestCountOf(balancer, refusedIndex), requestCountOf(balancer, blackHoledIndex), requestCountOf(balancer, answeringIndex)
			startedAt := time.Now()
			status := postStatus(t, divisorFrontend, "/")
			elapsed := time.Since(startedAt)

			if requestCountOf(balancer, blackHoledIndex) == blackHoledBefore {
				assert.Equal(t, http.StatusOK, status)
				continue
			}
			assert.Equal(t, http.StatusGatewayTimeout, status)
			assert.Less(t, elapsed, proxyTimeout+time.Second, "the dial ended with the budget, not after its own 3s")
			assert.Equal(t, answeringBefore, requestCountOf(balancer, answeringIndex), "no other Backend saw the request")
			if requestCountOf(balancer, refusedIndex) > refusedBefore {
				retriesCut++
			} else {
				firstAttemptsCut++
			}
		}

		assert.Equal(t, types.BackendFailureCounts{types.ProxyTimeoutExpired: uint64(firstAttemptsCut + retriesCut)}, failuresAt(balancer, blackHoledIndex))
		assert.Len(t, answering.servedRequests(), int(requestCountOf(balancer, answeringIndex)))
	})
}

func TestADialThatTimesOutWithinTheBudgetIsAConnectionFailure(t *testing.T) {
	const proxyTimeout = 10 * time.Second
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		t.Parallel()

		t.Run("502 with no other Backend", func(t *testing.T) {
			t.Parallel()
			cfg := withProxyTimeout(streamingBalancerConfig(streaming, alwaysAlive, blackHoledAddress), proxyTimeout)
			balancer := NewBalancer(cfg, nil, blackHolingAt(blackHoledAddress))
			t.Cleanup(func() { _ = balancer.Shutdown() })
			divisorFrontend := startFrontend(t, balancer)

			startedAt := time.Now()
			assert.Equal(t, http.StatusBadGateway, postStatus(t, divisorFrontend, "/"))
			assert.GreaterOrEqual(t, time.Since(startedAt), fasthttp.DefaultDialTimeout, "the dial ran to its own timeout")
			assert.Equal(t, types.BackendFailureCounts{types.ConnectionFailure: 1}, failuresOf(balancer))
		})

		t.Run("Retried at another Alive Backend", func(t *testing.T) {
			t.Parallel()
			answering := newRecordingBackend(t)
			cfg := withProxyTimeout(streamingBalancerConfig(streaming, alwaysAlive, blackHoledAddress, answering.address()), proxyTimeout)
			balancer := NewBalancer(cfg, nil, blackHolingAt(blackHoledAddress))
			t.Cleanup(func() { _ = balancer.Shutdown() })
			divisorFrontend := startFrontend(t, balancer)

			requestCount := 0
			for ; requestCountOf(balancer, 0) == 0; requestCount++ {
				require.Less(t, requestCount, 4, "round-robin takes turns")
				assert.Equal(t, http.StatusOK, postStatus(t, divisorFrontend, "/"))
			}
			assert.Len(t, answering.servedRequests(), requestCount)
			assert.Equal(t, types.BackendFailureCounts{types.ConnectionFailure: 1}, failuresOf(balancer))
		})
	})
}
