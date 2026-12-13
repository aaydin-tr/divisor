package core

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/aaydin-tr/divisor/pkg/trustedproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap/zaptest/observer"
)

const remoteIPAtOnRequestMiddleware = `
package mw

import "github.com/aaydin-tr/divisor/middleware"

type RemoteIPRecorder struct{}

func (m *RemoteIPRecorder) OnRequest(ctx *middleware.Context) error {
	ctx.Request.Header.Set("X-Remote-IP-At-OnRequest", ctx.RemoteIP().String())
	return nil
}

func (m *RemoteIPRecorder) OnResponse(ctx *middleware.Context, err error) error {
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &RemoteIPRecorder{}
}
`

// The test client connects from loopback on every listener stack, so a list makes it a Trusted proxy or not.
const loopbackClient = "127.0.0.1"

var (
	trustingTheLoopbackClient = []string{"127.0.0.0/8", "::1"}
	// trustingThe10Network leaves the loopback client outside the list.
	trustingThe10Network = []string{"10.0.0.0/8"}

	listsUnderWhichTheLoopbackClientIsNotATrustedProxy = map[string][]string{
		"the list is empty":            nil,
		"the list names another range": trustingThe10Network,
	}
)

func withTrustedProxies(t *testing.T, cfg *config.Config, trustedProxyList []string) *config.Config {
	t.Helper()
	trustedProxies, err := trustedproxy.Parse(trustedProxyList)
	require.NoError(t, err)
	cfg.Server.TrustedProxyList = trustedProxies
	return cfg
}

// startDivisorTrusting serves cfg with trustedProxyList as its server.trusted_proxies on the listener stack
// startFrontend starts, its Access log observed.
func startDivisorTrusting(t *testing.T, trustedProxyList []string, cfg *config.Config, middlewareExecutor *middleware.Executor, startFrontend func(*testing.T, LoadBalancer) frontend) (frontend, *observer.ObservedLogs) {
	t.Helper()
	balancer := NewBalancer(withTrustedProxies(t, cfg, trustedProxyList), middlewareExecutor, proxy.NewProxyClient)
	t.Cleanup(func() { _ = balancer.Shutdown() })
	accessLog := observeAccessLog(t)
	return startFrontend(t, balancer), accessLog
}

// getWithForwardedFor sends a GET carrying one X-Forwarded-For line per given line, and returns its status.
func getWithForwardedFor(t *testing.T, divisorFrontend frontend, forwardedForLines ...string) int {
	t.Helper()
	status, _ := getWithForwardedForOnAConnection(t, divisorFrontend, forwardedForLines...)
	return status
}

// getWithForwardedForOnAConnection also reports whether the request went out on a connection an earlier one used.
func getWithForwardedForOnAConnection(t *testing.T, divisorFrontend frontend, forwardedForLines ...string) (status int, connectionReused bool) {
	t.Helper()
	trace := &httptrace.ClientTrace{GotConn: func(connection httptrace.GotConnInfo) { connectionReused = connection.Reused }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, divisorFrontend.url+"/", http.NoBody)
	require.NoError(t, err)
	for _, line := range forwardedForLines {
		req.Header.Add("X-Forwarded-For", line)
	}
	res, err := divisorFrontend.client.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode, connectionReused
}

func loggedClientIPs(accessLog *observer.ObservedLogs) []any {
	var clientIPs []any
	for _, line := range accessLog.All() {
		clientIPs = append(clientIPs, line.ContextMap()["client_ip"])
	}
	return clientIPs
}

// newBalancerRecordingTheClientIP serves one recording Backend, which sees $remote_addr as X-Client and what an
// OnRequest Middleware read from ctx.RemoteIP().
func newBalancerRecordingTheClientIP(t *testing.T, streaming bool, trustedProxyList []string) (LoadBalancer, *recordingBackend) {
	t.Helper()
	backend := newRecordingBackend(t)
	cfg := withTrustedProxies(t, streamingBalancerConfig(streaming, alwaysAlive, backend.address()), trustedProxyList)
	cfg.CustomHeaders = map[string]string{"X-Client": "$remote_addr"}
	middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "remote-ip-recorder", Code: remoteIPAtOnRequestMiddleware}})
	require.NoError(t, err)
	balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	t.Cleanup(func() { _ = balancer.Shutdown() })
	return balancer, backend
}

// startDivisorRecordingTheClientIP is newBalancerRecordingTheClientIP on the listener stack startFrontend starts, its
// Access log observed.
func startDivisorRecordingTheClientIP(t *testing.T, streaming bool, trustedProxyList []string, startFrontend func(*testing.T, LoadBalancer) frontend) (frontend, *recordingBackend, *observer.ObservedLogs) {
	t.Helper()
	balancer, backend := newBalancerRecordingTheClientIP(t, streaming, trustedProxyList)
	accessLog := observeAccessLog(t)
	return startFrontend(t, balancer), backend, accessLog
}

func TestBehindATrustedProxyTheClientIPIsTheClientItsXForwardedForNames(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		divisorFrontend, backend, accessLog := startDivisorRecordingTheClientIP(t, streaming, trustingTheLoopbackClient, startFrontend)

		require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, "203.0.113.9"))

		served := backend.servedRequests()
		require.Len(t, served, 1)
		assert.Equal(t, []string{"203.0.113.9, " + loopbackClient}, served[0].forwardedFor, "divisor still appends the TCP peer")
		assert.Equal(t, "203.0.113.9", served[0].clientAddress, "$remote_addr")
		assert.Equal(t, "203.0.113.9", served[0].remoteIPAtOnRequest, "a Middleware's ctx.RemoteIP()")
		assert.Equal(t, []any{"203.0.113.9"}, loggedClientIPs(accessLog))
	})
}

func TestFromAPeerThatIsNotATrustedProxyTheClientIPIsTheTCPPeerWhateverItsXForwardedFor(t *testing.T) {
	for listName, trustedProxies := range listsUnderWhichTheLoopbackClientIsNotATrustedProxy {
		t.Run(listName, func(t *testing.T) {
			onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
				divisorFrontend, backend, accessLog := startDivisorRecordingTheClientIP(t, streaming, trustedProxies, startFrontend)

				require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, "203.0.113.9"))

				served := backend.servedRequests()
				require.Len(t, served, 1)
				assert.Equal(t, []string{"203.0.113.9, " + loopbackClient}, served[0].forwardedFor, "its chain is still passed on and appended to")
				assert.Equal(t, loopbackClient, served[0].clientAddress, "$remote_addr")
				assert.Equal(t, loopbackClient, served[0].remoteIPAtOnRequest, "a Middleware's ctx.RemoteIP()")
				assert.Equal(t, []any{loopbackClient}, loggedClientIPs(accessLog))
			})
		})
	}
}

func TestATrustedProxyThatSendsNoXForwardedForIsTheClientIP(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		divisorFrontend, backend, accessLog := startDivisorRecordingTheClientIP(t, streaming, trustingTheLoopbackClient, startFrontend)

		require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend))

		served := backend.servedRequests()
		require.Len(t, served, 1)
		assert.Equal(t, []string{loopbackClient}, served[0].forwardedFor)
		assert.Equal(t, loopbackClient, served[0].clientAddress, "$remote_addr")
		assert.Equal(t, loopbackClient, served[0].remoteIPAtOnRequest, "a Middleware's ctx.RemoteIP()")
		assert.Equal(t, []any{loopbackClient}, loggedClientIPs(accessLog))
	})
}

func TestBehindATrustedProxyNoHeaderButXForwardedForNamesTheClientIP(t *testing.T) {
	headersOtherProxiesNameTheClientIn := map[string]string{
		"Forwarded":        "for=198.51.100.7",
		"X-Real-IP":        "198.51.100.8",
		"CF-Connecting-IP": "198.51.100.9",
		"True-Client-IP":   "198.51.100.10",
	}
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		divisorFrontend, backend, accessLog := startDivisorRecordingTheClientIP(t, streaming, trustingTheLoopbackClient, startFrontend)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, divisorFrontend.url+"/", http.NoBody)
		require.NoError(t, err)
		for headerName, value := range headersOtherProxiesNameTheClientIn {
			req.Header.Set(headerName, value)
		}
		res, err := divisorFrontend.client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		require.NoError(t, res.Body.Close())
		require.Equal(t, http.StatusOK, res.StatusCode)

		served := backend.servedRequests()
		require.Len(t, served, 1)
		assert.Equal(t, []string{loopbackClient}, served[0].forwardedFor)
		assert.Equal(t, loopbackClient, served[0].clientAddress, "$remote_addr")
		assert.Equal(t, loopbackClient, served[0].remoteIPAtOnRequest, "a Middleware's ctx.RemoteIP()")
		assert.Equal(t, []any{loopbackClient}, loggedClientIPs(accessLog))
		assert.Equal(t, loopbackClient, accessLog.All()[0].ContextMap()["trusted_proxy"], "the headers came from a Trusted proxy")
	})
}

// This is the test that fails if a Client IP read from one request's chain outlives that request.
func TestEachRequestOfAKeptAliveConnectionGetsTheClientIPOfItsOwnXForwardedFor(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		divisorFrontend, backend, accessLog := startDivisorRecordingTheClientIP(t, streaming, trustingTheLoopbackClient, startFrontend)

		chains := [][]string{{"203.0.113.9"}, {"198.51.100.7"}, nil}
		for request, chain := range chains {
			status, connectionReused := getWithForwardedForOnAConnection(t, divisorFrontend, chain...)
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, request > 0, connectionReused, "request %d: all three go out on the first one's connection", request)
		}

		wantClientIPs := []any{"203.0.113.9", "198.51.100.7", loopbackClient}
		assert.Equal(t, wantClientIPs, loggedClientIPs(accessLog))
		var clientAddresses, remoteIPsAtOnRequest []any
		for _, served := range backend.servedRequests() {
			clientAddresses = append(clientAddresses, served.clientAddress)
			remoteIPsAtOnRequest = append(remoteIPsAtOnRequest, served.remoteIPAtOnRequest)
		}
		assert.Equal(t, wantClientIPs, clientAddresses, "$remote_addr")
		assert.Equal(t, wantClientIPs, remoteIPsAtOnRequest, "a Middleware's ctx.RemoteIP()")
	})
}

func neverAlive(string, string, types.ExpectedProbeStatus) bool { return false }

func TestTheNoAliveBackend503LineCarriesTheClientIP(t *testing.T) {
	tests := []struct {
		name           string
		trustedProxies []string
		wantClientIP   string
	}{
		{"behind a Trusted proxy", trustingTheLoopbackClient, "203.0.113.9"},
		{"from a peer that is not a Trusted proxy", trustingThe10Network, loopbackClient},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
				noAliveBackend := streamingBalancerConfig(streaming, neverAlive, "localhost:8080")
				divisorFrontend, accessLog := startDivisorTrusting(t, test.trustedProxies, noAliveBackend, nil, startFrontend)

				require.Equal(t, http.StatusServiceUnavailable, getWithForwardedFor(t, divisorFrontend, "203.0.113.9"))

				assert.Equal(t, []any{test.wantClientIP}, loggedClientIPs(accessLog))
			})
		})
	}
}

// newEventStreamBackend answers every request with one server-sent event, flushed before the handler returns: a
// Streamed response under server.streaming, a buffered one without.
func newEventStreamBackend(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush() //nolint:forcetypeassert
	}))
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

func TestAStreamedResponsesLineCarriesTheClientIP(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		eventStreamBackend := streamingBalancerConfig(streaming, alwaysAlive, newEventStreamBackend(t))
		divisorFrontend, accessLog := startDivisorTrusting(t, trustingTheLoopbackClient, eventStreamBackend, nil, startFrontend)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, divisorFrontend.url+"/", http.NoBody)
		require.NoError(t, err)
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		res, err := divisorFrontend.client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, "data: one\n\n", string(body))
		require.Equal(t, streaming, res.ContentLength < 0, "only a Streamed response reaches the client without a length")

		require.Eventually(t, func() bool { return accessLog.Len() == 1 }, 5*time.Second, time.Millisecond, "a Streamed response's line is written when its stream ends")
		assert.Equal(t, []any{"203.0.113.9"}, loggedClientIPs(accessLog))
	})
}

// requestFromATrustedProxy is a request from 10.0.0.5, a Trusted proxy under trustingThe10Network, with these header lines.
func requestFromATrustedProxy(headerLines ...[2]string) *fasthttp.RequestCtx {
	ctx := mocks.RequestFrom("10.0.0.5")
	for _, line := range headerLines {
		ctx.Request.Header.Add(line[0], line[1])
	}
	return ctx
}

func TestTheClientIPIsReadFromTheRequestAsItArrived(t *testing.T) {
	tests := []struct {
		name             string
		headerLines      [][2]string
		wantClientIP     string
		wantForwardedFor string
	}{
		{
			"an X-Forwarded-For the Trusted proxy names in Connection is read, and only the TCP peer reaches the Backend",
			[][2]string{{"Connection", "X-Forwarded-For"}, {"X-Forwarded-For", "203.0.113.9"}},
			"203.0.113.9", "10.0.0.5",
		},
		{
			"every X-Forwarded-For line is read, in arrival order",
			[][2]string{{"X-Forwarded-For", "198.51.100.7, 203.0.113.9"}, {"X-Forwarded-For", ""}, {"X-Forwarded-For", "10.0.0.6"}},
			"203.0.113.9", "198.51.100.7, 203.0.113.9, 10.0.0.6, 10.0.0.5",
		},
		{
			"an entry that is not an address stops the walk, and nothing is skipped",
			[][2]string{{"X-Forwarded-For", "203.0.113.9, unknown, 10.0.0.6"}},
			"10.0.0.6", "203.0.113.9, unknown, 10.0.0.6, 10.0.0.5",
		},
		{
			"an entry set off by anything but spaces and tabs is not an address, and reaches the Backend as written",
			[][2]string{{"X-Forwarded-For", "203.0.113.9"}, {"X-Forwarded-For", "\u00a06.6.6.6"}},
			"10.0.0.5", "203.0.113.9, \u00a06.6.6.6, 10.0.0.5",
		},
		{
			"when every entry is a Trusted proxy's address, the leftmost",
			[][2]string{{"X-Forwarded-For", "10.0.0.7, ::ffff:10.0.0.6"}},
			"10.0.0.7", "10.0.0.7, ::ffff:10.0.0.6, 10.0.0.5",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			backend := newRecordingBackend(t)
			cfg := withTrustedProxies(t, balancerConfig(config.RoundRobinType, alwaysAlive, backend.address()), trustingThe10Network)
			cfg.CustomHeaders = map[string]string{"X-Client": "$remote_addr"}
			balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck
			accessLog := observeAccessLog(t)

			ctx := requestFromATrustedProxy(test.headerLines...)
			balancer.Serve()(ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
			served := backend.servedRequests()
			require.Len(t, served, 1)
			assert.Equal(t, []string{test.wantForwardedFor}, served[0].forwardedFor)
			assert.Equal(t, test.wantClientIP, served[0].clientAddress, "$remote_addr")
			assert.Equal(t, []any{test.wantClientIP}, loggedClientIPs(accessLog))
		})
	}
}

// backendsServingEachChainClient maps the first X-Forwarded-For entry of every request the Backends served to the
// addresses of the Backends that served it.
func backendsServingEachChainClient(backends []*recordingBackend) map[string][]string {
	servedBy := map[string][]string{}
	for _, backend := range backends {
		for _, served := range backend.servedRequests() {
			chainClient, _, _ := strings.Cut(served.forwardedFor[0], ",")
			if !slices.Contains(servedBy[chainClient], backend.address()) {
				servedBy[chainClient] = append(servedBy[chainClient], backend.address())
			}
		}
	}
	return servedBy
}

func newIPHashBalancer(t *testing.T, streaming bool, trustedProxies []string) (LoadBalancer, []*recordingBackend) {
	t.Helper()
	backends := []*recordingBackend{newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)}
	cfg := streamingBalancerConfig(streaming, alwaysAlive, backends[0].address(), backends[1].address(), backends[2].address())
	cfg.Type = config.IPHashType
	balancer := NewBalancer(withTrustedProxies(t, cfg, trustedProxies), nil, proxy.NewProxyClient)
	t.Cleanup(func() { _ = balancer.Shutdown() })
	return balancer, backends
}

const (
	chainClientCount       = 40
	requestsPerChainClient = 2
)

func sendEveryChainClientsRequests(t *testing.T, divisorFrontend frontend) {
	t.Helper()
	for range requestsPerChainClient {
		for chainClient := range chainClientCount {
			require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, clientIP(chainClient)))
		}
	}
}

func TestIPHashSpreadsTheClientsBehindATrustedProxyAsItDoesDirectClients(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		balancer, backends := newIPHashBalancer(t, streaming, trustingTheLoopbackClient)
		divisorFrontend := startFrontend(t, balancer)

		sendEveryChainClientsRequests(t, divisorFrontend)

		servedBy := backendsServingEachChainClient(backends)
		require.Len(t, servedBy, chainClientCount)
		for chainClient, servingBackends := range servedBy {
			assert.Equal(t, []string{pickedAddress(balancer, chainClient)}, servingBackends,
				"Client IP %s stays on the Backend a direct client with that address reaches", chainClient)
		}
		for _, backend := range backends {
			assert.NotEmpty(t, backend.servedRequests(), "the clients spread over every Backend")
		}
	})
}

func TestIPHashSendsEveryClientBehindAPeerThatIsNotATrustedProxyToThatPeersBackend(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		balancer, backends := newIPHashBalancer(t, streaming, nil)
		divisorFrontend := startFrontend(t, balancer)

		sendEveryChainClientsRequests(t, divisorFrontend)

		for _, backend := range backends {
			wantServed := 0
			if backend.address() == pickedAddress(balancer, loopbackClient) {
				wantServed = chainClientCount * requestsPerChainClient
			}
			assert.Len(t, backend.servedRequests(), wantServed)
		}
	})
}

func TestIPHashRetriesAtTheRingsNextOwnerForTheClientBehindATrustedProxy(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		refused, second, third := refusedAddress(t), newRecordingBackend(t), newRecordingBackend(t)
		addresses := []string{refused, second.address(), third.address()}
		cfg := streamingBalancerConfig(streaming, alwaysAlive, addresses...)
		cfg.Type = config.IPHashType
		balancer := NewBalancer(withTrustedProxies(t, cfg, trustingTheLoopbackClient), nil, proxy.NewProxyClient)
		t.Cleanup(func() { _ = balancer.Shutdown() })
		probes := &mocks.ProbeTable{}
		refusedHasLeft := NewBalancer(balancerConfig(config.IPHashType, probes.Probe, addresses...), nil, mocks.CreateNewMockProxy)
		t.Cleanup(func() { _ = refusedHasLeft.Shutdown() })
		probes.SetAlive(backendsOf(refusedHasLeft)[0], false)
		probeAllBackends(refusedHasLeft)
		divisorFrontend := startFrontend(t, balancer)

		retriedRequests := 0
		for request := range 200 {
			chainClient := clientIP(request)
			if pickedAddress(balancer, chainClient) != refused {
				continue
			}
			require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, chainClient))
			retriedRequests++
		}

		require.Positive(t, retriedRequests)
		servedBy := backendsServingEachChainClient([]*recordingBackend{second, third})
		require.Len(t, servedBy, retriedRequests)
		for chainClient, servingBackends := range servedBy {
			assert.Equal(t, []string{pickedAddress(refusedHasLeft, chainClient)}, servingBackends, "Client IP %s", chainClient)
		}
	})
}

// fasthttp counts a connection before any request is read, so only the TCP peer can be counted.
func TestMaxConnsPerIPStillCountsTheTCPPeerBehindATrustedProxy(t *testing.T) {
	balancer, _ := newBalancerRecordingTheClientIP(t, false, trustingTheLoopbackClient)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: proxy.NewFasthttpHandler(balancer, 0, false, &proxy.HandedOverClientConnections{}), MaxConnsPerIP: 1}
	go server.Serve(listener) //nolint:errcheck
	firstConnection := &http.Transport{}
	t.Cleanup(func() {
		firstConnection.CloseIdleConnections()
		_ = server.Shutdown()
	})

	assert.Equal(t, http.StatusOK, getWithForwardedFor(t, frontend{client: &http.Client{Transport: firstConnection}, url: "http://" + listener.Addr().String()}, "203.0.113.9"))

	// fasthttp answers a connection over the limit before it reads a request, which net/http's client takes for an
	// unsolicited response: the answer is read off the bare connection.
	secondConnection, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = secondConnection.Close() })
	require.NoError(t, secondConnection.SetDeadline(time.Now().Add(5*time.Second)))
	answer, err := http.ReadResponse(bufio.NewReader(secondConnection), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = answer.Body.Close() })
	assert.Equal(t, http.StatusTooManyRequests, answer.StatusCode, "a second connection from the Trusted proxy, whatever client its chain would name")
}
