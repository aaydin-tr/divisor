package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core"
	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// listenerStacksCarryingAHandshake are the listener stacks a WebSocket handshake can switch on; a stack joins the
// WebSocket tests by joining this list. The net/http stack's dial speaks no ALPN, so it serves HTTP/1.1.
var listenerStacksCarryingAHandshake = []listenerStack{fasthttpStack, fasthttpOverTLSStack, netHttpStack}

func onEveryListenerStackCarryingAHandshake(t *testing.T, testCase func(t *testing.T, stack listenerStack)) {
	for _, stack := range listenerStacksCarryingAHandshake {
		t.Run(stack.name, func(t *testing.T) { testCase(t, stack) })
	}
}

// Each wait below is a bound, not a pause: a passing test never waits for it.
const webSocketTestBound = 5 * time.Second

// rawBackend is a Backend the test speaks for byte by byte: it reads what divisor forwards and answers what the case
// needs, a 101 included.
type rawBackend struct {
	listener    net.Listener
	connections chan net.Conn
}

func startRawBackend(t *testing.T) *rawBackend {
	t.Helper()
	backend := &rawBackend{listener: localListener(t), connections: make(chan net.Conn, 16)}
	go func() {
		for {
			conn, err := backend.listener.Accept()
			if err != nil {
				return
			}
			backend.connections <- conn
		}
	}()
	t.Cleanup(func() {
		_ = backend.listener.Close()
		for {
			select {
			case conn := <-backend.connections:
				_ = conn.Close()
			default:
				return
			}
		}
	})
	return backend
}

func (b *rawBackend) address() string { return b.listener.Addr().String() }

// backendSide is one connection divisor opened to a rawBackend, and the request divisor sent on it.
type backendSide struct {
	conn    net.Conn
	reader  *bufio.Reader
	request *http.Request
}

// receiveRequest accepts divisor's next connection to the Backend and reads the request divisor forwards on it.
func (b *rawBackend) receiveRequest(t *testing.T) *backendSide {
	t.Helper()
	conn := receiveWithin(t, b.connections, "divisor to connect to the Backend")
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(webSocketTestBound)))
	reader := bufio.NewReader(conn)
	request, err := http.ReadRequest(reader)
	require.NoError(t, err, "reading the request divisor forwarded")
	return &backendSide{conn: conn, reader: reader, request: request}
}

// requireNoConnection fails if divisor opens a connection to the Backend within a short while.
func (b *rawBackend) requireNoConnection(t *testing.T) {
	t.Helper()
	select {
	case <-b.connections:
		t.Fatal("divisor connected to the Backend")
	case <-time.After(200 * time.Millisecond):
	}
}

const switchingProtocolsToWebSocket = "HTTP/1.1 101 Switching Protocols\r\n" +
	"Upgrade: websocket\r\n" +
	"Connection: Upgrade\r\n" +
	"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n" +
	"Sec-WebSocket-Protocol: chat\r\n\r\n"

func (s *backendSide) write(t *testing.T, bytesToSend string) {
	t.Helper()
	_, err := s.conn.Write([]byte(bytesToSend))
	require.NoError(t, err)
}

func (s *backendSide) readExactly(t *testing.T, byteCount int) string {
	t.Helper()
	return readExactly(t, s.reader, byteCount)
}

func (s *backendSide) requireClosedByDivisor(t *testing.T) {
	t.Helper()
	requireEndOfStream(t, s.reader, "the Backend connection")
}

func readExactly(t *testing.T, reader io.Reader, byteCount int) string {
	t.Helper()
	received := make([]byte, byteCount)
	_, err := io.ReadFull(reader, received)
	require.NoError(t, err)
	return string(received)
}

// requireEndOfStream reads until the connection ends; the reader's own deadline expiring means divisor kept it open.
func requireEndOfStream(t *testing.T, reader io.Reader, connection string) {
	t.Helper()
	extraBytes, err := io.ReadAll(reader)
	var netErr net.Error
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(), "divisor kept %s open", connection)
	assert.Empty(t, string(extraBytes), "bytes on %s before it closed", connection)
}

// divisorUnderTest is the started server in front of the load balancer and the real proxy clients.
type divisorUnderTest struct {
	address        string
	stack          listenerStack
	server         Server
	balancer       core.LoadBalancer
	backendsAlive  *atomic.Bool
	proxyClientsMu sync.Mutex
	proxyClients   map[string]proxy.IProxyClient
	applicationLog *observer.ObservedLogs
	configure      func(*config.Config)
}

// startDivisorInFrontOf serves backendAddresses round-robin, in order, behind stack. configure runs before the config
// is prepared; every Backend stays Alive until backendsAlive turns false, and the Probes never reach the Backends.
func startDivisorInFrontOf(t *testing.T, stack listenerStack, configure func(*config.Config), backendAddresses ...string) *divisorUnderTest {
	t.Helper()
	return startDivisorListeningOn(t, localListener(t), stack, configure, backendAddresses...)
}

// startDivisorListeningOn is startDivisorInFrontOf serving the client connections ln accepts.
func startDivisorListeningOn(t *testing.T, ln net.Listener, stack listenerStack, configure func(*config.Config), backendAddresses ...string) *divisorUnderTest {
	t.Helper()
	applicationLogCore, applicationLog := observer.New(zapcore.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(applicationLogCore)))

	divisor := &divisorUnderTest{stack: stack, backendsAlive: &atomic.Bool{}, proxyClients: map[string]proxy.IProxyClient{},
		applicationLog: applicationLog, configure: configure}
	divisor.backendsAlive.Store(true)
	cfg := divisor.prepareConfig(t, backendAddresses...)

	divisor.balancer = core.NewBalancer(cfg, middlewareExecutorOf(t, cfg), func(entryConfig *config.Backend, dialedAddress string, customHeaders map[string]string) proxy.IProxyClient {
		proxyClient := proxy.NewProxyClient(entryConfig, dialedAddress, customHeaders)
		divisor.proxyClientsMu.Lock()
		defer divisor.proxyClientsMu.Unlock()
		divisor.proxyClients[dialedAddress] = proxyClient
		return proxyClient
	})
	require.NotNil(t, divisor.balancer)
	t.Cleanup(func() { _ = divisor.balancer.Shutdown() })

	srv, _, err := Start(cfg, divisor.balancer, ln, getCertificateFor(t, cfg))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	divisor.server, divisor.address = srv, ln.Addr().String()
	return divisor
}

// prepareConfig is the config divisor starts with, or a Reload applies, for backendAddresses.
func (d *divisorUnderTest) prepareConfig(t *testing.T, backendAddresses ...string) *config.Config {
	t.Helper()
	cfg := d.stack.newConfig(t)
	for _, address := range backendAddresses {
		cfg.Backends = append(cfg.Backends, config.Backend{Url: address})
	}
	if d.configure != nil {
		d.configure(cfg)
	}
	require.NoError(t, cfg.PrepareConfig())
	cfg.HealthCheckerFunc = func(string, string, types.ExpectedProbeStatus) bool { return d.backendsAlive.Load() }
	return cfg
}

func (d *divisorUnderTest) proxyClientOf(t *testing.T, backendAddress string) proxy.IProxyClient {
	t.Helper()
	d.proxyClientsMu.Lock()
	defer d.proxyClientsMu.Unlock()
	proxyClient, built := d.proxyClients[backendAddress]
	require.True(t, built, "no proxy client was built for %s", backendAddress)
	return proxyClient
}

// clientSide is a raw client connection to divisor, over TLS where the stack serves it.
type clientSide struct {
	conn   net.Conn
	reader *bufio.Reader
}

func (d *divisorUnderTest) dial(t *testing.T) *clientSide {
	t.Helper()
	conn, err := d.stack.dial(d.address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(webSocketTestBound)))
	return &clientSide{conn: conn, reader: bufio.NewReader(conn)}
}

// sendRequest dials divisor and sends raw, a whole request and whatever follows it in the same write.
func (d *divisorUnderTest) sendRequest(t *testing.T, raw string) *clientSide {
	t.Helper()
	client := d.dial(t)
	client.write(t, raw)
	return client
}

const webSocketHandshakeHost = "chat.example.com"

// webSocketHandshake is a browser's handshake to /chat with the given header lines added, each ending in CRLF.
func webSocketHandshake(extraHeaderLines ...string) string {
	return "GET /chat HTTP/1.1\r\n" +
		"Host: " + webSocketHandshakeHost + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: chat, superchat\r\n" +
		strings.Join(extraHeaderLines, "") + "\r\n"
}

func (c *clientSide) write(t *testing.T, bytesToSend string) {
	t.Helper()
	_, err := c.conn.Write([]byte(bytesToSend))
	require.NoError(t, err)
}

func (c *clientSide) readResponse(t *testing.T) *http.Response {
	t.Helper()
	res, err := http.ReadResponse(c.reader, nil)
	require.NoError(t, err)
	return res
}

func (c *clientSide) readExactly(t *testing.T, byteCount int) string {
	t.Helper()
	return readExactly(t, c.reader, byteCount)
}

func (c *clientSide) requireClosedByDivisor(t *testing.T) {
	t.Helper()
	requireEndOfStream(t, c.reader, "the client connection")
}

// openWebSocket sends a handshake, has the Backend answer 101, and returns both ends of the WebSocket.
func (d *divisorUnderTest) openWebSocket(t *testing.T, backend *rawBackend) (*clientSide, *backendSide) {
	t.Helper()
	client := d.sendRequest(t, webSocketHandshake())
	backendSide := backend.receiveRequest(t)
	backendSide.write(t, switchingProtocolsToWebSocket)
	require.Equal(t, http.StatusSwitchingProtocols, client.readResponse(t).StatusCode)
	return client, backendSide
}

func TestAWebSocketCarriesBytesBothWaysInOrder(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, backend.address())

		client := divisor.sendRequest(t, webSocketHandshake()+"sent behind the handshake")
		backendSide := backend.receiveRequest(t)
		backendSide.write(t, switchingProtocolsToWebSocket+"sent behind the 101")

		switched := client.readResponse(t)
		assert.Equal(t, http.StatusSwitchingProtocols, switched.StatusCode)
		assert.Equal(t, "Upgrade", switched.Header.Get("Connection"))
		assert.Equal(t, "websocket", switched.Header.Get("Upgrade"))
		assert.Equal(t, "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=", switched.Header.Get("Sec-WebSocket-Accept"))
		assert.Equal(t, "chat", switched.Header.Get("Sec-WebSocket-Protocol"))

		assert.Equal(t, "sent behind the 101", client.readExactly(t, len("sent behind the 101")))
		assert.Equal(t, "sent behind the handshake", backendSide.readExactly(t, len("sent behind the handshake")))
		for _, message := range []string{"first", "second", strings.Repeat("a message longer than a read buffer ", 1000)} {
			client.write(t, "to backend: "+message)
			assert.Equal(t, "to backend: "+message, backendSide.readExactly(t, len("to backend: "+message)))
			backendSide.write(t, "to client: "+message)
			assert.Equal(t, "to client: "+message, client.readExactly(t, len("to client: "+message)))
		}
	})
}

// switchingProtocolsHeadOn reads the raw 101 a client of stack receives, its Date line's value left out.
func switchingProtocolsHeadOn(t *testing.T, stack listenerStack) string {
	t.Helper()
	backend := startRawBackend(t)
	divisor := startDivisorInFrontOf(t, stack, nil, backend.address())
	client := divisor.sendRequest(t, webSocketHandshake())
	backend.receiveRequest(t).write(t, "HTTP/1.1 101 Switching Protocols\r\nServer: the Backend\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade, Keep-Alive\r\nKeep-Alive: timeout=5\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")

	var head strings.Builder
	for {
		line, err := client.reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "Date: ") {
			line = "Date: <the date>\r\n"
		}
		head.WriteString(line)
		if line == "\r\n" {
			return head.String()
		}
	}
}

// The Backend's hop-by-hop headers go, its Server stays, the Date is divisor's; names are spelled as fasthttp
// normalizes them on every response, which header-name matching ignores.
func TestEveryListenerStackSendsTheSame101(t *testing.T) {
	const expectedHead = "HTTP/1.1 101 Switching Protocols\r\n" +
		"Server: the Backend\r\n" +
		"Date: <the date>\r\n" +
		"Sec-Websocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n\r\n"
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		assert.Equal(t, expectedHead, switchingProtocolsHeadOn(t, stack))
	})
}

func TestTheBackendReceivesTheHandshakePreparedAsAnyRequest(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, tc := range []struct {
			hostHeader   string
			expectedHost func(backendAddress string) string
		}{
			{config.HostHeaderClient, func(string) string { return webSocketHandshakeHost }},
			{config.HostHeaderBackend, func(backendAddress string) string { return backendAddress }},
		} {
			t.Run("host_header "+tc.hostHeader, func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) {
					cfg.Server.HostHeader = tc.hostHeader
					cfg.CustomHeaders = map[string]string{"X-Client": "$remote_addr", "X-Request-Sequence": "$incremental"}
				}, backend.address())

				divisor.sendRequest(t, webSocketHandshake("Sec-WebSocket-Extensions: permessage-deflate\r\n", "X-Forwarded-Proto: ftp\r\n"))
				forwarded := backend.receiveRequest(t).request

				assert.Equal(t, http.MethodGet, forwarded.Method)
				assert.Equal(t, "/chat", forwarded.RequestURI)
				assert.Equal(t, []string{"Upgrade"}, forwarded.Header.Values("Connection"))
				assert.Equal(t, []string{"websocket"}, forwarded.Header.Values("Upgrade"))
				assert.Equal(t, "dGhlIHNhbXBsZSBub25jZQ==", forwarded.Header.Get("Sec-WebSocket-Key"))
				assert.Equal(t, "13", forwarded.Header.Get("Sec-WebSocket-Version"))
				assert.Equal(t, "chat, superchat", forwarded.Header.Get("Sec-WebSocket-Protocol"))
				assert.Equal(t, "permessage-deflate", forwarded.Header.Get("Sec-WebSocket-Extensions"))
				assert.Equal(t, "127.0.0.1", forwarded.Header.Get("X-Forwarded-For"))
				assert.Equal(t, stack.scheme, forwarded.Header.Get("X-Forwarded-Proto"), "the client's own is replaced")
				assert.Equal(t, webSocketHandshakeHost, forwarded.Header.Get("X-Forwarded-Host"))
				assert.Equal(t, "127.0.0.1", forwarded.Header.Get("X-Client"))
				assert.Equal(t, "1", forwarded.Header.Get("X-Request-Sequence"))
				assert.Equal(t, tc.expectedHost(backend.address()), forwarded.Host)
			})
		}
	})
}

func readBody(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return string(body)
}

func TestAHandshakeAnsweredWithAnotherStatusGetsThatResponse(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, streaming := range []bool{false, true} {
			t.Run("streaming "+strconv.FormatBool(streaming), func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) { cfg.Server.Streaming = streaming }, backend.address())

				client := divisor.sendRequest(t, webSocketHandshake())
				backendSide := backend.receiveRequest(t)
				backendSide.write(t, "HTTP/1.1 403 Forbidden\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\n\r\n"+
					"7\r\nnot you\r\n0\r\n\r\n")

				refused := client.readResponse(t)
				assert.Equal(t, http.StatusForbidden, refused.StatusCode)
				assert.Empty(t, refused.Header.Get("Upgrade"))
				assert.Equal(t, "not you", readBody(t, refused))
				backendSide.requireClosedByDivisor(t)
			})
		}
	})
}

func TestASwitchToAnotherProtocolIsABadGateway(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, backend.address())

		client := divisor.sendRequest(t, webSocketHandshake())
		backendSide := backend.receiveRequest(t)
		backendSide.write(t, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: h2c\r\nConnection: Upgrade\r\n\r\n")

		assert.Equal(t, http.StatusBadGateway, client.readResponse(t).StatusCode)
		backendSide.requireClosedByDivisor(t)
		failures := divisor.proxyClientOf(t, backend.address()).Metrics().Failures
		assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1}, failures)
	})
}

func TestAHandshakeTheBackendLeavesUnansweredPastProxyTimeoutIsAGatewayTimeout(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) { cfg.Server.ProxyTimeout = 200 * time.Millisecond }, backend.address())

		client := divisor.sendRequest(t, webSocketHandshake())
		backendSide := backend.receiveRequest(t)

		assert.Equal(t, http.StatusGatewayTimeout, client.readResponse(t).StatusCode)
		backendSide.requireClosedByDivisor(t)
	})
}

func TestARequestThatIsNotAHandshakeReachesTheBackendWithoutUpgrade(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, tc := range []struct {
			name              string
			request           string
			disableWebSockets bool
		}{
			{"another protocol", strings.Replace(webSocketHandshake(), "Upgrade: websocket", "Upgrade: h2c", 1), false},
			{"websocket beside another protocol", strings.Replace(webSocketHandshake(), "Upgrade: websocket", "Upgrade: websocket, h2c", 1), false},
			{"two Upgrade lines", webSocketHandshake("Upgrade: h2c\r\n"), false},
			{"Connection not listing upgrade", strings.Replace(webSocketHandshake(), "Connection: Upgrade", "Connection: keep-alive", 1), false},
			{"a declared body", strings.Replace(webSocketHandshake("Content-Length: 5\r\n"), "\r\n\r\n", "\r\n\r\nhello", 1), false},
			{"a chunked body", strings.Replace(webSocketHandshake("Transfer-Encoding: chunked\r\n"), "\r\n\r\n", "\r\n\r\n5\r\nhello\r\n0\r\n\r\n", 1), false},
			{"a POST", strings.Replace(webSocketHandshake(), "GET", "POST", 1), false},
			{"HTTP/1.0", strings.Replace(webSocketHandshake(), "HTTP/1.1", "HTTP/1.0", 1), false},
			{"server.disable_websockets", webSocketHandshake(), true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) { cfg.Server.DisableWebSockets = tc.disableWebSockets }, backend.address())

				client := divisor.sendRequest(t, tc.request)
				backendSide := backend.receiveRequest(t)
				assert.Empty(t, backendSide.request.Header.Values("Upgrade"))
				assert.Empty(t, backendSide.request.Header.Values("Connection"))
				backendSide.write(t, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nplain")

				answer := client.readResponse(t)
				assert.Equal(t, http.StatusOK, answer.StatusCode)
				assert.Equal(t, "plain", readBody(t, answer))
			})
		}
	})
}

// Go's HTTP/2 client refuses to send Connection and its server answers such a request 400 before any handler, so the
// request reaches the net/http stack's handler directly.
func TestARequestReceivedOverHTTP2IsNeverAHandshake(t *testing.T) {
	backend := startRawBackend(t)
	divisor := startDivisorInFrontOf(t, netHttpStack, nil, backend.address())
	handshakeOverHTTP2 := httptest.NewRequest(http.MethodGet, "https://"+webSocketHandshakeHost+"/chat", nil)
	handshakeOverHTTP2.Proto, handshakeOverHTTP2.ProtoMajor, handshakeOverHTTP2.ProtoMinor = "HTTP/2.0", 2, 0
	for name, value := range map[string]string{"Connection": "Upgrade", "Upgrade": "websocket",
		"Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version": "13"} {
		handshakeOverHTTP2.Header.Set(name, value)
	}

	answer := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		divisor.server.(netHttpServer).Handler.ServeHTTP(answer, handshakeOverHTTP2)
	}()
	backendSide := backend.receiveRequest(t)
	assert.Empty(t, backendSide.request.Header.Values("Upgrade"))
	assert.Empty(t, backendSide.request.Header.Values("Connection"))
	backendSide.write(t, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nplain")

	receiveWithin(t, served, "the request to be answered")
	assert.Equal(t, http.StatusOK, answer.Code)
	assert.Equal(t, "plain", answer.Body.String())
}

func TestASwitchedWebSocketWhoseClientConnectionCannotBeTakenOverClosesItsBackendConnection(t *testing.T) {
	backend := startRawBackend(t)
	divisor := startDivisorInFrontOf(t, netHttpStack, nil, backend.address())
	handshake, err := http.ReadRequest(bufio.NewReader(strings.NewReader(webSocketHandshake())))
	require.NoError(t, err)
	handshake.RemoteAddr = "192.0.2.1:1234"

	abortedWith := make(chan any, 1)
	go func() {
		defer func() { abortedWith <- recover() }()
		divisor.server.(netHttpServer).Handler.ServeHTTP(httptest.NewRecorder(), handshake)
	}()
	backendSide := backend.receiveRequest(t)
	backendSide.write(t, switchingProtocolsToWebSocket)

	assert.Equal(t, http.ErrAbortHandler, receiveWithin(t, abortedWith, "the handler to abort"), "the client connection is cut")
	backendSide.requireClosedByDivisor(t)
	assert.Equal(t, "client failed", divisor.requireOneWebSocketClosedLine(t, backend.address())["cause"])
	assert.Equal(t, 0, divisor.proxyClientOf(t, backend.address()).PendingRequests())
}

// listenerWhoseConnectionsKeepTheirDeadlines accepts client connections whose deadlines cannot be cleared: fasthttp
// clears them just before a hijack and drops the hijack when that fails.
type listenerWhoseConnectionsKeepTheirDeadlines struct{ net.Listener }

func (l listenerWhoseConnectionsKeepTheirDeadlines) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &connectionKeepingItsDeadlines{conn}, nil
}

type connectionKeepingItsDeadlines struct{ net.Conn }

var errTheConnectionKeepsItsDeadlines = errors.New("this connection keeps its deadlines")

func (*connectionKeepingItsDeadlines) SetDeadline(time.Time) error {
	return errTheConnectionKeepsItsDeadlines
}

func TestASwitchedWebSocketWhoseHijackFasthttpDropsEndsAtOnce(t *testing.T) {
	for _, stack := range fasthttpListenerStacks {
		t.Run(stack.name, func(t *testing.T) {
			accessLog := observeAccessLog(t)
			backend := startRawBackend(t)
			divisor := startDivisorListeningOn(t, listenerWhoseConnectionsKeepTheirDeadlines{localListener(t)}, stack, nil, backend.address())

			client := divisor.sendRequest(t, webSocketHandshake())
			backendSide := backend.receiveRequest(t)
			backendSide.write(t, switchingProtocolsToWebSocket)

			client.requireClosedByDivisor(t)
			backendSide.requireClosedByDivisor(t)
			assert.Equal(t, "client failed", divisor.requireOneWebSocketClosedLine(t, backend.address())["cause"])
			line := requireAccessLogLines(t, accessLog, backend.address(), 1)[0]
			assert.Equal(t, int64(http.StatusSwitchingProtocols), line["status"])
			assert.Equal(t, int64(0), line["bytes_out"])
			assert.Equal(t, int64(0), line["bytes_in"])
			proxyClient := divisor.proxyClientOf(t, backend.address())
			assert.Equal(t, 0, proxyClient.PendingRequests())
			assert.Equal(t, int64(0), proxyClient.Metrics().OpenWebSockets)
		})
	}
}

// refusedAddress is where nothing listens: a dial there fails at once.
func refusedAddress(t *testing.T) string {
	t.Helper()
	ln := localListener(t)
	address := ln.Addr().String()
	require.NoError(t, ln.Close())
	return address
}

// switchEveryHandshake answers every request divisor forwards with a 101 and leaves the connection open.
func (b *rawBackend) switchEveryHandshake(t *testing.T) {
	t.Helper()
	go func() {
		for conn := range b.connections {
			if _, err := http.ReadRequest(bufio.NewReader(conn)); err == nil {
				_, _ = conn.Write([]byte(switchingProtocolsToWebSocket))
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
}

// statusesOfHandshakes sends one handshake per Backend, so round-robin starts one of them at each.
func statusesOfHandshakes(t *testing.T, divisor *divisorUnderTest, handshakeCount int) []int {
	t.Helper()
	var statuses []int
	for range handshakeCount {
		statuses = append(statuses, divisor.sendRequest(t, webSocketHandshake()).readResponse(t).StatusCode)
	}
	return statuses
}

func TestAHandshakeWhoseBackendRefusesTheConnectionIsRetriedOnAnotherBackend(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		refused, backend := refusedAddress(t), startRawBackend(t)
		backend.switchEveryHandshake(t)
		divisor := startDivisorInFrontOf(t, stack, nil, refused, backend.address())

		assert.Equal(t, []int{http.StatusSwitchingProtocols, http.StatusSwitchingProtocols}, statusesOfHandshakes(t, divisor, 2))
		assert.Equal(t, types.BackendFailureCounts{types.ConnectionFailure: 1}, divisor.proxyClientOf(t, refused).Metrics().Failures)
	})
}

func TestWithDisableRetryAHandshakeWhoseBackendRefusesTheConnectionIsABadGateway(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		refused, backend := refusedAddress(t), startRawBackend(t)
		backend.switchEveryHandshake(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) { cfg.Server.DisableRetry = true }, refused, backend.address())

		assert.ElementsMatch(t, []int{http.StatusSwitchingProtocols, http.StatusBadGateway}, statusesOfHandshakes(t, divisor, 2))
	})
}

// closeEveryConnectionUnanswered reads each request divisor forwards and closes its connection without an answer; it
// returns the count of requests read.
func (b *rawBackend) closeEveryConnectionUnanswered() *atomic.Int64 {
	readRequests := &atomic.Int64{}
	go func() {
		for conn := range b.connections {
			if _, err := http.ReadRequest(bufio.NewReader(conn)); err == nil {
				readRequests.Add(1)
			}
			_ = conn.Close()
		}
	}()
	return readRequests
}

func TestAHandshakeIsNeitherRetriedNorRepeatedOnceItsBackendConnectionOpened(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		closingBackend, backend := startRawBackend(t), startRawBackend(t)
		readHandshakes := closingBackend.closeEveryConnectionUnanswered()
		backend.switchEveryHandshake(t)
		divisor := startDivisorInFrontOf(t, stack, nil, closingBackend.address(), backend.address())

		assert.ElementsMatch(t, []int{http.StatusSwitchingProtocols, http.StatusBadGateway}, statusesOfHandshakes(t, divisor, 2))
		assert.Equal(t, int64(1), readHandshakes.Load())
		assert.Equal(t, types.BackendFailureCounts{types.OtherBackendFailure: 1}, divisor.proxyClientOf(t, closingBackend.address()).Metrics().Failures)
	})
}

// openWebSocketAnsweredAfter is openWebSocket with the Backend's 101 sent once delay has passed.
func (d *divisorUnderTest) openWebSocketAnsweredAfter(t *testing.T, backend *rawBackend, delay time.Duration) (*clientSide, *backendSide) {
	t.Helper()
	client := d.sendRequest(t, webSocketHandshake())
	backendSide := backend.receiveRequest(t)
	time.Sleep(delay)
	backendSide.write(t, switchingProtocolsToWebSocket)
	require.Equal(t, http.StatusSwitchingProtocols, client.readResponse(t).StatusCode)
	return client, backendSide
}

func resetByPeer(t *testing.T, conn net.Conn) {
	t.Helper()
	if tlsConn, isTLS := conn.(interface{ NetConn() net.Conn }); isTLS {
		conn = tlsConn.NetConn()
	}
	require.NoError(t, conn.(*net.TCPConn).SetLinger(0))
	require.NoError(t, conn.Close())
}

func TestAHandshakeIsARequestOfItsBackendScoredByItsTimeToThe101(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) {
			cfg.CustomHeaders = map[string]string{"X-Request-Sequence": "$incremental"}
		}, backend.address())
		proxyClient := divisor.proxyClientOf(t, backend.address())

		const firstDelay, trialDelay = 30 * time.Millisecond, 120 * time.Millisecond
		firstClient, firstBackendSide := divisor.openWebSocketAnsweredAfter(t, backend, firstDelay)
		assert.Equal(t, "1", firstBackendSide.request.Header.Get("X-Request-Sequence"))
		assert.GreaterOrEqual(t, proxyClient.RecentResponseTime(), float64(firstDelay.Milliseconds()))
		assert.Equal(t, 1, proxyClient.PendingRequests(), "an open WebSocket is a Pending request")

		proxyClient.ExpireRecentResponseTime()
		require.True(t, proxyClient.ClaimTrialRequest())
		trialClient, trialBackendSide := divisor.openWebSocketAnsweredAfter(t, backend, trialDelay)
		assert.Equal(t, "2", trialBackendSide.request.Header.Get("X-Request-Sequence"))
		assert.Equal(t, uint64(2), proxyClient.TotalRequestCount())
		assert.False(t, proxyClient.ScoreExpired(), "the Trial request's sample replaced the expired Score")
		scoreAtThe101 := proxyClient.RecentResponseTime()
		assert.GreaterOrEqual(t, scoreAtThe101, float64(trialDelay.Milliseconds()), "replaced, not averaged in")
		assert.Equal(t, 2, proxyClient.PendingRequests())

		time.Sleep(50 * time.Millisecond)
		firstClient.conn.Close()
		resetByPeer(t, trialBackendSide.conn)
		trialClient.requireClosedByDivisor(t)
		firstBackendSide.requireClosedByDivisor(t)

		require.Eventually(t, func() bool { return proxyClient.PendingRequests() == 0 }, webSocketTestBound, time.Millisecond,
			"an ended WebSocket is no Pending request")
		assert.Equal(t, scoreAtThe101, proxyClient.RecentResponseTime(), "nothing after the switch touches the Score")
		assert.Equal(t, types.BackendFailureCounts{}, proxyClient.Metrics().Failures, "nothing after the switch is a failed Attempt")
	})
}

// requireOneWebSocketClosedLine waits for the debug line of the one WebSocket at backendAddress; a WebSocket of an
// earlier test may still end on another Backend.
func (d *divisorUnderTest) requireOneWebSocketClosedLine(t *testing.T, backendAddress string) map[string]any {
	t.Helper()
	webSocketClosedLines := func() []observer.LoggedEntry {
		return d.applicationLog.FilterMessage("WebSocket closed").FilterField(zap.String("backend", backendAddress)).All()
	}
	require.Eventually(t, func() bool { return len(webSocketClosedLines()) > 0 }, webSocketTestBound, time.Millisecond, "no WebSocket closed line")
	lines := webSocketClosedLines()
	require.Len(t, lines, 1)
	return lines[0].ContextMap()
}

func TestAWebSocketEndsAtOnceWhenEitherSideClosesOrFails(t *testing.T) {
	const lastWords = "last words before the close"
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, client *clientSide, backendSide *backendSide)
		// The closing side sends last words before it ends, unless it fails.
		lastWordsReachTheBackend, lastWordsReachTheClient bool
		cause                                             string
	}{
		{
			name: "the client closes",
			end: func(t *testing.T, client *clientSide, _ *backendSide) {
				client.write(t, lastWords)
				require.NoError(t, client.conn.Close())
			},
			lastWordsReachTheBackend: true,
			cause:                    "client closed",
		},
		{
			name: "the client closes its writing side only",
			end: func(t *testing.T, client *clientSide, _ *backendSide) {
				client.write(t, lastWords)
				require.NoError(t, client.conn.(interface{ CloseWrite() error }).CloseWrite())
				client.requireClosedByDivisor(t)
			},
			lastWordsReachTheBackend: true,
			cause:                    "client closed",
		},
		{
			name: "the Backend closes",
			end: func(t *testing.T, _ *clientSide, backendSide *backendSide) {
				backendSide.write(t, lastWords)
				require.NoError(t, backendSide.conn.Close())
			},
			lastWordsReachTheClient: true,
			cause:                   "backend closed",
		},
		{
			name: "the Backend closes its writing side only",
			end: func(t *testing.T, _ *clientSide, backendSide *backendSide) {
				backendSide.write(t, lastWords)
				require.NoError(t, backendSide.conn.(*net.TCPConn).CloseWrite())
				backendSide.requireClosedByDivisor(t)
			},
			lastWordsReachTheClient: true,
			cause:                   "backend closed",
		},
		{
			name:  "the client connection fails",
			end:   func(t *testing.T, client *clientSide, _ *backendSide) { resetByPeer(t, client.conn) },
			cause: "client failed",
		},
		{
			name:  "the Backend connection fails",
			end:   func(t *testing.T, _ *clientSide, backendSide *backendSide) { resetByPeer(t, backendSide.conn) },
			cause: "backend failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, nil, backend.address())
				client, backendSide := divisor.openWebSocket(t, backend)
				client.write(t, "hello")
				require.Equal(t, "hello", backendSide.readExactly(t, len("hello")))
				backendSide.write(t, "hello back")
				require.Equal(t, "hello back", client.readExactly(t, len("hello back")))

				tc.end(t, client, backendSide)

				bytesToBackend, bytesToClient := len("hello"), len("hello back")
				if tc.lastWordsReachTheBackend {
					assert.Equal(t, lastWords, backendSide.readExactly(t, len(lastWords)))
					bytesToBackend += len(lastWords)
				}
				if tc.lastWordsReachTheClient {
					assert.Equal(t, lastWords, client.readExactly(t, len(lastWords)))
					bytesToClient += len(lastWords)
				}
				if tc.cause == "client closed" || tc.cause == "client failed" {
					backendSide.requireClosedByDivisor(t)
				} else {
					client.requireClosedByDivisor(t)
				}
				closedLine := divisor.requireOneWebSocketClosedLine(t, backend.address())
				assert.Equal(t, tc.cause, closedLine["cause"])
				assert.Equal(t, int64(bytesToClient), closedLine["bytes_to_client"])
				assert.Equal(t, int64(bytesToBackend), closedLine["bytes_to_backend"])
			})
		})
	}
}

func requireCarriesBytesBothWays(t *testing.T, client *clientSide, backendSide *backendSide) {
	t.Helper()
	client.write(t, "still there?")
	require.Equal(t, "still there?", backendSide.readExactly(t, len("still there?")))
	backendSide.write(t, "still here")
	require.Equal(t, "still here", client.readExactly(t, len("still here")))
}

func TestAWebSocketsBackendConnectionIsOutsideTheBackendsConnectionLimits(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) {
			cfg.Backends[0].MaxConnection = 1
			cfg.Backends[0].MaxConnWaitTimeout = 100 * time.Millisecond
			cfg.Backends[0].MaxConnDuration = 10 * time.Millisecond
		}, backend.address())
		client, backendSide := divisor.openWebSocket(t, backend)

		ordinaryClient := divisor.sendRequest(t, "GET /plain HTTP/1.1\r\nHost: example.com\r\n\r\n")
		backend.receiveRequest(t).write(t, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nplain")
		assert.Equal(t, http.StatusOK, ordinaryClient.readResponse(t).StatusCode, "max_conn 1 still has its one connection free")

		time.Sleep(50 * time.Millisecond)
		requireCarriesBytesBothWays(t, client, backendSide)
	})
}

func TestAWebSocketOutlivesItsBackendGoingDown(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) { cfg.HealthCheckerTime = 10 * time.Millisecond }, backend.address())
		client, backendSide := divisor.openWebSocket(t, backend)

		divisor.backendsAlive.Store(false)
		require.Eventually(t, func() bool { return !divisor.balancer.Stats()[0].IsHostAlive }, webSocketTestBound, time.Millisecond)

		requireCarriesBytesBothWays(t, client, backendSide)
	})
}

// Neither server tracks a client connection it handed over: the drain, not the server, ends a WebSocket.
func TestTheServersOwnShutdownNeitherWaitsForNorClosesAnOpenWebSocket(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, backend.address())
		client, backendSide := divisor.openWebSocket(t, backend)

		shutdownBound, cancel := context.WithTimeout(context.Background(), webSocketTestBound)
		defer cancel()
		require.NoError(t, divisor.server.Shutdown(shutdownBound))

		requireCarriesBytesBothWays(t, client, backendSide)
	})
}

func TestAWebSocketOutlivesTheReloadThatRemovesItsBackend(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		removedBackend, addedBackend := startRawBackend(t), startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, removedBackend.address())
		client, backendSide := divisor.openWebSocket(t, removedBackend)

		divisor.balancer.ApplyReload(&config.ReloadPlan{
			NextConfig:                   divisor.prepareConfig(t, addedBackend.address()),
			AddedEntryNextPositions:      []int{0},
			RemovedEntryRunningPositions: []int{0},
		})
		require.Equal(t, addedBackend.address(), divisor.balancer.Stats()[0].Addr)

		requireCarriesBytesBothWays(t, client, backendSide)
	})
}
