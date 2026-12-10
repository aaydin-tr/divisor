package core

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

var errConnectionRefused = &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

// dialingThenRefusedAt has the Backend at address accept the dials beforeRefusal allows, then refuse the rest, as a
// Backend that stops right after it took a request. beforeRefusal runs before every dial, counted from 1.
func dialingThenRefusedAt(address string, beforeRefusal func(dial int64) (allowed bool)) proxy.ProxyFunc {
	return func(backend *config.Backend, dialedAddress string, customHeaders map[string]string) proxy.IProxyClient {
		if backend.Url != address {
			return proxy.NewProxyClient(backend, dialedAddress, customHeaders)
		}
		var dials atomic.Int64
		return proxy.NewProxyClientDialing(backend, dialedAddress, customHeaders, func(addr string, timeout time.Duration) (net.Conn, error) {
			if !beforeRefusal(dials.Add(1)) {
				return nil, errConnectionRefused
			}
			return fasthttp.DialTimeout(addr, timeout)
		})
	}
}

func onlyTheFirstDial(dial int64) bool { return dial == 1 }

func requestStatus(t *testing.T, divisorFrontend frontend, method, path string) int {
	t.Helper()
	var body io.Reader
	if method != http.MethodGet {
		body = strings.NewReader("place the order")
	}
	request, err := http.NewRequest(method, divisorFrontend.url+path, body)
	require.NoError(t, err)
	res, err := divisorFrontend.client.Do(request)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode
}

// A Repeat follows a send that reached a connection: when the Repeat cannot connect, the first send's bytes may
// still have reached the Backend (ADR 0011).
func TestARequestThatReachedABackendIsNotRetriedWhenItsRepeatCannotConnect(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
				stopping, answering := newPooledConnectionsBackend(t), newRecordingBackend(t)
				cfg := streamingBalancerConfig(streaming, alwaysAlive, stopping.address(), answering.address())
				balancer := NewBalancer(cfg, nil, dialingThenRefusedAt(stopping.address(), onlyTheFirstDial))
				t.Cleanup(func() { _ = balancer.Shutdown() })
				divisorFrontend := startFrontend(t, balancer)

				const stoppingIndex = 0
				for request := 0; requestCountOf(balancer, stoppingIndex) == 0; request++ {
					require.Less(t, request, 4, "round-robin sends a request to the stopping Backend")
					answeredBefore := len(answering.servedRequests())
					status := requestStatus(t, divisorFrontend, method, closingConnectionPath)
					if requestCountOf(balancer, stoppingIndex) == 0 {
						require.Equal(t, http.StatusOK, status)
						continue
					}
					assert.Equal(t, http.StatusBadGateway, status)
					assert.Len(t, answering.servedRequests(), answeredBefore, "no other Backend saw the request")
				}

				assert.Equal(t, int64(1), stopping.closedConnections.Load(), "the request reached the stopping Backend once")
				assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1}, failuresAt(balancer, stoppingIndex),
					"an Attempt that reached a connection is no Connection failure")
			})
		})
	}
}

func TestAnAttemptWhoseRepeatCannotConnectClosesTheBackendsIdleConnections(t *testing.T) {
	stopping := newPooledConnectionsBackend(t)
	var heldRequest sync.WaitGroup
	defer heldRequest.Wait()
	defer stopping.releaseInFlight()
	// Dial 1 serves the held request, 2 the request whose connection is closed; its Repeat's dial (3) returns
	// the held request's connection to the pool before it is refused.
	refuseTheRepeat := func(dial int64) bool {
		if dial != 3 {
			return true
		}
		stopping.releaseInFlight()
		heldRequest.Wait()
		return false
	}
	cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, stopping.address()), time.Second)
	balancer := NewBalancer(cfg, nil, dialingThenRefusedAt(stopping.address(), refuseTheRepeat))
	defer balancer.Shutdown() //nolint:errcheck
	serve := balancer.Serve()

	heldRequest.Go(func() {
		ctx := mocks.RequestFrom("10.0.0.1")
		ctx.Request.SetRequestURI(inFlightPath)
		serve(ctx)
	})
	require.Eventually(t, func() bool { return stopping.inFlightRequests.Load() == 1 }, 5*time.Second, time.Millisecond)

	closed := mocks.RequestFrom("10.0.0.2")
	closed.Request.SetRequestURI(closingConnectionPath)
	serve(closed)
	require.Equal(t, fasthttp.StatusBadGateway, closed.Response.StatusCode())
	require.Equal(t, int64(2), stopping.acceptedConnections.Load())

	next := mocks.RequestFrom("10.0.0.3")
	serve(next)
	assert.Equal(t, fasthttp.StatusOK, next.Response.StatusCode())
	assert.Equal(t, int64(3), stopping.acceptedConnections.Load(), "the held request's idle connection was closed: the next one dialed")
}

// fasthttp's own Repeat rule stays: idempotent methods only, up to max_idemponent_call_attempts sends, and none for
// a request body streamed from the client.
func TestFasthttpRepeatsOnlyAnIdempotentRequestWithItsBodyInHandUpToMaxIdemponentCallAttempts(t *testing.T) {
	tests := []struct {
		name                      string
		method                    string
		maxIdemponentCallAttempts int
		wantSends                 int64
	}{
		{"GET with the default attempts", http.MethodGet, 0, fasthttp.DefaultMaxIdemponentCallAttempts},
		{"PUT with 2 attempts", http.MethodPut, 2, 2},
		{"POST", http.MethodPost, 0, 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			closing := newPooledConnectionsBackend(t)
			cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, closing.address()), time.Second)
			cfg.Backends[0].MaxIdemponentCallAttempts = test.maxIdemponentCallAttempts
			balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck

			ctx := mocks.RequestFrom("10.0.0.1")
			ctx.Request.Header.SetMethod(test.method)
			ctx.Request.SetRequestURI(closingConnectionPath)
			ctx.Request.SetBodyString("place the order")
			balancer.Serve()(ctx)

			assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode())
			assert.Equal(t, test.wantSends, closing.closedConnections.Load())
		})
	}

	t.Run("PUT streamed from an HTTP/2 client", func(t *testing.T) {
		closing := newPooledConnectionsBackend(t)
		balancer := newBalancerInFrontOf(t, closing, false, time.Second)
		divisorFrontend := startHTTP2Frontend(t, balancer)

		assert.Equal(t, http.StatusBadGateway, requestStatus(t, divisorFrontend, http.MethodPut, closingConnectionPath))
		assert.Equal(t, int64(1), closing.closedConnections.Load())
	})
}
