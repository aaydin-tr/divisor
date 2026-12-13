package server

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// webSocketClosedLinesOf are the debug lines of the WebSockets that ended at backendAddress, as written so far.
func (d *divisorUnderTest) webSocketClosedLinesOf(backendAddress string) []map[string]any {
	var lines []map[string]any
	for _, entry := range d.applicationLog.FilterMessage("WebSocket closed").FilterField(zap.String("backend", backendAddress)).All() {
		lines = append(lines, entry.ContextMap())
	}
	return lines
}

func TestTheDrainClosesAnOpenWebSocketAndReturnsOnceItsLinesAreWritten(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		accessLog := observeAccessLog(t)
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, backend.address())
		require.Eventually(t, func() bool { return webSocketGoroutineCount() == 0 }, webSocketTestBound, time.Millisecond,
			"a WebSocket of an earlier test is still open")
		client, backendSide := divisor.openWebSocket(t, backend)
		requireCarriesBytesBothWays(t, client, backendSide)

		divisor.balancer.BeginDrain()

		closedLines := divisor.webSocketClosedLinesOf(backend.address())
		require.Len(t, closedLines, 1, "the drain returns once the WebSocket closed line is written")
		assert.Equal(t, "shutdown", closedLines[0]["cause"])
		accessLogLines := accessLogLinesOf(accessLog, backend.address())
		require.Len(t, accessLogLines, 1, "the drain returns once the Access log line is written")
		assert.Equal(t, int64(http.StatusSwitchingProtocols), accessLogLines[0]["status"])
		assert.Equal(t, int64(len("still here")), accessLogLines[0]["bytes_out"])
		assert.Equal(t, int64(len("still there?")), accessLogLines[0]["bytes_in"])
		proxyClient := divisor.proxyClientOf(t, backend.address())
		assert.Zero(t, proxyClient.PendingRequests())
		assert.Zero(t, proxyClient.(*proxy.ProxyClient).OpenWebSocketCount())

		// Both connections close with nothing written on them: no WebSocket Close frame.
		client.requireClosedByDivisor(t)
		backendSide.requireClosedByDivisor(t)
		assert.Eventually(t, func() bool { return webSocketGoroutineCount() == 0 }, 100*time.Millisecond, time.Millisecond,
			"a goroutine still copies the bytes of a WebSocket the drain closed")
		assert.NoError(t, divisor.balancer.Shutdown(), "the load balancer's shutdown finds nothing of the WebSocket in use")
	})
}

func TestAHandshakeTheBackendSwitchesAfterTheDrainBeganIsAnswered503(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		drainBeginsBeforeTheHandshake bool
	}{
		{name: "sent after the drain began", drainBeginsBeforeTheHandshake: true},
		{name: "in flight when the drain began"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
				accessLog := observeAccessLog(t)
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, nil, backend.address())

				if tc.drainBeginsBeforeTheHandshake {
					divisor.balancer.BeginDrain()
				}
				client := divisor.sendRequest(t, webSocketHandshake())
				backendSide := backend.receiveRequest(t)
				if !tc.drainBeginsBeforeTheHandshake {
					divisor.balancer.BeginDrain()
				}
				backendSide.write(t, switchingProtocolsToWebSocket)

				refused := client.readResponse(t)
				assert.Equal(t, http.StatusServiceUnavailable, refused.StatusCode)
				assert.Empty(t, refused.Header.Get("Upgrade"))
				assert.Empty(t, refused.Header.Get("Sec-WebSocket-Accept"))
				assert.JSONEq(t, `{"message":"shutting down"}`, readBody(t, refused))
				backendSide.requireClosedByDivisor(t)
				assert.Equal(t, int64(http.StatusServiceUnavailable), requireAccessLogLines(t, accessLog, backend.address(), 1)[0]["status"])
				assert.Empty(t, divisor.webSocketClosedLinesOf(backend.address()), "no WebSocket opened")
				assert.Zero(t, divisor.proxyClientOf(t, backend.address()).PendingRequests())
			})
		})
	}
}

// webSocketPath is where webSocketHandshake asks to switch.
const webSocketPath = "/chat"

func answerWithAWebSocketHeldOpenUntilDivisorClosesIt(w http.ResponseWriter) {
	conn, buffers, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, switchingProtocolsToWebSocket)
	_, _ = io.Copy(io.Discard, buffers)
}

func TestShutdownClosesAWebSocketAndCutsAnEventStreamAtOnceAndLetsADownloadFinish(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		accessLog := observeAccessLog(t)
		applicationLogCore, applicationLog := observer.New(zapcore.DebugLevel)
		t.Cleanup(zap.ReplaceGlobals(zap.New(applicationLogCore)))
		backend := startStreamsBackend(t)
		divisor := startStreamingDivisor(t, stack, backend.URL)
		client := newClientSpeaking(http1Client.enable)
		t.Cleanup(client.CloseIdleConnections)

		webSocketConn := dialClient(t, stack, divisor.address)
		_, err := io.WriteString(webSocketConn, webSocketHandshake())
		require.NoError(t, err)
		webSocket := bufio.NewReader(webSocketConn)
		switched, err := http.ReadResponse(webSocket, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusSwitchingProtocols, switched.StatusCode)
		eventStream := openStream(t, client, stack.url(divisor.address)+eventStreamPath)
		assert.Equal(t, "data: 0\n", readLineWithin(t, eventStream))
		download := openStream(t, client, stack.url(divisor.address)+downloadPath)
		assert.Equal(t, "part-1\n", readLineWithin(t, download))

		shutdownReturned := divisor.shutDown(30 * time.Second)
		closed := receiveWithin(t, readAsync(func() ([]byte, error) { return io.ReadAll(webSocket) }), "the WebSocket's end")
		assert.Empty(t, closed.value, "no WebSocket Close frame")
		cut := receiveWithin(t, readAsync(func() ([]byte, error) { return io.ReadAll(eventStream) }), "the event stream's end")
		require.Error(t, cut.err)
		assert.NotErrorIs(t, cut.err, io.EOF, "the client must see the event stream cut, not a clean end")
		// The drain is still waiting for the download, so the lines are awaited, not required at once.
		require.Eventually(t, func() bool { return accessLog.Len() == 2 }, webSocketTestBound, time.Millisecond)
		assert.ElementsMatch(t, []any{int64(http.StatusSwitchingProtocols), int64(http.StatusOK)}, statusesLogged(accessLog))
		assert.Equal(t, []any{"shutdown"}, causesLogged(applicationLog, "WebSocket closed"))
		assert.Equal(t, []any{"shutdown"}, causesLogged(applicationLog, "Streamed response ended"))

		select {
		case err := <-shutdownReturned:
			t.Fatalf("shutdown returned (%v) while the download was still open", err)
		case <-time.After(200 * time.Millisecond):
		}
		close(backend.releaseDownload)
		rest := receiveWithin(t, readAsync(func() ([]byte, error) { return io.ReadAll(download) }), "the download's end")
		require.NoError(t, rest.err)
		assert.Equal(t, "part-2\n", string(rest.value))

		select {
		case err := <-shutdownReturned:
			require.NoError(t, err)
		case <-time.After(drainedPromptly):
			t.Fatal("shutdown did not return once the download finished")
		}
	})
}

func causesLogged(applicationLog *observer.ObservedLogs, message string) []any {
	var causes []any
	for _, entry := range applicationLog.FilterMessage(message).All() {
		causes = append(causes, entry.ContextMap()["cause"])
	}
	return causes
}

func statusesLogged(accessLog *observer.ObservedLogs) []any {
	var statuses []any
	for _, entry := range accessLog.All() {
		statuses = append(statuses, entry.ContextMap()["status"])
	}
	return statuses
}

// handshakeOutcome is what a client that sent a handshake got from divisor.
type handshakeOutcome struct {
	status int
	// closedWithin is how long divisor kept the connection open after its answer; 0 for a connection closed unanswered.
	closedWithin time.Duration
	err          error
}

// sendHandshakeAndWaitForTheEnd reads divisor's answer and, after a 101, waits for divisor to close the connection.
func sendHandshakeAndWaitForTheEnd(stack listenerStack, divisorAddress string) handshakeOutcome {
	conn, err := stack.dial(divisorAddress)
	if err != nil {
		return handshakeOutcome{err: err}
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(webSocketTestBound)); err != nil {
		return handshakeOutcome{err: err}
	}
	if _, err := io.WriteString(conn, webSocketHandshake()); err != nil {
		return handshakeOutcome{err: err}
	}
	reader := bufio.NewReader(conn)
	answer, err := http.ReadResponse(reader, nil)
	if err != nil {
		return handshakeOutcome{}
	}
	if answer.StatusCode != http.StatusSwitchingProtocols {
		return handshakeOutcome{status: answer.StatusCode}
	}
	answeredAt := time.Now()
	leftOver, err := io.ReadAll(reader)
	if len(leftOver) > 0 {
		err = errors.Join(err, errors.New("bytes on a WebSocket nobody wrote to: "+string(leftOver)))
	}
	return handshakeOutcome{status: answer.StatusCode, closedWithin: time.Since(answeredAt), err: err}
}

// Whichever comes first, the switch or the drain, a client gets a 503, or a WebSocket the drain closes, or a
// connection closed without an answer: never a 101 that no WebSocket carries.
func TestNoClientIsLeftWithA101AndNoWebSocketHoweverAHandshakeAndTheDrainInterleave(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		backend.switchEveryHandshake(t)
		divisor := startDivisorInFrontOf(t, stack, nil, backend.address())

		const handshakeCount = 40
		outcomes := make(chan handshakeOutcome, handshakeCount)
		var handshakes sync.WaitGroup
		for handshake := range handshakeCount {
			handshakes.Go(func() {
				time.Sleep(time.Duration(handshake) * time.Millisecond)
				outcomes <- sendHandshakeAndWaitForTheEnd(stack, divisor.address)
			})
		}
		time.Sleep(handshakeCount / 2 * time.Millisecond)
		divisor.balancer.BeginDrain()
		handshakes.Wait()
		close(outcomes)

		statusCounts := map[int]int{}
		for outcome := range outcomes {
			require.NoError(t, outcome.err)
			statusCounts[outcome.status]++
			if outcome.status == http.StatusSwitchingProtocols {
				assert.Less(t, outcome.closedWithin, time.Second, "the drain closes a WebSocket at once")
			}
		}
		t.Logf("answers by status (0: closed unanswered): %v", statusCounts)
		assert.Subset(t, []int{0, http.StatusSwitchingProtocols, http.StatusServiceUnavailable}, keysOf(statusCounts))
		assert.Positive(t, statusCounts[http.StatusServiceUnavailable], "a handshake after the drain began gets 503")
		proxyClient := divisor.proxyClientOf(t, backend.address())
		require.Eventually(t, func() bool { return proxyClient.PendingRequests() == 0 }, webSocketTestBound, time.Millisecond)
		closedLines := divisor.webSocketClosedLinesOf(backend.address())
		assert.GreaterOrEqual(t, len(closedLines), statusCounts[http.StatusSwitchingProtocols])
		for _, closedLine := range closedLines {
			assert.Equal(t, "shutdown", closedLine["cause"])
		}
	})
}

func keysOf(counts map[int]int) []int {
	var keys []int
	for key := range counts {
		keys = append(keys, key)
	}
	return keys
}

// A client that stopped reading holds divisor's write to it; the drain must not wait for it.
func TestTheDrainClosesTheWebSocketOfAClientThatStoppedReading(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, nil, backend.address())
		_, backendSide := divisor.openWebSocket(t, backend)
		flooding := make(chan struct{})
		go func() {
			defer close(flooding)
			frame := bytes.Repeat([]byte("x"), 64<<10)
			_ = backendSide.conn.SetWriteDeadline(time.Time{})
			for {
				if _, err := backendSide.conn.Write(frame); err != nil {
					return
				}
			}
		}()
		time.Sleep(300 * time.Millisecond) // lets the buffers between divisor and the client fill

		drainBegan := time.Now()
		receiveWithin(t, readAsync(func() (struct{}, error) {
			divisor.balancer.BeginDrain()
			return struct{}{}, nil
		}), "the drain to return")
		assert.Less(t, time.Since(drainBegan), drainedPromptly)
		receiveWithin(t, flooding, "the Backend connection to close")
	})
}

// webSocketGoroutineCount counts the goroutines a WebSocket runs on: they copy its bytes.
func webSocketGoroutineCount() int {
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	return strings.Count(string(stacks), "proxy.(*webSocket).copyBytes")
}
