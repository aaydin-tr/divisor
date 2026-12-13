package monitoring

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The HTTP/2 listener carries a handshake only over HTTP/1.1, which its client speaks here.
var everyListenerStackCarryingAHandshake = []listenerStack{fasthttpStack, netHttpHTTP1Stack}

func onEveryListenerStackCarryingAHandshake(t *testing.T, test func(t *testing.T, stack listenerStack)) {
	t.Helper()
	for _, stack := range everyListenerStackCarryingAHandshake {
		t.Run(stack.name, func(t *testing.T) { test(t, stack) })
	}
}

func openWebSocketsSeries(address string, index int) string {
	return backendSeries("divisor_open_websockets", address, index)
}

// answerWebSocketHandshakes is a Backend whose answer to a handshake the request path picks; Probes hit "/" and get 200.
func answerWebSocketHandshakes(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/echo":
		switchToWebSocket(w, func(conn net.Conn, buffered *bufio.Reader) { _, _ = io.Copy(conn, buffered) })
	case "/closed-after-the-switch":
		switchToWebSocket(w, func(net.Conn, *bufio.Reader) {})
	case "/another-protocol":
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: h2c\r\nConnection: Upgrade\r\n\r\n")
			_ = conn.Close()
		}
	default:
		answerByPath(w, r)
	}
}

// switchToWebSocket answers 101 and carries the WebSocket, closing the connection once carry returns.
func switchToWebSocket(w http.ResponseWriter, carry func(conn net.Conn, buffered *bufio.Reader)) {
	conn, buffered, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err != nil {
		return
	}
	carry(conn, buffered.Reader)
}

func (d *scrapedDivisor) sendHandshake(t *testing.T, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, d.proxyURL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	// No client timeout: it would cut an open WebSocket.
	res, err := (&http.Client{Transport: d.client.Transport}).Do(req)
	require.NoError(t, err)
	return res
}

// handshakeStatus answers the status the client got for a handshake the Backend did not switch.
func (d *scrapedDivisor) handshakeStatus(t *testing.T, path string) int {
	t.Helper()
	res := d.sendHandshake(t, path)
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

// openWebSocket answers the client's end of a WebSocket the Backend switched at path.
func (d *scrapedDivisor) openWebSocket(t *testing.T, path string) io.ReadWriteCloser {
	t.Helper()
	res := d.sendHandshake(t, path)
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	webSocket, isWebSocket := res.Body.(io.ReadWriteCloser)
	require.True(t, isWebSocket, "Go's client hands a switched connection over as the body")
	t.Cleanup(func() { _ = webSocket.Close() })
	return webSocket
}

func requireCarriesBytes(t *testing.T, webSocket io.ReadWriter) {
	t.Helper()
	_, err := io.WriteString(webSocket, "ping")
	require.NoError(t, err)
	echoed := make([]byte, len("ping"))
	_, err = io.ReadFull(webSocket, echoed)
	require.NoError(t, err)
	require.Equal(t, "ping", string(echoed))
}

func (d *scrapedDivisor) requireEventually(t *testing.T, series string, value float64) {
	t.Helper()
	for giveUpAt := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		scraped, isScraped := d.scrapeMetrics(t)[series]
		if isScraped && scraped == value {
			return
		}
		require.True(t, time.Now().Before(giveUpAt), "%s never became %v, last scraped: %v (scraped: %v)", series, value, scraped, isScraped)
	}
}

func TestOpenWebSocketsIsOneWhileTheBackendsWebSocketIsOpenAndZeroAfter(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backendAddress, otherBackendAddress := newBackend(t, answerWebSocketHandshakes), newBackend(t, answerWebSocketHandshakes)
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress, otherBackendAddress)
		samples := divisor.scrapeMetrics(t)
		require.Equal(t, float64(0), samples.valueOf(t, openWebSocketsSeries(backendAddress, 0)))
		require.Equal(t, float64(0), samples.valueOf(t, openWebSocketsSeries(otherBackendAddress, 1)))

		webSocket := divisor.openWebSocket(t, "/echo")
		requireCarriesBytes(t, webSocket)

		samples = divisor.scrapeMetrics(t)
		pickedBackend, otherBackend := openWebSocketsSeries(backendAddress, 0), openWebSocketsSeries(otherBackendAddress, 1)
		if samples.valueOf(t, pickedBackend) == 0 {
			pickedBackend, otherBackend = otherBackend, pickedBackend
		}
		assert.Equal(t, float64(1), samples.valueOf(t, pickedBackend))
		assert.Equal(t, float64(0), samples.valueOf(t, otherBackend), "per Backend")

		require.NoError(t, webSocket.Close())

		divisor.requireEventually(t, pickedBackend, 0)
	})
}

func TestASwitchedHandshakeCountsUnder101AndIsObservedWhenThe101Arrives(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		const webSocketLife = 600 * time.Millisecond
		backendAddress := newBackend(t, answerWebSocketHandshakes)
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

		webSocket := divisor.openWebSocket(t, "/echo")

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "101")), "counted while the WebSocket is open")
		assert.Equal(t, float64(1), samples.valueOf(t, requestDurationCountSeries(backendAddress, 0)), "observed while the WebSocket is open")

		requireCarriesBytes(t, webSocket)
		time.Sleep(webSocketLife)
		require.NoError(t, webSocket.Close())
		divisor.requireEventually(t, openWebSocketsSeries(backendAddress, 0), 0)

		samples = divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "101")), "its end counts nothing more")
		assert.Equal(t, float64(1), samples.valueOf(t, requestDurationCountSeries(backendAddress, 0)), "its end observes nothing more")
		assert.Less(t, samples.valueOf(t, requestDurationSumSeries(backendAddress, 0)), webSocketLife.Seconds(), "the time to the 101, not the WebSocket's life")
	})
}

func TestAHandshakeTheBackendRefusedCountsUnderTheStatusTheClientGot(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerWebSocketHandshakes)
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

		require.Equal(t, http.StatusForbidden, divisor.handshakeStatus(t, "/status/403"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "403")))
		assert.Equal(t, float64(1), samples.valueOf(t, requestDurationCountSeries(backendAddress, 0)))
		assertNoBackendFailure(t, samples, backendAddress, 0)
	})
}

func TestAFailedHandshakeAttemptCountsUnderTheReasonItFailedFor(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		t.Run("connect", func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(answerWebSocketHandshakes))
			backendAddress := strings.TrimPrefix(backend.URL, "http://")
			divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)
			stoppedAfterStartup(t, divisor, backend)

			require.Equal(t, http.StatusBadGateway, divisor.handshakeStatus(t, "/echo"))

			samples := divisor.scrapeMetrics(t)
			assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "connect")))
			assertOnlyFailureReason(t, samples, backendAddress, 0, "connect")
			assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "502")))
		})
		t.Run("timeout", func(t *testing.T) {
			backendAddress := newBackend(t, answerWebSocketHandshakes)
			divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, proxyTimeout: 300 * time.Millisecond})

			require.Equal(t, http.StatusGatewayTimeout, divisor.handshakeStatus(t, "/hang"))

			samples := divisor.scrapeMetrics(t)
			assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "timeout")))
			assertOnlyFailureReason(t, samples, backendAddress, 0, "timeout")
			assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "504")))
		})
		t.Run("other", func(t *testing.T) {
			backendAddress := newBackend(t, answerWebSocketHandshakes)
			divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

			require.Equal(t, http.StatusBadGateway, divisor.handshakeStatus(t, "/another-protocol"))

			samples := divisor.scrapeMetrics(t)
			assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "other")))
			assertOnlyFailureReason(t, samples, backendAddress, 0, "other")
			assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "502")))
		})
	})
}

// A handshake dials a connection of its own, so the Backend's full max_conn never holds it up.
func TestAHandshakeNeverCountsANoFreeConnectionFailure(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		holdingTheOnlyConnection, releaseTheConnection := make(chan struct{}), make(chan struct{})
		backendAddress := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hold" {
				close(holdingTheOnlyConnection)
				<-releaseTheConnection
				return
			}
			answerWebSocketHandshakes(w, r)
		})
		t.Cleanup(func() { closeOnce(releaseTheConnection) })
		divisor := startScrapedDivisor(t, stack, divisorSetup{
			backendAddresses:              []string{backendAddress},
			backendMaxConnections:         1,
			backendMaxConnectionWaitLimit: 50 * time.Millisecond,
		})
		heldRequestStatus := make(chan int, 1)
		go func() {
			res, err := divisor.client.Get(divisor.proxyURL + "/hold")
			if err != nil {
				heldRequestStatus <- 0
				return
			}
			_ = res.Body.Close()
			heldRequestStatus <- res.StatusCode
		}()
		<-holdingTheOnlyConnection

		requireCarriesBytes(t, divisor.openWebSocket(t, "/echo"))
		closeOnce(releaseTheConnection)
		require.Equal(t, http.StatusOK, <-heldRequestStatus)

		assertNoBackendFailure(t, divisor.scrapeMetrics(t), backendAddress, 0)
	})
}

func TestAWebSocketEndingAfterTheSwitchCountsNoFailure(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		t.Run("the Backend closed it", func(t *testing.T) {
			backendAddress := newBackend(t, answerWebSocketHandshakes)
			divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

			webSocket := divisor.openWebSocket(t, "/closed-after-the-switch")
			_, _ = io.Copy(io.Discard, webSocket)
			divisor.requireEventually(t, openWebSocketsSeries(backendAddress, 0), 0)

			assertNoBackendFailure(t, divisor.scrapeMetrics(t), backendAddress, 0)
		})
		t.Run("the client closed it", func(t *testing.T) {
			backendAddress := newBackend(t, answerWebSocketHandshakes)
			divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

			webSocket := divisor.openWebSocket(t, "/echo")
			requireCarriesBytes(t, webSocket)
			require.NoError(t, webSocket.Close())
			divisor.requireEventually(t, openWebSocketsSeries(backendAddress, 0), 0)

			assertNoBackendFailure(t, divisor.scrapeMetrics(t), backendAddress, 0)
		})
	})
}

func (d *scrapedDivisor) openConnectionCountInStats(t *testing.T) int32 {
	t.Helper()
	res, err := http.Get("http://" + d.monitoringAddress + "/stats")
	require.NoError(t, err)
	defer res.Body.Close()
	var stats Monitoring
	require.NoError(t, json.NewDecoder(res.Body).Decode(&stats))
	return stats.OpenConnectionCount
}

// fasthttp stops counting a connection it hands over; divisor counts it back until the WebSocket ends.
func TestClientConnectionsStillCountsAnOpenWebSocketOnTheHTTP1Listener(t *testing.T) {
	backendAddress := newBackend(t, answerWebSocketHandshakes)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, backendAddress)
	require.Equal(t, float64(0), divisor.scrapeMetrics(t).valueOf(t, clientConnectionsSeries))

	webSocket := divisor.openWebSocket(t, "/echo")
	requireCarriesBytes(t, webSocket)

	divisor.requireEventually(t, clientConnectionsSeries, 1)
	assert.Equal(t, int32(1), divisor.openConnectionCountInStats(t), "the dashboard's open connections")

	require.NoError(t, webSocket.Close())

	divisor.requireEventually(t, clientConnectionsSeries, 0)
	assert.Equal(t, int32(0), divisor.openConnectionCountInStats(t))
}

func TestClientConnectionsStaysAbsentOnTheHTTP2ListenerWhileAWebSocketIsOpen(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, netHttpHTTP1Stack, newBackend(t, answerWebSocketHandshakes))

	requireCarriesBytes(t, divisor.openWebSocket(t, "/echo"))

	assert.False(t, divisor.scrapeMetrics(t).hasSeriesNamed(clientConnectionsSeries), "not measured there, so not a 0")
}

// /stats rows keep their fields: a WebSocket is already one of its Backend's Pending requests.
func TestStatsRowsGainNoFieldForWebSockets(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		divisor := startScrapedDivisorInFrontOf(t, stack, newBackend(t, answerWebSocketHandshakes))
		requireCarriesBytes(t, divisor.openWebSocket(t, "/echo"))

		res, err := http.Get("http://" + divisor.monitoringAddress + "/stats")
		require.NoError(t, err)
		defer res.Body.Close()
		var stats struct {
			Backends []map[string]any `json:"backends"`
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&stats))
		require.Len(t, stats.Backends, 1)
		fieldNames := make([]string, 0, len(stats.Backends[0]))
		for fieldName := range stats.Backends[0] {
			fieldNames = append(fieldNames, fieldName)
		}
		assert.ElementsMatch(t, []string{
			"addr", "entry", "total_req_count", "avg_res_time", "last_use_time", "conns_count", "is_host_alive", "backend_hash",
		}, fieldNames)
	})
}

func TestARemovedBackendsOpenWebSocketsSeriesStopsWhileItsWebSocketKeepsRunning(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		removedBackendAddress, addedBackendAddress := newBackend(t, answerWebSocketHandshakes), newBackend(t, answerWebSocketHandshakes)
		divisor := startScrapedDivisorInFrontOf(t, stack, removedBackendAddress)
		webSocket := divisor.openWebSocket(t, "/echo")
		requireCarriesBytes(t, webSocket)
		require.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, openWebSocketsSeries(removedBackendAddress, 0)))

		divisor.reload(t, addedBackendAddress)

		samples := divisor.scrapeMetrics(t)
		assert.NotContains(t, samples, openWebSocketsSeries(removedBackendAddress, 0))
		assert.Empty(t, samples.seriesWithAddress(removedBackendAddress), "its gauge stops with its other series")
		assert.Equal(t, float64(0), samples.valueOf(t, openWebSocketsSeries(addedBackendAddress, 1)))
		requireCarriesBytes(t, webSocket)
	})
}
