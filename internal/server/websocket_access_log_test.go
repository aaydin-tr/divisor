package server

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func observeAccessLog(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	accessLogCore, accessLog := observer.New(zapcore.InfoLevel)
	t.Cleanup(logger.ReplaceAccessLogger(zap.New(accessLogCore)))
	return accessLog
}

// accessLogLinesOf filters by backend: a WebSocket of an earlier test may still end on its own Backend.
func accessLogLinesOf(accessLog *observer.ObservedLogs, backendAddress string) []map[string]any {
	var lines []map[string]any
	for _, entry := range accessLog.FilterField(zap.String("backend", backendAddress)).All() {
		lines = append(lines, entry.ContextMap())
	}
	return lines
}

func requireAccessLogLines(t *testing.T, accessLog *observer.ObservedLogs, backendAddress string, lineCount int) []map[string]any {
	t.Helper()
	require.Eventually(t, func() bool { return len(accessLogLinesOf(accessLog, backendAddress)) >= lineCount },
		webSocketTestBound, time.Millisecond, "fewer than %d Access log lines for %s", lineCount, backendAddress)
	lines := accessLogLinesOf(accessLog, backendAddress)
	require.Len(t, lines, lineCount)
	return lines
}

func clientIPOf(client *clientSide) string {
	clientIP, _, _ := net.SplitHostPort(client.conn.LocalAddr().String())
	return clientIP
}

func TestAWebSocketsAccessLogLineIsWrittenWhenItCloses(t *testing.T) {
	const lastWords = "last words before the close"
	for _, tc := range []struct {
		name                                              string
		end                                               func(t *testing.T, client *clientSide, backendSide *backendSide)
		lastWordsReachTheBackend, lastWordsReachTheClient bool
	}{
		{
			name: "the client closes",
			end: func(t *testing.T, client *clientSide, _ *backendSide) {
				client.write(t, lastWords)
				require.NoError(t, client.conn.Close())
			},
			lastWordsReachTheBackend: true,
		},
		{
			name: "the Backend closes",
			end: func(t *testing.T, _ *clientSide, backendSide *backendSide) {
				backendSide.write(t, lastWords)
				require.NoError(t, backendSide.conn.Close())
			},
			lastWordsReachTheClient: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
				accessLog := observeAccessLog(t)
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, nil, backend.address())

				handshakeStartedAt := time.Now()
				client := divisor.sendRequest(t, webSocketHandshake()+"sent behind the handshake")
				backendSide := backend.receiveRequest(t)
				backendSide.write(t, switchingProtocolsToWebSocket+"sent behind the 101")
				require.Equal(t, http.StatusSwitchingProtocols, client.readResponse(t).StatusCode)
				require.Equal(t, "sent behind the 101", client.readExactly(t, len("sent behind the 101")))
				require.Equal(t, "sent behind the handshake", backendSide.readExactly(t, len("sent behind the handshake")))
				requireCarriesBytesBothWays(t, client, backendSide)
				assert.Empty(t, accessLogLinesOf(accessLog, backend.address()), "an open WebSocket has no Access log line")

				const openFor = 50 * time.Millisecond
				time.Sleep(openFor)
				tc.end(t, client, backendSide)
				bytesToClient := len("sent behind the 101") + len("still here")
				bytesToBackend := len("sent behind the handshake") + len("still there?")
				if tc.lastWordsReachTheBackend {
					require.Equal(t, lastWords, backendSide.readExactly(t, len(lastWords)))
					bytesToBackend += len(lastWords)
					backendSide.requireClosedByDivisor(t)
				}
				if tc.lastWordsReachTheClient {
					require.Equal(t, lastWords, client.readExactly(t, len(lastWords)))
					bytesToClient += len(lastWords)
					client.requireClosedByDivisor(t)
				}
				aliveFor := time.Since(handshakeStartedAt)

				line := requireAccessLogLines(t, accessLog, backend.address(), 1)[0]
				durationMs := line["duration_ms"]
				delete(line, "duration_ms")
				assert.Equal(t, map[string]any{
					"client_ip":   clientIPOf(client),
					"method":      "GET",
					"path":        "/chat",
					"status":      int64(http.StatusSwitchingProtocols),
					"backend":     backend.address(),
					"request_seq": uint64(1),
					"bytes_out":   int64(bytesToClient),
					"bytes_in":    int64(bytesToBackend),
				}, line)
				assert.GreaterOrEqual(t, durationMs, float64(openFor.Milliseconds()), "the duration covers the whole WebSocket")
				assert.LessOrEqual(t, durationMs, float64(aliveFor)/float64(time.Millisecond))
			})
		})
	}
}

func TestAWebSocketsAccessLogLineNamesTheClientIPAndTheTrustedProxyOfItsHandshake(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		accessLog := observeAccessLog(t)
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) { cfg.Server.TrustedProxies = []string{"127.0.0.1"} }, backend.address())

		client := divisor.sendRequest(t, webSocketHandshake("X-Forwarded-For: 203.0.113.9\r\n"))
		backendSide := backend.receiveRequest(t)
		backendSide.write(t, switchingProtocolsToWebSocket)
		require.Equal(t, http.StatusSwitchingProtocols, client.readResponse(t).StatusCode)
		require.NoError(t, client.conn.Close())

		line := requireAccessLogLines(t, accessLog, backend.address(), 1)[0]
		assert.Equal(t, "203.0.113.9", line["client_ip"])
		assert.Equal(t, "127.0.0.1", line["trusted_proxy"])
		assert.Contains(t, line, "bytes_in")
	})
}

func TestARetriedHandshakesWebSocketLineNamesTheBackendThatFailedBefore(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		accessLog := observeAccessLog(t)
		refused, backend := refusedAddress(t), startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, refused, backend.address())

		// Round-robin starts one handshake at each Backend: the one at the refused Backend is Retried.
		for range 2 {
			client, _ := divisor.openWebSocket(t, backend)
			require.NoError(t, client.conn.Close())
		}

		var failedBackendsPerLine [][]string
		for _, line := range requireAccessLogLines(t, accessLog, backend.address(), 2) {
			assert.Equal(t, int64(http.StatusSwitchingProtocols), line["status"])
			assert.Contains(t, line, "bytes_in")
			failedBackends, _ := line["failed_backends"].([]any)
			var addresses []string
			for _, address := range failedBackends {
				addresses = append(addresses, address.(string))
			}
			failedBackendsPerLine = append(failedBackendsPerLine, addresses)
		}
		assert.ElementsMatch(t, [][]string{nil, {refused}}, failedBackendsPerLine)
	})
}

func TestAHandshakeThatDoesNotSwitchLogsAtOnceWithoutBytesIn(t *testing.T) {
	for _, tc := range []struct {
		name         string
		answer       func(t *testing.T, backendSide *backendSide)
		status       int
		bytesOut     int64
		failedBefore bool
	}{
		{
			name: "the Backend refuses the handshake",
			answer: func(t *testing.T, backendSide *backendSide) {
				backendSide.write(t, "HTTP/1.1 403 Forbidden\r\nContent-Length: 7\r\n\r\nnot you")
			},
			status:   http.StatusForbidden,
			bytesOut: int64(len("not you")),
		},
		{
			name:     "the Backend closes the connection unanswered",
			answer:   func(t *testing.T, backendSide *backendSide) { require.NoError(t, backendSide.conn.Close()) },
			status:   http.StatusBadGateway,
			bytesOut: -1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
				accessLog := observeAccessLog(t)
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, nil, backend.address())

				client := divisor.sendRequest(t, webSocketHandshake())
				tc.answer(t, backend.receiveRequest(t))
				require.Equal(t, tc.status, client.readResponse(t).StatusCode)

				line := requireAccessLogLines(t, accessLog, backend.address(), 1)[0]
				assert.Equal(t, int64(tc.status), line["status"])
				if tc.bytesOut >= 0 {
					assert.Equal(t, tc.bytesOut, line["bytes_out"])
				}
				assert.NotContains(t, line, "bytes_in")
			})
		})
	}
}

func TestASwitchedWebSocketWhoseClientConnectionCannotBeTakenOverWritesItsLineWhenItEnds(t *testing.T) {
	accessLog := observeAccessLog(t)
	backend := startRawBackend(t)
	divisor := startDivisorInFrontOf(t, netHttpStack, nil, backend.address())
	handshake, err := http.ReadRequest(bufio.NewReader(strings.NewReader(webSocketHandshake())))
	require.NoError(t, err)
	handshake.RemoteAddr = "192.0.2.1:1234"

	aborted := make(chan any, 1)
	go func() {
		defer func() { aborted <- recover() }()
		divisor.server.(netHttpServer).Handler.ServeHTTP(httptest.NewRecorder(), handshake)
	}()
	backend.receiveRequest(t).write(t, switchingProtocolsToWebSocket)
	receiveWithin(t, aborted, "the handler to abort")

	line := requireAccessLogLines(t, accessLog, backend.address(), 1)[0]
	assert.Equal(t, int64(http.StatusSwitchingProtocols), line["status"])
	assert.Equal(t, int64(0), line["bytes_out"])
	assert.Equal(t, int64(0), line["bytes_in"])
}
