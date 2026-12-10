package core

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// refusedAddress is a Backend address whose listener was closed: every dial to it is refused, while the Probes the
// tests hold keep the Pool believing it Alive.
func refusedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

// clientIP gives each request of a test its own Client IP, so ip-hash spreads them over the ring.
func clientIP(request int) string { return fmt.Sprintf("10.0.%d.%d", request/250, request%250+1) }

func requestCountOf(balancer LoadBalancer, backendIndex int) uint64 {
	return backendsOf(balancer)[backendIndex].Proxy.TotalRequestCount()
}

func TestARequestWhoseBackendRefusesIsAnsweredByAnotherAliveBackend(t *testing.T) {
	const requestCount = 40
	clientRequests := []struct{ method, body string }{{fasthttp.MethodGet, ""}, {fasthttp.MethodPost, "place the order"}}
	for _, balancerType := range config.ValidTypes {
		for _, clientRequest := range clientRequests {
			t.Run(balancerType+" "+clientRequest.method, func(t *testing.T) {
				alive := newRecordingBackend(t)
				balancer := NewBalancer(balancerConfig(balancerType, alwaysAlive, refusedAddress(t), alive.address()), nil, proxy.NewProxyClient)
				defer balancer.Shutdown() //nolint:errcheck
				serve := balancer.Serve()

				for request := range requestCount {
					ctx := mocks.RequestFrom(clientIP(request))
					ctx.Request.Header.SetMethod(clientRequest.method)
					ctx.Request.SetBodyString(clientRequest.body)
					serve(ctx)
					require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "request %d", request)
				}

				served := alive.servedRequests()
				require.Len(t, served, requestCount, "the Alive Backend saw each request exactly once")
				for _, request := range served {
					assert.Equal(t, clientRequest.method, request.method)
					assert.Equal(t, clientRequest.body, request.body)
				}
				assert.Equal(t, uint64(requestCount), requestCountOf(balancer, 1))
				assert.Positive(t, requestCountOf(balancer, 0), "the refused Backend was picked, and its request Retried")
				assert.True(t, balancer.Stats()[0].IsHostAlive, "a failed Attempt never changes liveness")
			})
		}
	}
}

// attemptCount sums every Backend's request count: each Attempt adds one at its Backend.
func attemptCount(balancer LoadBalancer) uint64 {
	var attempts uint64
	for _, backend := range backendsOf(balancer) {
		attempts += backend.Proxy.TotalRequestCount()
	}
	return attempts
}

func TestARequestGetsAtMostTwoRetries(t *testing.T) {
	// random draws the order of the Backends tried, so some requests try every refused one first.
	const requestCount = 60
	tests := []struct {
		name                   string
		refusedBackendCount    int
		wantStatusAfter3Failed int
	}{
		{"two refused and one Alive: every request answered, some on the third Attempt", 2, 0},
		{"three refused and one Alive: 502 once three Attempts failed", 3, fasthttp.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			alive := newRecordingBackend(t)
			var addresses []string
			for range tt.refusedBackendCount {
				addresses = append(addresses, refusedAddress(t))
			}
			addresses = append(addresses, alive.address())
			balancer := NewBalancer(balancerConfig(config.RandomType, alwaysAlive, addresses...), nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck
			serve := balancer.Serve()

			requestsTakingThreeAttempts := 0
			for request := range requestCount {
				attemptsBefore, servedBefore := attemptCount(balancer), len(alive.servedRequests())
				ctx := mocks.RequestFrom(clientIP(request))
				serve(ctx)
				attempts, answeredByAlive := attemptCount(balancer)-attemptsBefore, len(alive.servedRequests())-servedBefore

				require.LessOrEqual(t, attempts, uint64(3), "request %d", request)
				if attempts == 3 {
					requestsTakingThreeAttempts++
				}
				if answeredByAlive == 1 {
					assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "request %d", request)
					continue
				}
				assert.Equal(t, uint64(3), attempts, "request %d: only the cap ends the Retries", request)
				assert.Equal(t, tt.wantStatusAfter3Failed, ctx.Response.StatusCode(), "request %d", request)
			}
			assert.Positive(t, requestsTakingThreeAttempts)
		})
	}
}

func TestAConnectionFailureWithNoUntriedAliveBackendLeftAnswers502(t *testing.T) {
	for _, balancerType := range config.ValidTypes {
		t.Run(balancerType, func(t *testing.T) {
			t.Run("a single Backend", func(t *testing.T) {
				balancer := NewBalancer(balancerConfig(balancerType, alwaysAlive, refusedAddress(t)), nil, proxy.NewProxyClient)
				defer balancer.Shutdown() //nolint:errcheck

				ctx := mocks.RequestFrom("10.0.0.1")
				balancer.Serve()(ctx)
				assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode())
				assert.Equal(t, uint64(1), attemptCount(balancer))
			})

			t.Run("the other Backend is Down", func(t *testing.T) {
				down := newRecordingBackend(t)
				probes := &mocks.ProbeTable{}
				balancer := NewBalancer(balancerConfig(balancerType, probes.Probe, refusedAddress(t), down.address()), nil, proxy.NewProxyClient)
				defer balancer.Shutdown() //nolint:errcheck
				probes.SetAlive(backendsOf(balancer)[1], false)
				probeAllBackends(balancer)

				ctx := mocks.RequestFrom("10.0.0.1")
				balancer.Serve()(ctx)
				assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode(), "a Backend was tried, so never 503")
				assert.Empty(t, down.servedRequests())
			})
		})
	}
}

func TestDisableRetryAnswers502AfterOneAttempt(t *testing.T) {
	alive := newRecordingBackend(t)
	cfg := balancerConfig(config.RoundRobinType, alwaysAlive, refusedAddress(t), alive.address())
	cfg.Server.DisableRetry = true
	balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	serve := balancer.Serve()

	statuses := map[int]int{}
	for request := range 4 {
		ctx := mocks.RequestFrom(clientIP(request))
		serve(ctx)
		statuses[ctx.Response.StatusCode()]++
	}

	assert.Equal(t, map[int]int{fasthttp.StatusOK: 2, fasthttp.StatusBadGateway: 2}, statuses, "round-robin sends half to the refused Backend")
	assert.Len(t, alive.servedRequests(), 2)
	assert.Equal(t, uint64(4), attemptCount(balancer), "one Attempt per request")
}

// withProxyTimeout sets proxy_timeout as PrepareConfig hands it out: on the server and on every Backend.
func withProxyTimeout(cfg *config.Config, proxyTimeout time.Duration) *config.Config {
	cfg.Server.ProxyTimeout = proxyTimeout
	for i := range cfg.Backends {
		cfg.Backends[i].ProxyTimeout = proxyTimeout
	}
	return cfg
}

func TestOnlyAConnectionFailureIsRetried(t *testing.T) {
	failures := []struct {
		name, path, body string
		wantStatus       int
	}{
		{"a Backend that accepts and closes without answering", closingConnectionPath, "place the order", fasthttp.StatusBadGateway},
		{"a reset mid-request", resettingConnectionPath, strings.Repeat("x", largeBodySize), fasthttp.StatusBadGateway},
		{"a hanging Backend", hangingPath, "place the order", fasthttp.StatusGatewayTimeout},
	}
	for _, failure := range failures {
		t.Run(failure.name, func(t *testing.T) {
			failing, answering := newPooledConnectionsBackend(t), newRecordingBackend(t)
			cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, failing.address(), answering.address()), 200*time.Millisecond)
			balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck
			serve := balancer.Serve()

			const requestCount = 4
			failedRequests := 0
			for request := range requestCount {
				attemptsBefore := attemptCount(balancer)
				ctx := mocks.RequestFrom(clientIP(request))
				ctx.Request.Header.SetMethod(fasthttp.MethodPost)
				ctx.Request.SetRequestURI(failure.path)
				ctx.Request.SetBodyString(failure.body)
				serve(ctx)

				require.Equal(t, uint64(1), attemptCount(balancer)-attemptsBefore, "request %d was not Retried", request)
				if ctx.Response.StatusCode() != fasthttp.StatusOK {
					assert.Equal(t, failure.wantStatus, ctx.Response.StatusCode())
					failedRequests++
				}
			}
			assert.Equal(t, uint64(failedRequests), requestCountOf(balancer, 0), "every request the failing Backend got failed")
			assert.Len(t, answering.servedRequests(), requestCount-failedRequests, "no other Backend saw a failed request")
		})
	}

	t.Run("no free connection", func(t *testing.T) {
		busy, answering := newPooledConnectionsBackend(t), newRecordingBackend(t)
		cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, busy.address(), answering.address()), time.Second)
		cfg.Backends[0].MaxConnection = 1
		cfg.Backends[0].MaxConnWaitTimeout = 50 * time.Millisecond
		balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
		defer balancer.Shutdown() //nolint:errcheck
		serve := balancer.Serve()

		// The busy Backend's only connection is held by a request in flight; one routed to the other is answered.
		var heldRequest sync.WaitGroup
		defer heldRequest.Wait()
		defer busy.releaseInFlight()
		for busy.inFlightRequests.Load() == 0 {
			answered := make(chan struct{})
			heldRequest.Go(func() {
				defer close(answered)
				ctx := mocks.RequestFrom("10.0.0.1")
				ctx.Request.SetRequestURI(inFlightPath)
				serve(ctx)
			})
			require.Eventually(t, func() bool {
				select {
				case <-answered:
					return true
				default:
					return busy.inFlightRequests.Load() == 1
				}
			}, 5*time.Second, time.Millisecond)
		}
		attemptsBefore, answeredBefore := attemptCount(balancer), len(answering.servedRequests())

		const requestCount = 4
		failedRequests := 0
		for request := range requestCount {
			ctx := mocks.RequestFrom(clientIP(request))
			ctx.Request.Header.SetMethod(fasthttp.MethodPost)
			serve(ctx)
			if ctx.Response.StatusCode() != fasthttp.StatusOK {
				assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode())
				failedRequests++
			}
		}
		assert.Positive(t, failedRequests)
		assert.Equal(t, uint64(requestCount), attemptCount(balancer)-attemptsBefore, "no request was Retried")
		assert.Len(t, answering.servedRequests(), answeredBefore+requestCount-failedRequests)
		assert.Equal(t, uint64(failedRequests), failuresOf(balancer)[types.NoFreeConnection])
	})
}

// slowlyRefusedProxyClient waits refusalDelay before each Attempt, at a refused Backend: a Connection failure that
// spends part of the budget, unlike a black-holed dial, which the budget cuts short (dial_bound_test.go).
type slowlyRefusedProxyClient struct {
	proxy.IProxyClient
	refusalDelay time.Duration
}

func (p *slowlyRefusedProxyClient) ForwardAttempt(req *fasthttp.Request, res *fasthttp.Response, attemptStartedAt, deadline time.Time) proxy.AttemptOutcome {
	time.Sleep(p.refusalDelay)
	return p.IProxyClient.ForwardAttempt(req, res, attemptStartedAt, deadline)
}

// slowlyRefusedAt makes the refused Backend at address take refusalDelay to fail each Attempt.
func slowlyRefusedAt(address string, refusalDelay time.Duration) proxy.ProxyFunc {
	return func(backend *config.Backend, dialedAddress string, customHeaders map[string]string) proxy.IProxyClient {
		proxyClient := proxy.NewProxyClient(backend, dialedAddress, customHeaders)
		if backend.Url == address {
			return &slowlyRefusedProxyClient{IProxyClient: proxyClient, refusalDelay: refusalDelay}
		}
		return proxyClient
	}
}

func TestEveryAttemptSharesOneProxyTimeoutBudget(t *testing.T) {
	const proxyTimeout = 600 * time.Millisecond

	t.Run("a Retry gets what is left of it", func(t *testing.T) {
		hanging := newPooledConnectionsBackend(t)
		slowlyRefused := refusedAddress(t)
		cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, slowlyRefused, hanging.address()), proxyTimeout)
		balancer := NewBalancer(cfg, nil, slowlyRefusedAt(slowlyRefused, 400*time.Millisecond))
		defer balancer.Shutdown() //nolint:errcheck
		serve := balancer.Serve()

		for request := 0; requestCountOf(balancer, 0) == 0; request++ {
			require.Less(t, request, 4, "round-robin takes turns")
			ctx := mocks.RequestFrom(clientIP(request))
			ctx.Request.SetRequestURI(hangingPath)
			startedAt := time.Now()
			serve(ctx)
			elapsed := time.Since(startedAt)

			assert.Equal(t, fasthttp.StatusGatewayTimeout, ctx.Response.StatusCode())
			if requestCountOf(balancer, 0) == 1 {
				assert.Less(t, elapsed, proxyTimeout+250*time.Millisecond, "the Retry was bounded by the 200ms left, not a whole proxy_timeout")
			}
		}
	})

	t.Run("with nothing left, 504 without another Attempt", func(t *testing.T) {
		answering := newRecordingBackend(t)
		slowlyRefused := refusedAddress(t)
		cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, slowlyRefused, answering.address()), proxyTimeout)
		balancer := NewBalancer(cfg, nil, slowlyRefusedAt(slowlyRefused, proxyTimeout+100*time.Millisecond))
		defer balancer.Shutdown() //nolint:errcheck
		serve := balancer.Serve()

		answeredRequests := 0
		for request := 0; requestCountOf(balancer, 0) == 0; request++ {
			require.Less(t, request, 4)
			ctx := mocks.RequestFrom(clientIP(request))
			serve(ctx)
			if requestCountOf(balancer, 0) == 1 {
				assert.Equal(t, fasthttp.StatusGatewayTimeout, ctx.Response.StatusCode())
				continue
			}
			assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
			answeredRequests++
		}
		assert.Len(t, answering.servedRequests(), answeredRequests, "the request whose budget ran out during its dial went nowhere else")
		assert.Equal(t, uint64(answeredRequests+1), attemptCount(balancer))
	})
}

// hooksMiddleware leaves a trace of each hook run: OnRequest in the request the Backend gets, OnResponse in the
// response the client gets.
const hooksMiddleware = `
package mw

import "github.com/aaydin-tr/divisor/middleware"

type Hooks struct{}

func (m *Hooks) OnRequest(ctx *middleware.Context) error {
	ctx.Request.Header.Add("X-OnRequest-Run", "1")
	ctx.Request.Header.Set("X-Host-At-OnRequest", string(ctx.Request.Host()))
	ctx.Request.Header.Set("X-Request-Id-At-OnRequest", string(ctx.Request.Header.Peek("X-Request-Id")))
	return nil
}

func (m *Hooks) OnResponse(ctx *middleware.Context, err error) error {
	if err != nil {
		ctx.Response.Header.Add("X-OnResponse-Run", "with an error")
		return nil
	}
	ctx.Response.Header.Add("X-OnResponse-Run", "without an error")
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &Hooks{}
}
`

const hostRewritingMiddleware = `
package mw

import "github.com/aaydin-tr/divisor/middleware"

type HostRewriter struct{}

func (m *HostRewriter) OnRequest(ctx *middleware.Context) error {
	ctx.Request.SetHost("app.example")
	return nil
}

func (m *HostRewriter) OnResponse(ctx *middleware.Context, err error) error {
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &HostRewriter{}
}
`

// retriedOnce sends requests with clientHost as their Host (none when empty) until one is Retried from the refused
// Backend (index 0) to the answering one, and returns that request's context.
func retriedOnce(t *testing.T, balancer LoadBalancer, clientHost string) *fasthttp.RequestCtx {
	t.Helper()
	serve := balancer.Serve()
	for request := range 4 {
		ctx := mocks.RequestFrom("10.0.0.7")
		ctx.Request.Header.SetHost(clientHost)
		serve(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
		if requestCountOf(balancer, 0) == 1 {
			return ctx
		}
		require.Less(t, request, 3, "round-robin takes turns")
	}
	return nil
}

func TestARetriedRequestReachesTheAnsweringBackendAsItsOwn(t *testing.T) {
	answering := newRecordingBackend(t)
	cfg := balancerConfig(config.RoundRobinType, alwaysAlive, refusedAddress(t), answering.address())
	cfg.CustomHeaders = map[string]string{"X-Sequence": "$incremental", "X-Request-Id": "$uuid", "X-Client": "$remote_addr"}
	cfg.Server.HostHeader = config.HostHeaderBackend
	middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "hooks", Code: hooksMiddleware}})
	require.NoError(t, err)
	balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck

	ctx := retriedOnce(t, balancer, "app.example")

	served := answering.servedRequests()
	retried := served[len(served)-1]
	assert.Equal(t, []string{"10.0.0.7"}, retried.forwardedFor, "the Client IP once")
	assert.Equal(t, answering.address(), retried.host, "Host is the answering Backend's address")
	assert.Equal(t, strconv.Itoa(len(served)), retried.sequence, "$incremental is the answering Backend's own Request sequence number")
	assert.NotEmpty(t, retried.requestID)
	assert.Equal(t, retried.requestIDAtOnRequest, retried.requestID, "the $uuid the first Attempt was prepared with")
	assert.Equal(t, backendsOf(balancer)[0].Addr, retried.hostAtOnRequest, "OnRequest saw the first picked Backend")
	assert.Equal(t, []string{"1"}, retried.onRequestRuns, "OnRequest ran once")
	assert.Equal(t, []string{"without an error"}, responseHeaderValues(ctx, "X-OnResponse-Run"), "OnResponse ran once, after the answering Attempt")
	assert.Equal(t, uint64(1), requestCountOf(balancer, 0), "the failed Attempt counts at its Backend")
	assert.Equal(t, uint64(len(served)), requestCountOf(balancer, 1))
}

func TestARetriedRequestCarriesTheHostItWasPreparedWithOnce(t *testing.T) {
	tests := []struct {
		name       string
		clientHost func(refused string) string
		wantHost   func(refused string, answering *recordingBackend) string
	}{
		{
			"the client's Host",
			func(string) string { return "app.example:8443" },
			func(string, *recordingBackend) string { return "app.example:8443" },
		},
		{
			"the client's Host, even when it names the failed Backend",
			func(refused string) string { return refused },
			func(refused string, _ *recordingBackend) string { return refused },
		},
		{
			"without a Host, the answering Backend's address",
			func(string) string { return "" },
			func(_ string, answering *recordingBackend) string { return answering.address() },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refused, answering := refusedAddress(t), newRecordingBackend(t)
			cfg := balancerConfig(config.RoundRobinType, alwaysAlive, refused, answering.address())
			middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "hooks", Code: hooksMiddleware}})
			require.NoError(t, err)
			balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck

			clientHost := tt.clientHost(refused)
			retriedOnce(t, balancer, clientHost)

			served := answering.servedRequests()
			retried := served[len(served)-1]
			assert.Equal(t, tt.wantHost(refused, answering), retried.host)
			if clientHost != "" {
				assert.Equal(t, clientHost, retried.hostAtOnRequest, "OnRequest saw the client's Host")
			}
		})
	}
}

func TestOnResponseGetsAnErrorOnlyWhenEveryAttemptFailed(t *testing.T) {
	cfg := balancerConfig(config.RoundRobinType, alwaysAlive, refusedAddress(t), refusedAddress(t))
	middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "hooks", Code: hooksMiddleware}})
	require.NoError(t, err)
	balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck

	ctx := mocks.RequestFrom("10.0.0.7")
	balancer.Serve()(ctx)

	assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode())
	assert.Equal(t, uint64(2), attemptCount(balancer))
	assert.Equal(t, []string{"with an error"}, responseHeaderValues(ctx, "X-OnResponse-Run"), "OnResponse ran once, after the last Attempt")
}

func TestAHostSetByOnRequestSurvivesARetry(t *testing.T) {
	for _, hostHeader := range []string{config.HostHeaderClient, config.HostHeaderBackend} {
		for _, clientHost := range []string{"client.example", ""} {
			t.Run(fmt.Sprintf("host_header %s, client Host %q", hostHeader, clientHost), func(t *testing.T) {
				answering := newRecordingBackend(t)
				cfg := balancerConfig(config.RoundRobinType, alwaysAlive, refusedAddress(t), answering.address())
				cfg.Server.HostHeader = hostHeader
				middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "host-rewriter", Code: hostRewritingMiddleware}})
				require.NoError(t, err)
				balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
				defer balancer.Shutdown() //nolint:errcheck

				retriedOnce(t, balancer, clientHost)

				for _, request := range answering.servedRequests() {
					assert.Equal(t, "app.example", request.host)
				}
			})
		}
	}
}

const sequenceRewritingMiddleware = `
package mw

import "github.com/aaydin-tr/divisor/middleware"

type SequenceRewriter struct{}

func (m *SequenceRewriter) OnRequest(ctx *middleware.Context) error {
	ctx.Request.Header.Set("X-Sequence", "set-by-middleware")
	return nil
}

func (m *SequenceRewriter) OnResponse(ctx *middleware.Context, err error) error {
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &SequenceRewriter{}
}
`

func TestAnIncrementalHeaderSetByOnRequestSurvivesARetry(t *testing.T) {
	answering := newRecordingBackend(t)
	cfg := balancerConfig(config.RoundRobinType, alwaysAlive, refusedAddress(t), answering.address())
	cfg.CustomHeaders = map[string]string{"X-Sequence": "$incremental"}
	middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "sequence-rewriter", Code: sequenceRewritingMiddleware}})
	require.NoError(t, err)
	balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck

	retriedOnce(t, balancer, "")

	for _, request := range answering.servedRequests() {
		assert.Equal(t, "set-by-middleware", request.sequence)
	}
}

const slowOnRequestMiddleware = `
package mw

import (
	"time"

	"github.com/aaydin-tr/divisor/middleware"
)

type SlowOnRequest struct{}

func (m *SlowOnRequest) OnRequest(ctx *middleware.Context) error {
	time.Sleep(400 * time.Millisecond)
	return nil
}

func (m *SlowOnRequest) OnResponse(ctx *middleware.Context, err error) error {
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &SlowOnRequest{}
}
`

func TestTheProxyTimeoutBudgetStartsWhenTheFirstAttemptIsForwardedNotBeforeOnRequest(t *testing.T) {
	answering := newRecordingBackend(t)
	cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, alwaysAlive, refusedAddress(t), answering.address()), 300*time.Millisecond)
	middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "slow-on-request", Code: slowOnRequestMiddleware}})
	require.NoError(t, err)
	balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck

	retriedOnce(t, balancer, "")
}

func responseHeaderValues(ctx *fasthttp.RequestCtx, key string) []string {
	var values []string
	for _, value := range ctx.Response.Header.PeekAll(key) {
		values = append(values, string(value))
	}
	return values
}

func TestIPHashRetriesWhereTheClientIPLandsOnceTheFailedBackendHasLeft(t *testing.T) {
	refused, second, third := refusedAddress(t), newRecordingBackend(t), newRecordingBackend(t)
	addresses := []string{refused, second.address(), third.address()}
	balancer := NewBalancer(balancerConfig(config.IPHashType, alwaysAlive, addresses...), nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	probes := &mocks.ProbeTable{}
	refusedHasLeft := NewBalancer(balancerConfig(config.IPHashType, probes.Probe, addresses...), nil, mocks.CreateNewMockProxy)
	defer refusedHasLeft.Shutdown() //nolint:errcheck
	probes.SetAlive(backendsOf(refusedHasLeft)[0], false)
	probeAllBackends(refusedHasLeft)

	answeringBackend := func(served map[*recordingBackend]int) string {
		for _, backend := range []*recordingBackend{second, third} {
			if len(backend.servedRequests()) > served[backend] {
				return backend.address()
			}
		}
		return ""
	}
	retriedRequests := 0
	for request := range 200 {
		ip := clientIP(request)
		if pickedAddress(balancer, ip) != refused {
			continue
		}
		served := map[*recordingBackend]int{second: len(second.servedRequests()), third: len(third.servedRequests())}
		ctx := mocks.RequestFrom(ip)
		balancer.Serve()(ctx)

		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
		assert.Equal(t, pickedAddress(refusedHasLeft, ip), answeringBackend(served), "Client IP %s", ip)
		retriedRequests++
	}
	assert.Positive(t, retriedRequests)
}

func TestLeastResponseTimeAndTheRetry(t *testing.T) {
	t.Run("a failed Attempt raises the failed Backend's Score", func(t *testing.T) {
		answering := newRecordingBackend(t)
		balancer := NewBalancer(balancerConfig(config.LeastResponseTimeType, alwaysAlive, refusedAddress(t), answering.address()), nil, proxy.NewProxyClient)
		defer balancer.Shutdown() //nolint:errcheck
		serve := balancer.Serve()

		for request := 0; requestCountOf(balancer, 0) == 0; request++ {
			require.Less(t, request, 100, "the refused Backend is drawn from a cold start")
			ctx := mocks.RequestFrom("10.0.0.1")
			serve(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
		}
		assert.GreaterOrEqual(t, backendsOf(balancer)[0].Proxy.RecentResponseTime(), float64(10_000), "scored at the failure penalty")
	})

	t.Run("a Trial request that fails to connect is Retried, and claims no other Backend's Trial request", func(t *testing.T) {
		answering, suspect := newRecordingBackend(t), newRecordingBackend(t)
		balancer := NewBalancer(balancerConfig(config.LeastResponseTimeType, alwaysAlive, refusedAddress(t), answering.address(), suspect.address()), nil, proxy.NewProxyClient)
		defer balancer.Shutdown() //nolint:errcheck
		refusedBackend, suspectBackend := backendsOf(balancer)[0], backendsOf(balancer)[2]
		refusedBackend.Proxy.ExpireRecentResponseTime()
		suspectBackend.Proxy.ExpireRecentResponseTime()

		ctx := mocks.RequestFrom("10.0.0.1")
		balancer.Serve()(ctx)

		assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
		assert.Equal(t, uint64(1), refusedBackend.Proxy.TotalRequestCount(), "the first Pick claimed the refused Backend's Trial request")
		assert.False(t, refusedBackend.Proxy.ScoreExpired(), "the failed Trial request replaced its Score")
		assert.GreaterOrEqual(t, refusedBackend.Proxy.RecentResponseTime(), float64(10_000))
		assert.Len(t, answering.servedRequests(), 1, "the Retry went to the Backend whose Score is not expired")
		assert.Empty(t, suspect.servedRequests())
		assert.True(t, suspectBackend.Proxy.ClaimTrialRequest(), "its Trial request is still due for the next Pick")
	})

	t.Run("502 when only suspect Backends are left", func(t *testing.T) {
		suspect := newRecordingBackend(t)
		balancer := NewBalancer(balancerConfig(config.LeastResponseTimeType, alwaysAlive, refusedAddress(t), suspect.address()), nil, proxy.NewProxyClient)
		defer balancer.Shutdown() //nolint:errcheck
		backendsOf(balancer)[0].Proxy.ExpireRecentResponseTime()
		backendsOf(balancer)[1].Proxy.ExpireRecentResponseTime()

		ctx := mocks.RequestFrom("10.0.0.1")
		balancer.Serve()(ctx)

		assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode())
		assert.Empty(t, suspect.servedRequests())
	})
}

func streamingBalancerConfig(streaming bool, probe types.IsHostAlive, addresses ...string) *config.Config {
	cfg := withProxyTimeout(balancerConfig(config.RoundRobinType, probe, addresses...), time.Second)
	for i := range cfg.Backends {
		cfg.Backends[i].Streaming = streaming
		cfg.Backends[i].StreamIdleTimeout = time.Minute
	}
	return cfg
}

func TestAPOSTWhoseBackendRefusesIsAnsweredByAnotherOnEveryListenerStack(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		answering := newRecordingBackend(t)
		balancer := NewBalancer(streamingBalancerConfig(streaming, alwaysAlive, refusedAddress(t), answering.address()), nil, proxy.NewProxyClient)
		t.Cleanup(func() { _ = balancer.Shutdown() })
		divisorFrontend := startFrontend(t, balancer)

		const requestCount = 4
		for request := range requestCount {
			assert.Equal(t, http.StatusOK, postBodyStatus(t, divisorFrontend, "/", "order "+strconv.Itoa(request)))
		}

		served := answering.servedRequests()
		require.Len(t, served, requestCount)
		for request, servedRequest := range served {
			assert.Equal(t, "order "+strconv.Itoa(request), servedRequest.body, "the body reached the answering Backend whole")
		}
		assert.Positive(t, requestCountOf(balancer, 0), "round-robin sent some to the refused Backend first")
	})
}

// A stopped Backend leaves divisor holding dead pooled connections: the POST that takes one fails, and closes the
// rest, so every later POST routed there dials, is refused and is Retried.
func TestAfterAStoppedBackendsFirstFailedPOSTTheRestAreAnsweredByAnother(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		stopping, answering := newPooledConnectionsBackend(t), newRecordingBackend(t)
		probes := &mocks.ProbeTable{}
		balancer := NewBalancer(streamingBalancerConfig(streaming, probes.Probe, stopping.address(), answering.address()), nil, proxy.NewProxyClient)
		t.Cleanup(func() { _ = balancer.Shutdown() })
		probes.SetAlive(backendsOf(balancer)[1], false)
		probeAllBackends(balancer)
		stopping.warmPooledConnections(t, balancer.Serve(), warmedConnectionCount)
		probes.SetAlive(backendsOf(balancer)[1], true)
		probeAllBackends(balancer)
		divisorFrontend := startFrontend(t, balancer)
		stopping.server.Close()

		const postCount = 2 * warmedConnectionCount
		statuses := map[int]int{}
		for range postCount {
			statuses[postStatus(t, divisorFrontend, "/")]++
		}

		assert.Equal(t, map[int]int{http.StatusOK: postCount - 1, http.StatusBadGateway: 1}, statuses,
			"only the POST that took a dead connection failed")
		assert.Len(t, answering.servedRequests(), postCount-1)
		retriedPOSTs := requestCountOf(balancer, 0) - warmedConnectionCount - 1
		assert.Positive(t, retriedPOSTs)
		assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1, types.ConnectionFailure: retriedPOSTs}, failuresOf(balancer))
		assert.True(t, balancer.Stats()[0].IsHostAlive, "only a Probe moves a Backend to Down")
	})
}

func observeAccessLog(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	accessLogCore, accessLog := observer.New(zapcore.InfoLevel)
	t.Cleanup(logger.ReplaceAccessLogger(zap.New(accessLogCore)))
	return accessLog
}

func TestARetriedRequestWritesOneAccessLogLineNamingTheAnsweringBackend(t *testing.T) {
	refused, answering := refusedAddress(t), newRecordingBackend(t)
	balancer := NewBalancer(balancerConfig(config.RoundRobinType, alwaysAlive, refused, answering.address()), nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	accessLog := observeAccessLog(t)

	retriedOnce(t, balancer, "")

	lines := accessLog.All()
	retriedLine := lines[len(lines)-1].ContextMap()
	assert.Len(t, lines, len(answering.servedRequests()), "one line per client request")
	assert.Equal(t, answering.address(), retriedLine["backend"])
	assert.Equal(t, uint64(len(answering.servedRequests())), retriedLine["request_seq"], "the answering Backend's Request sequence number")
	assert.Equal(t, int64(fasthttp.StatusOK), retriedLine["status"])
	assert.Equal(t, []any{refused}, retriedLine["failed_backends"])
	for _, line := range lines[:len(lines)-1] {
		assert.NotContains(t, line.ContextMap(), "failed_backends", "a request answered on its first Attempt")
	}
}

func TestAccessLogListsEveryFailedBackendInAttemptOrder(t *testing.T) {
	firstRefused, secondRefused, thirdRefused := refusedAddress(t), refusedAddress(t), refusedAddress(t)
	answering := newRecordingBackend(t)
	// round-robin's first request takes Backend 1, then its Retries take their own turns over the untried ones: 2, then 0.
	tests := []struct {
		name                   string
		addresses              []string
		wantStatus             int
		wantLastAttemptBackend string
	}{
		{"answered on the third Attempt", []string{answering.address(), firstRefused, secondRefused}, fasthttp.StatusOK, answering.address()},
		{"every Attempt failed", []string{thirdRefused, firstRefused, secondRefused}, fasthttp.StatusBadGateway, thirdRefused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			balancer := NewBalancer(balancerConfig(config.RoundRobinType, alwaysAlive, tt.addresses...), nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck
			accessLog := observeAccessLog(t)

			ctx := mocks.RequestFrom("10.0.0.7")
			balancer.Serve()(ctx)

			require.Equal(t, tt.wantStatus, ctx.Response.StatusCode())
			require.Equal(t, 1, accessLog.Len(), "one line per client request, however many Attempts it took")
			line := accessLog.All()[0].ContextMap()
			assert.Equal(t, tt.wantLastAttemptBackend, line["backend"])
			assert.Equal(t, uint64(1), line["request_seq"], "the last Attempt's Request sequence number at its Backend")
			assert.Equal(t, []any{firstRefused, secondRefused}, line["failed_backends"], "the earlier failed Attempts, in Attempt order")
			assert.Equal(t, int64(tt.wantStatus), line["status"])
		})
	}
}
