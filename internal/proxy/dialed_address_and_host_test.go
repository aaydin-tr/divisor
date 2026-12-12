package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/middleware"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// A name nothing resolves: a proxy client that dialed its Host instead of its dialed address would fail.
const hostNeverDialed = "app.invalid:8080"

func newTestProxyDialing(dialedAddress, hostPerAttempt string, preparation ClientRequestPreparation, middlewares ...middleware.Middleware) *testProxy {
	backend := &config.Backend{Url: hostPerAttempt, ProxyTimeout: time.Second}
	return &testProxy{
		ProxyClient:    NewProxyClient(backend, dialedAddress, preparation.CustomHeaders).(*ProxyClient),
		clientRequests: NewClientRequestHandler(preparation, createTestExecutor(middlewares)),
	}
}

func TestUnderHostHeaderBackendABackendReceivesItsHostNotTheAddressDivisorDialed(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		hostAtOnRequest := make(chan string, 1)
		readHost := &mockMiddleware{onRequestFunc: func(ctx *middleware.Context) error {
			hostAtOnRequest <- string(ctx.Request.Host())
			return nil
		}}
		dialedAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := startFrontend(t, newTestProxyDialing(dialedAddress, hostNeverDialed, ClientRequestPreparation{SendBackendAddressAsHost: true}, readHost))

		sendWithHost(t, proxyFrontend, "app.example:8443")
		assert.Equal(t, hostNeverDialed, receivedWithin(t, receivedRequests).host)
		assert.Equal(t, hostNeverDialed, <-hostAtOnRequest, "OnRequest sees the Host the Backend will receive")
	})
}

func TestARequestWithoutHostReachesABackendDialedAtAnotherAddressWithItsHost(t *testing.T) {
	dialedAddress, receivedRequests := newRecordingBackend(t)
	proxyFrontend := newFasthttpFrontend(t, newTestProxyDialing(dialedAddress, hostNeverDialed, ClientRequestPreparation{}), noWriteTimeout)

	answer := sendHTTP10RequestWithoutHost(t, proxyFrontend)
	assert.True(t, strings.HasPrefix(answer, "HTTP/1.0 200"), "answered: %q", answer)
	assert.Equal(t, hostNeverDialed, receivedWithin(t, receivedRequests).host)
}

func TestTheHostOfABackendDialedAtAnotherAddressNeverReplacesAHostThatIsOncePerClientRequest(t *testing.T) {
	hostFromCustomHeaders := map[string]string{"Host": "$remote_addr"}
	tests := []struct {
		name         string
		preparation  ClientRequestPreparation
		onRequest    []middleware.Middleware
		expectedHost string
	}{
		{"the client's Host under host_header: client", ClientRequestPreparation{}, nil, "app.example:8443"},
		{"a Host set by OnRequest under host_header: client", ClientRequestPreparation{},
			[]middleware.Middleware{onRequestSettingHost(func(ctx *middleware.Context, host string) { ctx.Request.SetHost(host) }, "rewritten.example")}, "rewritten.example"},
		{"a Host set by OnRequest under host_header: backend", ClientRequestPreparation{SendBackendAddressAsHost: true},
			[]middleware.Middleware{onRequestSettingHost(func(ctx *middleware.Context, host string) { ctx.Request.SetHost(host) }, "rewritten.example")}, "rewritten.example"},
		{"a custom_headers Host under host_header: client", ClientRequestPreparation{CustomHeaders: hostFromCustomHeaders}, nil, "127.0.0.1"},
		{"a custom_headers Host under host_header: backend", ClientRequestPreparation{CustomHeaders: hostFromCustomHeaders, SendBackendAddressAsHost: true}, nil, "127.0.0.1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
				dialedAddress, receivedRequests := newRecordingBackend(t)
				proxyFrontend := startFrontend(t, newTestProxyDialing(dialedAddress, hostNeverDialed, test.preparation, test.onRequest...))

				sendWithHost(t, proxyFrontend, "app.example:8443")
				assert.Equal(t, test.expectedHost, receivedWithin(t, receivedRequests).host)
			})
		})
	}
}

func TestARetrySendsTheHostOfTheBackendItGoesToWhateverAddressesWereDialed(t *testing.T) {
	const hostOfAnotherBackendEntry = "other.invalid:9090"
	settingHost := onRequestSettingHost(func(ctx *middleware.Context, host string) { ctx.Request.SetHost(host) }, "rewritten.example")
	tests := []struct {
		name               string
		failedBackendsHost string
		onRequest          []middleware.Middleware
		expectedHost       string
	}{
		{"both Backends share a Host", hostNeverDialed, nil, hostNeverDialed},
		{"the failed Backend had another Host", hostOfAnotherBackendEntry, nil, hostNeverDialed},
		{"a Host set by OnRequest survives the Retry", hostOfAnotherBackendEntry, []middleware.Middleware{settingHost}, "rewritten.example"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			preparation := ClientRequestPreparation{SendBackendAddressAsHost: true}
			refusedDialedAddress := refusedAddress(t)
			refused := newTestProxyDialing(refusedDialedAddress, test.failedBackendsHost, preparation).ProxyClient
			answeringDialedAddress, receivedRequests := newRecordingBackend(t)
			answering := newTestProxyDialing(answeringDialedAddress, hostNeverDialed, preparation).ProxyClient
			observed := observeAccessLog(t)

			ctx := accessLogRequestCtx("GET", "http://app.example/")
			clientRequests := NewClientRequestHandler(preparation, createTestExecutor(test.onRequest))
			require.NoError(t, clientRequests.Serve(ctx, clientRequests.MakeClientIPTheRemoteAddress(ctx), refused, forwardRetryingAt(0, answering)))

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
			assert.Equal(t, test.expectedHost, receivedWithin(t, receivedRequests).host)
			fields := requireAccessLoggedOnce(t, observed, answeringDialedAddress)
			assert.Equal(t, []any{refusedDialedAddress}, fields["failed_backends"], "the Access log names the addresses divisor dialed")
			assert.Equal(t, uint64(1), fields["request_seq"])
		})
	}
}

func TestABackendIsNamedByItsDialedAddressNotItsHost(t *testing.T) {
	// A measurable sleep: a coarse clock reads a fast loopback answer as 0, an unmeasured Score.
	dialedAddress := newBackend(t, func(http.ResponseWriter, *http.Request) { time.Sleep(5 * time.Millisecond) })
	p := newTestProxyDialing(dialedAddress, hostNeverDialed, ClientRequestPreparation{CustomHeaders: map[string]string{"X-Request-Sequence": "$incremental"}})
	observed := observeAccessLog(t)

	for range 2 {
		ctx := accessLogRequestCtx("GET", "http://app.example/")
		require.NoError(t, p.serveClientRequest(ctx))
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	}

	assert.Equal(t, dialedAddress, p.Address())
	assert.Equal(t, hostNeverDialed, p.HostPerAttempt())
	assert.Equal(t, dialedAddress, p.Stat().Addr)
	assert.Equal(t, uint64(2), p.Stat().TotalReqCount)
	assert.Equal(t, dialedAddress, p.Metrics().Address)
	assert.Positive(t, p.RecentResponseTime(), "the Score is the dialed Backend's")
	lines := accessLogLinesFor(observed, dialedAddress)
	require.Len(t, lines, 2)
	assert.Equal(t, uint64(2), lines[1].ContextMap()["request_seq"])
}

func TestAFailedAttemptIsClassifiedAndLoggedByTheDialedAddress(t *testing.T) {
	refusedDialedAddress := refusedAddress(t)
	p := newTestProxyDialing(refusedDialedAddress, hostNeverDialed, ClientRequestPreparation{SendBackendAddressAsHost: true})
	observed := observeApplicationLog(t)

	ctx := accessLogRequestCtx("GET", "http://app.example/")
	_ = p.serveClientRequest(ctx)

	require.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode(), "a refused dial of the dialed address, not a failed lookup of the Host")
	lines := observed.FilterMessageSnippet("error when proxying the request: ").All()
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0].Message, refusedDialedAddress)
	assert.Equal(t, types.BackendFailureCounts{types.ConnectionFailure: 1}, p.Metrics().Failures)
}
