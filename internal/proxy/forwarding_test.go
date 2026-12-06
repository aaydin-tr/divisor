package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/middleware"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/trustedproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests here send a real request through divisor on each listener stack and assert what the Backend received
// (ADR 0013).

// receivedRequest is what a recording Backend saw of one request.
type receivedRequest struct {
	host   string
	header http.Header
}

// newRecordingBackend answers 200 and sends each request it served on the returned channel.
func newRecordingBackend(t *testing.T) (address string, receivedRequests <-chan receivedRequest) {
	t.Helper()
	received := make(chan receivedRequest, 8)
	address = newBackend(t, func(_ http.ResponseWriter, r *http.Request) {
		received <- receivedRequest{host: r.Host, header: r.Header.Clone()}
	})
	return address, received
}

func receivedWithin(t *testing.T, receivedRequests <-chan receivedRequest) receivedRequest {
	t.Helper()
	select {
	case request := <-receivedRequests:
		return request
	case <-time.After(waitLimit):
		t.Fatalf("the Backend received nothing within %v", waitLimit)
		return receivedRequest{}
	}
}

func newForwardingTestProxy(backendAddress string, streaming bool, preparation ClientRequestPreparation, middlewares ...middleware.Middleware) *testProxy {
	return newTestProxyWithPreparation(&config.Backend{
		Url:               backendAddress,
		ProxyTimeout:      time.Second,
		Streaming:         streaming,
		StreamIdleTimeout: time.Minute,
	}, preparation, createTestExecutor(middlewares))
}

// sendWithHost sends a GET through f with host as its Host (on HTTP/2, its :authority) and asserts a 200.
func sendWithHost(t *testing.T, f frontend, host string) {
	t.Helper()
	sendWithHostAndHeaders(t, f, host, nil)
}

// sendWithHostAndHeaders is sendWithHost with header's lines added, a repeated value as a line of its own.
func sendWithHostAndHeaders(t *testing.T, f frontend, host string, header http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+"/path", nil)
	require.NoError(t, err)
	req.Host = host
	for name, values := range header {
		req.Header[name] = values
	}
	res, err := within(t, waitLimit, func() (*http.Response, error) { return f.client.Do(req) })
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
}

func TestTheBackendReceivesTheClientsHost(t *testing.T) {
	onBothStreamingValues(t, func(t *testing.T, streaming bool) {
		onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
			backendAddress, receivedRequests := newRecordingBackend(t)
			proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, streaming, ClientRequestPreparation{}))

			for _, clientHost := range []string{"app.example", "app.example:8443"} {
				sendWithHost(t, proxyFrontend, clientHost)
				assert.Equal(t, clientHost, receivedWithin(t, receivedRequests).host, "the connection still went to the Backend")
			}
		})
	})
}

func TestUnderHostHeaderBackendTheBackendReceivesItsOwnAddress(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{SendBackendAddressAsHost: true}))

		sendWithHost(t, proxyFrontend, "app.example:8443")
		assert.Equal(t, backendAddress, receivedWithin(t, receivedRequests).host)
	})
}

// sendHTTP10RequestWithoutHost writes the request no Go client sends straight to a fasthttp frontend and returns the
// whole answer.
func sendHTTP10RequestWithoutHost(t *testing.T, fasthttpFrontend frontend) (answer string) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(fasthttpFrontend.url, "http://"))
	require.NoError(t, err)
	_, err = conn.Write([]byte("GET /path HTTP/1.0\r\n\r\n"))
	require.NoError(t, err)
	answerBytes, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return string(answerBytes)
}

func TestARequestWithoutHostReachesTheBackendWithItsAddress(t *testing.T) {
	for _, preparation := range []ClientRequestPreparation{{}, {SendBackendAddressAsHost: true}} {
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := newFasthttpFrontend(t, newForwardingTestProxy(backendAddress, false, preparation), noWriteTimeout)

		answer := sendHTTP10RequestWithoutHost(t, proxyFrontend)
		assert.True(t, strings.HasPrefix(answer, "HTTP/1.0 200"), "answered: %q", answer)
		received := receivedWithin(t, receivedRequests)
		assert.Equal(t, backendAddress, received.host, "send the Backend address as Host: %v", preparation.SendBackendAddressAsHost)
		assert.Empty(t, received.header.Values("X-Forwarded-Host"), "no invented hostname")
		assert.Equal(t, []string{"http"}, received.header.Values("X-Forwarded-Proto"))
	}
}

func TestOnRequestReadsTheClientsHostEveryWay(t *testing.T) {
	recordHostReads := &mockMiddleware{onRequestFunc: func(ctx *middleware.Context) error {
		ctx.Request.Header.Set("X-Request-Host", string(ctx.Request.Host()))
		ctx.Request.Header.Set("X-Header-Host", string(ctx.Request.Header.Host()))
		ctx.Request.Header.Set("X-Ctx-Host", string(ctx.Host()))
		ctx.Request.Header.Set("X-Uri-Host", string(ctx.URI().Host()))
		return nil
	}}
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{}, recordHostReads))

		sendWithHost(t, proxyFrontend, "app.example:8443")
		received := receivedWithin(t, receivedRequests)
		for _, read := range []string{"X-Request-Host", "X-Header-Host", "X-Ctx-Host", "X-Uri-Host"} {
			assert.Equal(t, "app.example:8443", received.header.Get(read), read)
		}
	})
}

// middlewareHostSetters are the ways a Middleware can set Host: the URI's host or the header (fasthttp_host_test.go).
var middlewareHostSetters = []struct {
	name    string
	setHost func(ctx *middleware.Context, host string)
}{
	{"Request.SetHost", func(ctx *middleware.Context, host string) { ctx.Request.SetHost(host) }},
	{"Header.SetHost", func(ctx *middleware.Context, host string) { ctx.Request.Header.SetHost(host) }},
	{"URI().SetHost", func(ctx *middleware.Context, host string) { ctx.URI().SetHost(host) }},
}

func onRequestSettingHost(setHost func(ctx *middleware.Context, host string), host string) *mockMiddleware {
	return &mockMiddleware{onRequestFunc: func(ctx *middleware.Context) error {
		setHost(ctx, host)
		return nil
	}}
}

func TestAHostSetByOnRequestIsTheOneTheBackendReceives(t *testing.T) {
	for _, setter := range middlewareHostSetters {
		t.Run(setter.name, func(t *testing.T) {
			rewriteHost := onRequestSettingHost(setter.setHost, "rewritten.example")
			onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
				backendAddress, receivedRequests := newRecordingBackend(t)
				proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{}, rewriteHost))

				sendWithHost(t, proxyFrontend, "app.example:8443")
				assert.Equal(t, "rewritten.example", receivedWithin(t, receivedRequests).host)
			})
		})
	}
}

func TestUnderHostHeaderBackendOnRequestSeesAndSetsHostAsBefore(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		hostAtOnRequest := make(chan string, 1)
		rewriteHost := &mockMiddleware{onRequestFunc: func(ctx *middleware.Context) error {
			hostAtOnRequest <- string(ctx.Request.Host())
			ctx.Request.SetHost("rewritten.example")
			return nil
		}}
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{SendBackendAddressAsHost: true}, rewriteHost))

		sendWithHost(t, proxyFrontend, "app.example:8443")
		assert.Equal(t, backendAddress, <-hostAtOnRequest, "OnRequest sees the picked Backend as Host")
		assert.Equal(t, "rewritten.example", receivedWithin(t, receivedRequests).host)
	})
}

func TestXForwardedProtoIsTheSchemeDivisorWasStartedWithOnEveryListenerStack(t *testing.T) {
	for _, servesTLS := range []bool{false, true} {
		expectedProto := map[bool]string{false: "http", true: "https"}[servesTLS]
		t.Run(expectedProto, func(t *testing.T) {
			onBothStreamingValues(t, func(t *testing.T, streaming bool) {
				onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
					backendAddress, receivedRequests := newRecordingBackend(t)
					proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, streaming, ClientRequestPreparation{ServesTLS: servesTLS}))

					sendWithHost(t, proxyFrontend, "app.example")
					assert.Equal(t, []string{expectedProto}, receivedWithin(t, receivedRequests).header.Values("X-Forwarded-Proto"),
						"a constant, whatever the connection the request came on")
				})
			})
		})
	}
}

func TestXForwardedHostIsTheClientsHostUnderEitherHostHeader(t *testing.T) {
	for _, preparation := range []ClientRequestPreparation{{}, {SendBackendAddressAsHost: true}} {
		t.Run(fmt.Sprintf("send the Backend address as Host: %v", preparation.SendBackendAddressAsHost), func(t *testing.T) {
			onBothStreamingValues(t, func(t *testing.T, streaming bool) {
				onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
					backendAddress, receivedRequests := newRecordingBackend(t)
					proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, streaming, preparation))

					for _, clientHost := range []string{"app.example", "app.example:8443"} {
						sendWithHost(t, proxyFrontend, clientHost)
						received := receivedWithin(t, receivedRequests)
						assert.Equal(t, []string{clientHost}, received.header.Values("X-Forwarded-Host"))
						assert.Equal(t, []string{"127.0.0.1"}, received.header.Values("X-Forwarded-For"))
					}
				})
			})
		})
	}
}

func TestClientSentForwardingHeadersNeverReachTheBackend(t *testing.T) {
	sentByTheClient := map[string]http.Header{
		"one line each": {
			"X-Forwarded-Proto":  {"https"},
			"X-Forwarded-Host":   {"evil.example"},
			"X-Forwarded-Port":   {"443"},
			"Forwarded":          {"for=203.0.113.9;proto=https;host=evil.example"},
			"X-Forwarded-Ssl":    {"on"},
			"X-Forwarded-Scheme": {"https"},
			"X-Forwarded-For":    {"203.0.113.9"},
		},
		"repeated lines": {
			"X-Forwarded-Proto": {"https", "https"},
			"X-Forwarded-Host":  {"evil.example", "evil.example"},
			"X-Forwarded-Port":  {"443", "8443"},
			"Forwarded":         {"for=203.0.113.9", "proto=https"},
			"X-Forwarded-For":   {"203.0.113.9"},
		},
		"spelled with underscores, which CGI-style Backends read as the same header": {
			"X_Forwarded_Proto":  {"https"},
			"X-Forwarded_host":   {"evil.example"},
			"x_FORWARDED-port":   {"443"},
			"X_Forwarded_Ssl":    {"on"},
			"x-forwarded_SCHEME": {"https"},
			"X-Forwarded-For":    {"203.0.113.9"},
		},
		"any other X-Forwarded-* and the other scheme headers, an unrelated header kept": {
			"X-Forwarded-Prefix":      {"/evil"},
			"x_forwarded_prefix":      {"/evil"},
			"X-Forwarded-Protocol":    {"ssl"},
			"X-Forwarded-Client-Cert": {"Hash=forged"},
			"Front-End-Https":         {"on"},
			"X_Url_Scheme":            {"https"},
			"X_Forwarded_For":         {"198.51.100.7"},
			"X-Forwarded-For":         {"203.0.113.9"},
			"X-Request-Id":            {"kept"},
		},
	}
	for name, clientHeaders := range sentByTheClient {
		t.Run(name, func(t *testing.T) {
			onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
				backendAddress, receivedRequests := newRecordingBackend(t)
				proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{}))

				sendWithHostAndHeaders(t, proxyFrontend, "app.example", clientHeaders)
				received := receivedWithin(t, receivedRequests)
				assert.Equal(t, []string{"http"}, received.header.Values("X-Forwarded-Proto"))
				assert.Equal(t, []string{"app.example"}, received.header.Values("X-Forwarded-Host"))
				assert.Empty(t, received.header.Values("X-Forwarded-Port"))
				assert.Empty(t, received.header.Values("Forwarded"))
				assert.Empty(t, received.header.Values("X-Forwarded-Ssl"))
				assert.Empty(t, received.header.Values("X-Forwarded-Scheme"))
				assert.Equal(t, []string{"203.0.113.9, 127.0.0.1"}, received.header.Values("X-Forwarded-For"), "a client's chain is appended to, as before")
				assert.Equal(t, clientHeaders.Values("X-Request-Id"), received.header.Values("X-Request-Id"), "a header that is not a Forwarding header passes")
				for receivedName := range received.header {
					readAsHyphens := strings.ToUpper(strings.ReplaceAll(receivedName, "_", "-"))
					if strings.HasPrefix(readAsHyphens, "X-FORWARDED-") {
						assert.Contains(t, []string{"X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-For"}, receivedName, "only divisor's own and the X-Forwarded-For chain")
					}
					assert.NotContains(t, []string{"FORWARDED", "FRONT-END-HTTPS", "X-URL-SCHEME"}, readAsHyphens, receivedName)
				}
			})
		})
	}
}

func TestNominatingTheForwardingHeadersInConnectionCannotRemoveDivisorsValues(t *testing.T) {
	for _, stack := range listenerStacks {
		if stack.name == "net/http HTTP/2" {
			continue // HTTP/2 forbids a Connection header (RFC 9113 §8.2.2)
		}
		t.Run(stack.name, func(t *testing.T) {
			backendAddress, receivedRequests := newRecordingBackend(t)
			proxyFrontend := stack.startFrontendServing(t, reverseProxyThrough(newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{})), noWriteTimeout)

			sendWithHostAndHeaders(t, proxyFrontend, "app.example", http.Header{
				"Connection":        {"X-Forwarded-Proto, X-Forwarded-Host, X-Forwarded-Port, Forwarded"},
				"X-Forwarded-Proto": {"https"},
				"X-Forwarded-Host":  {"evil.example"},
				"X-Forwarded-Port":  {"443"},
				"Forwarded":         {"proto=https"},
			})
			received := receivedWithin(t, receivedRequests)
			assert.Equal(t, []string{"http"}, received.header.Values("X-Forwarded-Proto"))
			assert.Equal(t, []string{"app.example"}, received.header.Values("X-Forwarded-Host"))
			assert.Empty(t, received.header.Values("X-Forwarded-Port"))
			assert.Empty(t, received.header.Values("Forwarded"))
		})
	}
}

func everyForwardedProto(received receivedRequest) string {
	return strings.Join(received.header.Values("X-Forwarded-Proto"), ", ")
}

func hostOf(received receivedRequest) string { return received.host }

func TestACustomHeaderWinsOverAForwardingHeaderOrHostOfTheSameName(t *testing.T) {
	mappings := []struct {
		name          string
		customHeaders map[string]string
		receivedValue func(received receivedRequest) string
		expectedValue string
	}{
		{"X-Forwarded-Proto: $remote_addr", map[string]string{"X-Forwarded-Proto": "$remote_addr"}, everyForwardedProto, "127.0.0.1"},
		{"Host: $remote_addr", map[string]string{"Host": "$remote_addr"}, hostOf, "127.0.0.1"},
		{"host: $incremental", map[string]string{"host": "$incremental"}, hostOf, "1"},
	}
	for _, mapping := range mappings {
		for _, sendBackendAddressAsHost := range []bool{false, true} {
			preparation := ClientRequestPreparation{CustomHeaders: mapping.customHeaders, SendBackendAddressAsHost: sendBackendAddressAsHost}
			t.Run(fmt.Sprintf("%s, send the Backend address as Host: %v", mapping.name, sendBackendAddressAsHost), func(t *testing.T) {
				onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
					backendAddress, receivedRequests := newRecordingBackend(t)
					proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, preparation))

					sendWithHost(t, proxyFrontend, "app.example")
					assert.Equal(t, mapping.expectedValue, mapping.receivedValue(receivedWithin(t, receivedRequests)))
				})
			})
		}
	}
}

func TestACustomHostMappingWinsOnARequestWithoutHost(t *testing.T) {
	for _, sendBackendAddressAsHost := range []bool{false, true} {
		preparation := ClientRequestPreparation{CustomHeaders: map[string]string{"Host": "$remote_addr"}, SendBackendAddressAsHost: sendBackendAddressAsHost}
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := newFasthttpFrontend(t, newForwardingTestProxy(backendAddress, false, preparation), noWriteTimeout)

		sendHTTP10RequestWithoutHost(t, proxyFrontend)
		assert.Equal(t, "127.0.0.1", receivedWithin(t, receivedRequests).host, "send the Backend address as Host: %v", sendBackendAddressAsHost)
	}
}

func TestAHostSetByOnRequestWinsOverACustomHostMapping(t *testing.T) {
	for _, setter := range middlewareHostSetters {
		for _, sendBackendAddressAsHost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, send the Backend address as Host: %v", setter.name, sendBackendAddressAsHost), func(t *testing.T) {
				rewriteHost := onRequestSettingHost(setter.setHost, "rewritten.example")
				preparation := ClientRequestPreparation{CustomHeaders: map[string]string{"Host": "$remote_addr"}, SendBackendAddressAsHost: sendBackendAddressAsHost}
				onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
					backendAddress, receivedRequests := newRecordingBackend(t)
					proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, preparation, rewriteHost))

					sendWithHost(t, proxyFrontend, "app.example")
					assert.Equal(t, "rewritten.example", receivedWithin(t, receivedRequests).host)
				})
			})
		}
	}
}

func TestOnRequestSeesTheForwardingHeadersAsTheBackendWillAndItsOwnReachTheBackend(t *testing.T) {
	recordAndSetForwardingHeaders := &mockMiddleware{onRequestFunc: func(ctx *middleware.Context) error {
		ctx.Request.Header.Set("X-Proto-At-OnRequest", string(ctx.Request.Header.Peek("X-Forwarded-Proto")))
		ctx.Request.Header.Set("X-Host-At-OnRequest", string(ctx.Request.Header.Peek("X-Forwarded-Host")))
		ctx.Request.Header.Set("X-Port-At-OnRequest", string(ctx.Request.Header.Peek("X-Forwarded-Port")))
		ctx.Request.Header.Set("X-Forwarded-Host", "public.example")
		ctx.Request.Header.Set("X-Forwarded-Port", "8443")
		return nil
	}}
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, ClientRequestPreparation{ServesTLS: true}, recordAndSetForwardingHeaders))

		sendWithHostAndHeaders(t, proxyFrontend, "app.example", http.Header{"X-Forwarded-Port": {"443"}})
		received := receivedWithin(t, receivedRequests)
		assert.Equal(t, "https", received.header.Get("X-Proto-At-OnRequest"))
		assert.Equal(t, "app.example", received.header.Get("X-Host-At-OnRequest"))
		assert.Empty(t, received.header.Get("X-Port-At-OnRequest"), "the client's was already deleted")
		assert.Equal(t, []string{"public.example"}, received.header.Values("X-Forwarded-Host"))
		assert.Equal(t, []string{"8443"}, received.header.Values("X-Forwarded-Port"))
		assert.Equal(t, []string{"https"}, received.header.Values("X-Forwarded-Proto"))
	})
}

// The test client connects from loopback on every listener stack, so these lists make it a Trusted proxy or not.
func preparationTrusting(t *testing.T, entries ...string) ClientRequestPreparation {
	t.Helper()
	trustedProxies, err := trustedproxy.Parse(entries)
	require.NoError(t, err)
	return ClientRequestPreparation{TrustedProxies: trustedProxies}
}

func trustingTheLoopbackClient(t *testing.T) ClientRequestPreparation {
	return preparationTrusting(t, "127.0.0.0/8", "::1")
}

func TestATrustedProxysForwardingHeadersReachTheBackendByteForByte(t *testing.T) {
	sentByTheTrustedProxy := map[string]http.Header{
		"one line each, a comma-separated chain included": {
			"X-Forwarded-Proto":  {"https"},
			"X-Forwarded-Host":   {"App.Example:8443"},
			"X-Forwarded-Port":   {"8443"},
			"Forwarded":          {`for=203.0.113.9;proto=https;host="App.Example:8443", for="[2001:db8::7]";proto=http`},
			"X-Forwarded-Ssl":    {"on"},
			"X-Forwarded-Scheme": {"https"},
			"X-Forwarded-Prefix": {"/app"},
			"Front-End-Https":    {"on"},
		},
		"repeated lines": {
			"X-Forwarded-Proto": {"https", "http"},
			"X-Forwarded-Host":  {"app.example", "lb.internal"},
			"X-Forwarded-Port":  {"443", "8443"},
			"Forwarded":         {"for=203.0.113.9", "proto=https"},
		},
		"an empty line before a non-empty one": {
			"X-Forwarded-Proto": {"", "https"},
			"X-Forwarded-Host":  {"", "public.example"},
		},
		"spelled with underscores": {
			"X_Forwarded_Proto": {"https"},
			"X-Forwarded_host":  {"public.example"},
		},
	}
	for name, proxyHeaders := range sentByTheTrustedProxy {
		t.Run(name, func(t *testing.T) {
			onBothStreamingValues(t, func(t *testing.T, streaming bool) {
				onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
					backendAddress, receivedRequests := newRecordingBackend(t)
					proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, streaming, trustingTheLoopbackClient(t)))

					sendWithHostAndHeaders(t, proxyFrontend, "lb-to-divisor.internal", proxyHeaders)
					received := receivedWithin(t, receivedRequests)
					for headerName, sentValues := range proxyHeaders {
						assert.Equal(t, sentValues, received.header.Values(headerName), headerName)
					}
					assert.Equal(t, "lb-to-divisor.internal", received.host)
				})
			})
		})
	}
}

func TestATrustedProxyThatSentNoXForwardedProtoOrHostGetsDivisorsEachOnItsOwn(t *testing.T) {
	tests := []struct {
		name          string
		sent          http.Header
		expectedProto string
		expectedHost  string
	}{
		{"only X-Forwarded-Proto", http.Header{"X-Forwarded-Proto": {"https"}}, "https", "app.example"},
		{"only X-Forwarded-Host", http.Header{"X-Forwarded-Host": {"public.example"}}, "http", "public.example"},
		{"neither", http.Header{"X-Forwarded-Port": {"443"}}, "http", "app.example"},
		{"both empty, which tell the Backend nothing", http.Header{"X-Forwarded-Proto": {""}, "X-Forwarded-Host": {""}}, "http", "app.example"},
		{"every line empty", http.Header{"X-Forwarded-Proto": {"", ""}, "X-Forwarded-Host": {"", ""}}, "http", "app.example"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
				backendAddress, receivedRequests := newRecordingBackend(t)
				proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, trustingTheLoopbackClient(t)))

				sendWithHostAndHeaders(t, proxyFrontend, "app.example", test.sent)
				received := receivedWithin(t, receivedRequests)
				assert.Equal(t, []string{test.expectedProto}, received.header.Values("X-Forwarded-Proto"))
				assert.Equal(t, []string{test.expectedHost}, received.header.Values("X-Forwarded-Host"))
				assert.Equal(t, test.sent.Values("X-Forwarded-Port"), received.header.Values("X-Forwarded-Port"))
			})
		})
	}
}

func TestAPeerOutsideTheTrustedProxiesIsTreatedAsAClient(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		backendAddress, receivedRequests := newRecordingBackend(t)
		proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, preparationTrusting(t, "10.0.0.0/8", "128.0.0.1", "::2")))

		sendWithHostAndHeaders(t, proxyFrontend, "app.example", http.Header{
			"X-Forwarded-Proto": {"https"},
			"X-Forwarded-Host":  {"evil.example"},
			"X-Forwarded-Port":  {"443"},
			"Forwarded":         {"for=203.0.113.9;proto=https"},
		})
		received := receivedWithin(t, receivedRequests)
		assert.Equal(t, []string{"http"}, received.header.Values("X-Forwarded-Proto"))
		assert.Equal(t, []string{"app.example"}, received.header.Values("X-Forwarded-Host"))
		assert.Empty(t, received.header.Values("X-Forwarded-Port"))
		assert.Empty(t, received.header.Values("Forwarded"))
	})
}

func TestBehindATrustedProxyTheClientIPIsStillTheTCPPeer(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		observed := observeAccessLog(t)
		backendAddress, receivedRequests := newRecordingBackend(t)
		preparation := trustingTheLoopbackClient(t)
		preparation.CustomHeaders = map[string]string{"X-Client-Ip": "$remote_addr"}
		proxyFrontend := startFrontend(t, newForwardingTestProxy(backendAddress, false, preparation))

		sendWithHostAndHeaders(t, proxyFrontend, "app.example", http.Header{
			"X-Forwarded-For": {"203.0.113.9"},
			"Forwarded":       {"for=203.0.113.9"},
		})
		received := receivedWithin(t, receivedRequests)
		assert.Equal(t, []string{"203.0.113.9, 127.0.0.1"}, received.header.Values("X-Forwarded-For"))
		assert.Equal(t, []string{"127.0.0.1"}, received.header.Values("X-Client-Ip"))
		assert.Equal(t, "127.0.0.1", requireAccessLoggedOnce(t, observed, backendAddress)["client_ip"])
	})
}
