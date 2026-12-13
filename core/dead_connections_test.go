package core

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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

const warmedConnectionCount = 4

// largeBodySize outgrows the loopback socket buffers, so a Backend's reset meets divisor mid-write.
const largeBodySize = 8 << 20

// frontend is divisor's listener in front of a LoadBalancer, as a client reaches it.
type frontend struct {
	client *http.Client
	url    string
}

var listenerStacks = []struct {
	name          string
	startFrontend func(t *testing.T, balancer LoadBalancer) frontend
}{
	{"fasthttp", startFasthttpFrontend},
	{"net/http HTTP/2", startHTTP2Frontend},
}

func startFasthttpFrontend(t *testing.T, balancer LoadBalancer) frontend {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: proxy.NewFasthttpHandler(balancer, 0, false, &proxy.HandedOverClientConnections{}), MaxRequestBodySize: 2 * largeBodySize}
	go server.Serve(listener) //nolint:errcheck
	transport := &http.Transport{}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.ShutdownWithContext(ctx)
	})
	return frontend{client: &http.Client{Transport: transport}, url: "http://" + listener.Addr().String()}
}

func startHTTP2Frontend(t *testing.T, balancer LoadBalancer) frontend {
	t.Helper()
	server := httptest.NewUnstartedServer(proxy.NewNetHttpAdapter(balancer, 0))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return frontend{client: server.Client(), url: server.URL}
}

// onEveryListenerStackAndStreamingValue runs test on each listener stack, with server.streaming off and on.
func onEveryListenerStackAndStreamingValue(t *testing.T, test func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend)) {
	t.Helper()
	for _, stack := range listenerStacks {
		for _, streaming := range []bool{false, true} {
			name := stack.name
			if streaming {
				name += " with streaming"
			}
			t.Run(name, func(t *testing.T) { test(t, streaming, stack.startFrontend) })
		}
	}
}

// pooledConnectionsBackend lets a test hold requests to warm divisor's pooled connections to it, and counts the
// connections divisor opened.
type pooledConnectionsBackend struct {
	server                 *httptest.Server
	acceptedConnections    atomic.Int64
	closedConnections      atomic.Int64
	heldRequests           atomic.Int64
	releaseHeldRequests    chan struct{}
	releaseHeldRequestOnce sync.Once
	inFlightRequests       atomic.Int64
	releaseInFlightRequest chan struct{}
	releaseInFlightOnce    sync.Once
}

const (
	heldPath                = "/held"
	inFlightPath            = "/in-flight"
	closingConnectionPath   = "/close-connection"
	resettingConnectionPath = "/reset-connection"
	hangingPath             = "/hang"
)

func newPooledConnectionsBackend(t *testing.T) *pooledConnectionsBackend {
	t.Helper()
	backend := &pooledConnectionsBackend{releaseHeldRequests: make(chan struct{}), releaseInFlightRequest: make(chan struct{})}
	backend.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != resettingConnectionPath {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		switch r.URL.Path {
		case heldPath:
			backend.heldRequests.Add(1)
			waitFor(r, backend.releaseHeldRequests)
		case inFlightPath:
			backend.inFlightRequests.Add(1)
			waitFor(r, backend.releaseInFlightRequest)
		case closingConnectionPath:
			connection, _, _ := w.(http.Hijacker).Hijack() //nolint:forcetypeassert
			_ = connection.Close()
			backend.closedConnections.Add(1)
		case resettingConnectionPath:
			// Reset while divisor still writes the body: fasthttp reports a reset met on the response's first byte
			// as a closed connection, so only a write sees the reset itself.
			connection, _, _ := w.(http.Hijacker).Hijack() //nolint:forcetypeassert
			_ = connection.(*net.TCPConn).SetLinger(0)     //nolint:forcetypeassert
			_ = connection.Close()
		case hangingPath:
			waitFor(r, t.Context().Done())
		}
	}))
	backend.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			backend.acceptedConnections.Add(1)
		}
	}
	backend.server.Start()
	t.Cleanup(func() {
		backend.releaseHeld()
		backend.releaseInFlight()
		backend.server.Close()
	})
	return backend
}

func waitFor(r *http.Request, released <-chan struct{}) {
	select {
	case <-released:
	case <-r.Context().Done():
	}
}

func (b *pooledConnectionsBackend) address() string { return b.server.Listener.Addr().String() }

func (b *pooledConnectionsBackend) releaseHeld() {
	b.releaseHeldRequestOnce.Do(func() { close(b.releaseHeldRequests) })
}

func (b *pooledConnectionsBackend) releaseInFlight() {
	b.releaseInFlightOnce.Do(func() { close(b.releaseInFlightRequest) })
}

// warmPooledConnections leaves divisor holding count idle connections to the Backend: each of count concurrent
// requests holds its own until all have arrived.
func (b *pooledConnectionsBackend) warmPooledConnections(t *testing.T, serve func(*fasthttp.RequestCtx), count int) {
	t.Helper()
	var warmingRequests sync.WaitGroup
	for range count {
		warmingRequests.Go(func() {
			ctx := mocks.RequestFrom("10.0.0.1")
			ctx.Request.SetRequestURI(heldPath)
			serve(ctx)
		})
	}
	require.Eventually(t, func() bool { return b.heldRequests.Load() == int64(count) },
		5*time.Second, time.Millisecond, "every concurrent request holds its own Backend connection")
	b.releaseHeld()
	warmingRequests.Wait()
	require.Equal(t, int64(count), b.acceptedConnections.Load())
}

func newBalancerInFrontOf(t *testing.T, backend *pooledConnectionsBackend, streaming bool, proxyTimeout time.Duration) LoadBalancer {
	t.Helper()
	cfg := balancerConfig(config.RoundRobinType, alwaysAlive, backend.address())
	cfg.Backends[0].Streaming = streaming
	cfg.Backends[0].StreamIdleTimeout = time.Minute
	cfg.Backends[0].ProxyTimeout = proxyTimeout
	balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
	t.Cleanup(func() { _ = balancer.Shutdown() })
	return balancer
}

func postStatus(t *testing.T, divisorFrontend frontend, path string) int {
	t.Helper()
	return postBodyStatus(t, divisorFrontend, path, "place the order")
}

func postBodyStatus(t *testing.T, divisorFrontend frontend, path string, body string) int {
	t.Helper()
	res, err := divisorFrontend.client.Post(divisorFrontend.url+path, "text/plain", strings.NewReader(body))
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode
}

func failuresOf(balancer LoadBalancer) types.BackendFailureCounts {
	return balancer.Metrics().Backends[0].Failures
}

// A stopped Backend leaves divisor holding dead pooled connections; without closing them on the first failure,
// a POST failed on each in turn before any request dialed.
func TestAStoppedBackendFailsOnePOSTOnADeadConnectionThenConnectionFailures(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		backend := newPooledConnectionsBackend(t)
		balancer := newBalancerInFrontOf(t, backend, streaming, time.Second)
		backend.warmPooledConnections(t, balancer.Serve(), warmedConnectionCount)
		divisorFrontend := startFrontend(t, balancer)
		backend.server.Close()

		const postCount = warmedConnectionCount + 2
		for range postCount {
			assert.Equal(t, http.StatusBadGateway, postStatus(t, divisorFrontend, "/"))
		}

		assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1, types.ConnectionFailure: postCount - 1}, failuresOf(balancer),
			"one POST took a dead connection, every later one dialed")
		assert.True(t, balancer.Stats()[0].IsHostAlive, "only a Probe moves a Backend to Down")
	})
}

func TestAHealthyBackendClosingItsIdleConnectionsKeepsServingOverNewOnes(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		backend := newPooledConnectionsBackend(t)
		balancer := newBalancerInFrontOf(t, backend, streaming, time.Second)
		backend.warmPooledConnections(t, balancer.Serve(), warmedConnectionCount)
		divisorFrontend := startFrontend(t, balancer)
		backend.server.CloseClientConnections()

		assert.Equal(t, http.StatusBadGateway, postStatus(t, divisorFrontend, "/"), "the first POST took a connection the Backend closed")
		for range warmedConnectionCount {
			assert.Equal(t, http.StatusOK, postStatus(t, divisorFrontend, "/"), "later POSTs redial")
		}
		assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1}, failuresOf(balancer))
		assert.True(t, balancer.Stats()[0].IsHostAlive)
	})
}

func TestAConnectionTheBackendClosedOrResetClosesItsIdleConnectionsButNotOnesInUse(t *testing.T) {
	connectionEndings := []struct{ path, body string }{
		{closingConnectionPath, "place the order"},
		{resettingConnectionPath, strings.Repeat("x", largeBodySize)},
	}
	for _, ending := range connectionEndings {
		t.Run(ending.path, func(t *testing.T) {
			onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
				backend := newPooledConnectionsBackend(t)
				balancer := newBalancerInFrontOf(t, backend, streaming, time.Second)
				backend.warmPooledConnections(t, balancer.Serve(), 3)
				divisorFrontend := startFrontend(t, balancer)

				inFlightStatus := make(chan int, 1)
				go func() {
					res, err := divisorFrontend.client.Post(divisorFrontend.url+inFlightPath, "text/plain", strings.NewReader("place the order"))
					if err != nil {
						inFlightStatus <- 0
						return
					}
					_ = res.Body.Close()
					inFlightStatus <- res.StatusCode
				}()
				require.Eventually(t, func() bool { return backend.inFlightRequests.Load() == 1 }, 5*time.Second, time.Millisecond)

				assert.Equal(t, http.StatusBadGateway, postBodyStatus(t, divisorFrontend, ending.path, ending.body))
				assert.Equal(t, http.StatusOK, postStatus(t, divisorFrontend, "/"))
				assert.Equal(t, int64(4), backend.acceptedConnections.Load(), "the idle connection left was closed, so the request dialed")

				backend.releaseInFlight()
				assert.Equal(t, http.StatusOK, <-inFlightStatus, "the request in flight kept its connection")
				assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1}, failuresOf(balancer))
			})
		})
	}
}

func TestAProxyTimeoutClosesNoPooledConnection(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		backend := newPooledConnectionsBackend(t)
		balancer := newBalancerInFrontOf(t, backend, streaming, 100*time.Millisecond)
		backend.warmPooledConnections(t, balancer.Serve(), 3)
		divisorFrontend := startFrontend(t, balancer)

		assert.Equal(t, http.StatusGatewayTimeout, postStatus(t, divisorFrontend, hangingPath))
		assert.Equal(t, http.StatusOK, postStatus(t, divisorFrontend, "/"))
		assert.Equal(t, int64(3), backend.acceptedConnections.Load(), "the request reused an idle connection")
		assert.Equal(t, types.BackendFailureCounts{types.ProxyTimeoutExpired: 1}, failuresOf(balancer))
	})
}

func TestARequestOnAKeptConnectionToABackendThatStoppedAnsweringGets504AndReachesNoOtherBackend(t *testing.T) {
	stopped, answering := newPooledConnectionsBackend(t), newRecordingBackend(t)
	cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, stopped.address(), answering.address()), 200*time.Millisecond)
	balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	serve := balancer.Serve()
	postStatusOf := func(path string) int {
		ctx := mocks.RequestFrom("10.0.0.1")
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetRequestURI(path)
		ctx.Request.SetBodyString("place the order")
		serve(ctx)
		return ctx.Response.StatusCode()
	}

	// round-robin alternates, so each pair of requests reaches each Backend once.
	require.Equal(t, []int{fasthttp.StatusOK, fasthttp.StatusOK}, []int{postStatusOf("/"), postStatusOf("/")})
	require.Equal(t, int64(1), stopped.acceptedConnections.Load())
	statuses := []int{postStatusOf(hangingPath), postStatusOf(hangingPath)}

	assert.ElementsMatch(t, []int{fasthttp.StatusOK, fasthttp.StatusGatewayTimeout}, statuses)
	assert.Equal(t, int64(1), stopped.acceptedConnections.Load(), "the request took the kept connection")
	assert.Equal(t, uint64(4), attemptCount(balancer), "no request was Retried")
	assert.Len(t, answering.servedRequests(), 2, "the other Backend saw only the requests routed to it")
	assert.Equal(t, types.BackendFailureCounts{types.ProxyTimeoutExpired: 1}, failuresOf(balancer))
}
