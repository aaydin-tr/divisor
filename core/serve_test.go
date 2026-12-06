package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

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

const hostAtOnRequestMiddleware = `
package mw

import "github.com/aaydin-tr/divisor/middleware"

type HostRecorder struct{}

func (m *HostRecorder) OnRequest(ctx *middleware.Context) error {
	ctx.Request.Header.Set("X-Host-At-OnRequest", string(ctx.Request.Host()))
	return nil
}

func (m *HostRecorder) OnResponse(ctx *middleware.Context, err error) error {
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &HostRecorder{}
}
`

// servedRequest is what a recording Backend saw of one request.
type servedRequest struct {
	method, body, host, hostAtOnRequest, sequence, requestID, requestIDAtOnRequest, clientAddress string
	forwardedFor, onRequestRuns                                                                   []string
}

// recordingBackend answers 200 and records the requests it served.
type recordingBackend struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []servedRequest
}

func newRecordingBackend(t *testing.T) *recordingBackend {
	t.Helper()
	backend := &recordingBackend{}
	backend.server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		backend.mu.Lock()
		defer backend.mu.Unlock()
		backend.requests = append(backend.requests, servedRequest{
			method:               r.Method,
			body:                 string(body),
			host:                 r.Host,
			hostAtOnRequest:      r.Header.Get("X-Host-At-OnRequest"),
			sequence:             r.Header.Get("X-Sequence"),
			requestID:            r.Header.Get("X-Request-Id"),
			requestIDAtOnRequest: r.Header.Get("X-Request-Id-At-OnRequest"),
			onRequestRuns:        r.Header.Values("X-Onrequest-Run"),
			clientAddress:        r.Header.Get("X-Client"),
			forwardedFor:         r.Header.Values("X-Forwarded-For"),
		})
	}))
	t.Cleanup(backend.server.Close)
	return backend
}

func (b *recordingBackend) address() string { return b.server.Listener.Addr().String() }

func (b *recordingBackend) servedRequests() []servedRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]servedRequest(nil), b.requests...)
}

func TestServeForwardsEachClientRequestToThePickedBackendOnce(t *testing.T) {
	first, second := newRecordingBackend(t), newRecordingBackend(t)
	cfg := balancerConfig(config.RoundRobinType, alwaysAlive, first.address(), second.address())
	cfg.CustomHeaders = map[string]string{"X-Sequence": "$incremental", "X-Request-Id": "$uuid", "X-Client": "$remote_addr"}
	middlewareExecutor, err := middleware.NewExecutor([]config.Middleware{{Name: "host-recorder", Code: hostAtOnRequestMiddleware}})
	require.NoError(t, err)
	balancer := NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	accessLogCore, accessLog := observer.New(zapcore.InfoLevel)
	t.Cleanup(logger.ReplaceAccessLogger(zap.New(accessLogCore)))

	const requestCount = 4
	serve := balancer.Serve()
	for range requestCount {
		ctx := mocks.RequestFrom("10.0.0.7")
		serve(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	}

	requestIDs := map[string]bool{}
	for _, backend := range []*recordingBackend{first, second} {
		served := backend.servedRequests()
		require.Len(t, served, requestCount/2, "round-robin shares the requests, each served once")
		for i, request := range served {
			assert.Equal(t, backend.address(), request.host, "Host is the Backend's address")
			assert.Equal(t, backend.address(), request.hostAtOnRequest, "OnRequest sees the picked Backend as Host")
			assert.Equal(t, []string{"10.0.0.7"}, request.forwardedFor, "the Client IP once")
			assert.Equal(t, "10.0.0.7", request.clientAddress)
			assert.Equal(t, []string{"1", "2"}[i], request.sequence, "$incremental is the Backend's own Request sequence number")
			assert.NotEmpty(t, request.requestID)
			requestIDs[request.requestID] = true
		}
	}
	assert.Len(t, requestIDs, requestCount, "one $uuid per client request")

	lines := accessLog.All()
	require.Len(t, lines, requestCount, "one Access log line per client request")
	sequenceByBackend := map[string][]uint64{}
	for _, line := range lines {
		fields := line.ContextMap()
		assert.Equal(t, int64(fasthttp.StatusOK), fields["status"])
		backendAddress, _ := fields["backend"].(string)
		sequence, _ := fields["request_seq"].(uint64)
		sequenceByBackend[backendAddress] = append(sequenceByBackend[backendAddress], sequence)
	}
	assert.Equal(t, map[string][]uint64{first.address(): {1, 2}, second.address(): {1, 2}}, sequenceByBackend)

	for i, backend := range backendsOf(balancer) {
		assert.Equal(t, uint64(requestCount/2), backend.Proxy.TotalRequestCount(), "Backend %d counts the requests routed to it", i)
	}
}
