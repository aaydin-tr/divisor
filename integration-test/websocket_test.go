package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A WebSocket handshake reaches divisor three ways: plain HTTP/1.1 and TLS on the fasthttp stack, and the HTTP/2
// stack, where the wss client negotiates HTTP/1.1 (a handshake is never an HTTP/2 request).
var webSocketListenerStacks = []struct {
	name  string
	tls   bool
	http2 bool
}{
	{"h1", false, false},
	{"h1-tls", true, false},
	{"h2", false, true},
}

// webSocketTimeout bounds every single read, write and handshake, so a wedged WebSocket fails one test.
const webSocketTimeout = 10 * time.Second

// webSocketClient is a coder/websocket client whose messages one goroutine reads all along: a Ping gets its Pong only
// while something reads, and the read that fails is how the client sees its WebSocket closed.
type webSocketClient struct {
	conn *websocket.Conn
	// servedBy is the X-Backend-Id of the 101: the Echo backend instance at the other end.
	servedBy string
	received chan receivedMessage
}

type receivedMessage struct {
	data []byte
	err  error
	at   time.Time
}

func (s *Scenario) webSocketURL(path string) string {
	return "ws" + strings.TrimPrefix(s.BaseURL, "http") + path
}

func (s *Scenario) dialWebSocket(path string) (*webSocketClient, *http.Response, error) {
	transport := &http.Transport{}
	if s.useTLS {
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(s.Certs.CAPEM)
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, NextProtos: []string{"http/1.1"}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), webSocketTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, s.webSocketURL(path), &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		return nil, resp, err
	}
	client := &webSocketClient{conn: conn, servedBy: resp.Header.Get("X-Backend-Id"), received: make(chan receivedMessage, 64)}
	go client.readEveryMessage()
	return client, resp, nil
}

func (s *Scenario) openWebSocket(t *testing.T, path string) (*webSocketClient, *http.Response) {
	t.Helper()
	client, resp, err := s.dialWebSocket(path)
	if err != nil {
		t.Fatalf("WebSocket handshake to %s: %v", path, err)
	}
	t.Cleanup(func() { client.conn.CloseNow() })
	return client, resp
}

func (c *webSocketClient) readEveryMessage() {
	for {
		_, data, err := c.conn.Read(context.Background())
		c.received <- receivedMessage{data, err, time.Now()}
		if err != nil {
			return
		}
	}
}

func (c *webSocketClient) requireEcho(t *testing.T, messageType websocket.MessageType, message []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), webSocketTimeout)
	defer cancel()
	if err := c.conn.Write(ctx, messageType, message); err != nil {
		t.Fatalf("sending a message on the WebSocket to %s: %v", c.servedBy, err)
	}
	select {
	case echoed := <-c.received:
		if echoed.err != nil {
			t.Fatalf("waiting for the echo from %s: %v", c.servedBy, echoed.err)
		}
		if !bytes.Equal(echoed.data, message) {
			t.Fatalf("%s echoed %d bytes %.40q, want the %d bytes sent %.40q", c.servedBy, len(echoed.data), echoed.data, len(message), message)
		}
	case <-time.After(webSocketTimeout):
		t.Fatalf("no echo from %s within %s", c.servedBy, webSocketTimeout)
	}
}

// Scenario 1: a real WebSocket client and a real WebSocket Backend exchange messages through divisor.
func TestAWebSocketCarriesMessagesThroughDivisorOnEveryListenerStack(t *testing.T) {
	t.Parallel()
	for _, stack := range webSocketListenerStacks {
		t.Run(stack.name, func(t *testing.T) {
			t.Parallel()
			s := startScenario(t, ScenarioSpec{
				Name:     "ws-echo-" + stack.name,
				TLS:      stack.tls,
				HTTP2:    stack.http2,
				Backends: []BackendSpec{{ID: "a"}},
			})

			client, resp := s.openWebSocket(t, "/ws")
			if resp.Proto != "HTTP/1.1" {
				t.Errorf("the handshake went over %s, want HTTP/1.1", resp.Proto)
			}
			if client.servedBy != "a" {
				t.Errorf("the 101 names Echo backend %q, want a", client.servedBy)
			}
			client.requireEcho(t, websocket.MessageText, []byte("hello through divisor"))
			client.requireEcho(t, websocket.MessageBinary, bytes.Repeat([]byte{0, 1, 2, 3, 254, 255}, 4000))
			client.requireEcho(t, websocket.MessageText, []byte("and back again"))
		})
	}
}

// requireClosedWithin waits for the client's read to fail, skipping messages still arriving, and returns that
// failed read: the client saw its WebSocket closed then.
func (c *webSocketClient) requireClosedWithin(t *testing.T, within time.Duration) receivedMessage {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case message := <-c.received:
			if message.err != nil {
				return message
			}
		case <-deadline:
			t.Fatalf("the WebSocket to %s was still open after %s", c.servedBy, within)
			return receivedMessage{}
		}
	}
}

// requireAbnormalClosure fails unless the client's WebSocket ended without a Close frame: divisor reads and writes
// no frame, so a WebSocket it ends is an abnormal closure (1006) to the client, never a Close frame with a status.
func requireAbnormalClosure(t *testing.T, readFailure error) {
	t.Helper()
	if status := websocket.CloseStatus(readFailure); status != -1 {
		t.Errorf("the client received a Close frame (status %v); divisor must end a WebSocket without one: %v", status, readFailure)
	}
}

// Scenario 2: no byte either way for websocket_idle_timeout closes a WebSocket; a client's Pings, answered by the
// Echo backend's Pongs, are bytes, so a pinging client keeps its WebSocket past several timeouts.
func TestAnIdleWebSocketIsClosedAndAPingingOneOutlivesSeveralIdleTimeouts(t *testing.T) {
	t.Parallel()
	const idleTimeout = 2 * time.Second
	for _, stack := range webSocketListenerStacks {
		t.Run(stack.name, func(t *testing.T) {
			t.Parallel()
			s := startScenario(t, ScenarioSpec{
				Name:                 "ws-idle-" + stack.name,
				TLS:                  stack.tls,
				HTTP2:                stack.http2,
				WebSocketIdleTimeout: idleTimeout,
				Backends:             []BackendSpec{{ID: "a"}},
			})

			silent, _ := s.openWebSocket(t, "/ws")
			pinging, _ := s.openWebSocket(t, "/ws")
			silentSince := time.Now()

			pingingStoppedAt := silentSince.Add(4 * idleTimeout)
			for time.Now().Before(pingingStoppedAt) {
				ctx, cancel := context.WithTimeout(context.Background(), webSocketTimeout)
				err := pinging.conn.Ping(ctx)
				cancel()
				if err != nil {
					t.Fatalf("a Ping %s after the WebSocket opened got no Pong: %v", time.Since(silentSince), err)
				}
				time.Sleep(idleTimeout / 4)
			}
			pinging.requireEcho(t, websocket.MessageText, []byte("still open after four idle timeouts"))

			// Loose bounds: the container's timer is measured from the host.
			silentEnd := silent.requireClosedWithin(t, time.Second)
			if silentFor := silentEnd.at.Sub(silentSince); silentFor < idleTimeout/2 || silentFor > idleTimeout+5*time.Second {
				t.Errorf("the silent WebSocket closed after %s, want about websocket_idle_timeout (%s)", silentFor, idleTimeout)
			}
			requireAbnormalClosure(t, silentEnd.err)

			pingingQuietSince := time.Now()
			pingingEnd := pinging.requireClosedWithin(t, idleTimeout+5*time.Second)
			if quietFor := pingingEnd.at.Sub(pingingQuietSince); quietFor < idleTimeout/2 {
				t.Errorf("the WebSocket closed %s after its last byte, want about websocket_idle_timeout (%s)", quietFor, idleTimeout)
			}
			requireAbnormalClosure(t, pingingEnd.err)
		})
	}
}

// A frame's header for a payload under 126 bytes is 2 bytes, plus a 4-byte mask on every frame a client sends
// (RFC 6455 5.2).
const (
	serverFrameOverhead = 2
	clientFrameOverhead = 2 + 4
)

// Scenario 3: SIGTERM ends an open WebSocket and an open event stream at once, when the drain begins, so divisor
// exits 0 well inside graceful_shutdown_timeout (30s) and each still gets its Access log line.
func TestSIGTERMEndsAnOpenWebSocketAndAnOpenEventStreamAtOnce(t *testing.T) {
	t.Parallel()
	for _, stack := range listenerStacks {
		t.Run(stack.name, func(t *testing.T) {
			t.Parallel()
			s := startScenario(t, ScenarioSpec{
				Name:      "ws-sigterm-" + stack.name,
				HTTP2:     stack.http2,
				Streaming: true,
				AccessLog: true,
				Backends:  []BackendSpec{{ID: "a"}},
			})

			client, _ := s.openWebSocket(t, "/ws")
			message := []byte("before the SIGTERM")
			client.requireEcho(t, websocket.MessageText, message)

			resp, err := s.NewClient(60 * time.Second).Get(s.BaseURL + "/stream?frames=600&interval=" + streamFrameInterval.String())
			if err != nil {
				t.Fatalf("event stream request failed: %v", err)
			}
			defer resp.Body.Close()
			frames := bufio.NewReader(resp.Body)
			if frame, err := readEventFrame(frames); err != nil || frame != "data: 0\n\n" {
				t.Fatalf("first frame = %q, err %v; want data: 0", frame, err)
			}
			eventStreamEnd := make(chan receivedMessage, 1)
			go func() {
				_, err := io.ReadAll(frames)
				eventStreamEnd <- receivedMessage{err: err, at: time.Now()}
			}()

			terminatedAt := time.Now()
			s.TerminateDivisor(t)

			webSocketEnd := client.requireClosedWithin(t, webSocketTimeout)
			requireAbnormalClosure(t, webSocketEnd.err)
			var streamEnd receivedMessage
			select {
			case streamEnd = <-eventStreamEnd:
			case <-time.After(webSocketTimeout):
				t.Fatalf("the event stream was still open %s after SIGTERM", webSocketTimeout)
			}
			if streamEnd.err == nil {
				t.Errorf("the event stream ended cleanly at SIGTERM; the client must see it cut")
			}
			// Loose bounds: the container's clock is read from the host, and the timeout they must not wait for is 30s.
			const atOnce = 5 * time.Second
			if after := webSocketEnd.at.Sub(terminatedAt); after > atOnce {
				t.Errorf("the WebSocket closed %s after SIGTERM, want at once", after)
			}
			if after := streamEnd.at.Sub(terminatedAt); after > atOnce {
				t.Errorf("the event stream was cut %s after SIGTERM, want at once", after)
			}
			if code := s.WaitDivisorExit(t, 35*time.Second); code != 0 {
				t.Errorf("divisor exited with code %d after SIGTERM, want 0", code)
			}
			if elapsed := time.Since(terminatedAt); elapsed > 10*time.Second {
				t.Errorf("divisor exited %s after SIGTERM; an open WebSocket and event stream must not hold the drain", elapsed)
			}

			webSocketLines := accessLogLinesByPath(t, s, "/ws")["/ws"]
			if len(webSocketLines) != 1 {
				t.Fatalf("got %d Access log lines for /ws, want 1: %v", len(webSocketLines), webSocketLines)
			}
			if webSocketLines[0]["status"] != float64(http.StatusSwitchingProtocols) {
				t.Errorf("the WebSocket's status = %v, want 101", webSocketLines[0]["status"])
			}
			if bytesIn, want := webSocketLines[0]["bytes_in"], float64(clientFrameOverhead+len(message)); bytesIn != want {
				t.Errorf("the WebSocket's bytes_in = %v, want %v: the one message the client sent", bytesIn, want)
			}
			if bytesOut, want := webSocketLines[0]["bytes_out"], float64(serverFrameOverhead+len(message)); bytesOut != want {
				t.Errorf("the WebSocket's bytes_out = %v, want %v: the one message echoed", bytesOut, want)
			}
			streamLines := accessLogLinesForStreamRequests(t, s)
			if len(streamLines) != 1 {
				t.Fatalf("got %d Access log lines for /stream, want 1: %v", len(streamLines), streamLines)
			}
			if streamLines[0]["status"] != float64(http.StatusOK) {
				t.Errorf("the event stream's status = %v, want 200", streamLines[0]["status"])
			}
		})
	}
}

// Scenario 4: a killed Backend's WebSockets close while the others carry on, and every client reconnecting gets a
// 101 from another Backend: a handshake that cannot connect to the killed one is Retried, as any request is. No
// Probe runs, so the killed Backend stays in rotation and the Retry is what every third handshake relies on.
func TestAKilledBackendsWebSocketsCloseAndTheirClientsReconnectToAnotherBackend(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:             "ws-kill",
		Type:             "round-robin",
		ExposeMonitoring: true,
		Backends:         []BackendSpec{{ID: "a"}, {ID: "b"}, {ID: "c"}},
	})

	const webSocketsPerBackend = 3
	clientsByBackend := map[string][]*webSocketClient{}
	for range webSocketsPerBackend * len(s.Backends) {
		client, _ := s.openWebSocket(t, "/ws")
		clientsByBackend[client.servedBy] = append(clientsByBackend[client.servedBy], client)
	}
	for _, backend := range s.Backends {
		if got := len(clientsByBackend[backend.ID]); got != webSocketsPerBackend {
			t.Fatalf("round-robin opened %d WebSockets to %s, want %d (by Backend: %v)", got, backend.ID, webSocketsPerBackend, clientsByBackend)
		}
	}

	s.KillBackend(t, "c")
	for _, client := range clientsByBackend["c"] {
		client.requireClosedWithin(t, webSocketTimeout)
	}
	for _, survivor := range []string{"a", "b"} {
		for _, client := range clientsByBackend[survivor] {
			client.requireEcho(t, websocket.MessageText, []byte("still open on "+survivor))
		}
	}

	const extraHandshakes = 12
	var failed []string
	for i := range webSocketsPerBackend + extraHandshakes {
		client, resp, err := s.dialWebSocket("/ws")
		switch {
		case err != nil:
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			failed = append(failed, fmt.Sprintf("handshake %d: status %d, %v", i, status, err))
		case client.servedBy == "c" || client.servedBy == "":
			failed = append(failed, fmt.Sprintf("handshake %d: a 101 from %q", i, client.servedBy))
		default:
			t.Cleanup(func() { client.conn.CloseNow() })
			client.requireEcho(t, websocket.MessageText, []byte("reconnected to "+client.servedBy))
		}
	}
	if len(failed) > 0 {
		t.Errorf("%d of %d handshakes after the kill got no 101 from a live Backend: %v", len(failed), webSocketsPerBackend+extraHandshakes, failed)
	}
	samples, err := scrapeMetrics(s)
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	failedConnects := samples[backendFailuresSeries(s, s.Backend("c"), "connect")]
	if failedConnects == 0 {
		t.Errorf("no handshake was Retried after failing to connect to the killed Backend; round-robin should have picked it for some")
	}
	t.Logf("%v handshakes failed to connect to the killed Backend and were Retried", failedConnects)
}

// Scenario 5: with disable_websockets, a handshake is an ordinary request: the Echo backend gets a plain GET without
// Upgrade, and the client its plain answer instead of a 101.
func TestWithWebSocketsDisabledAHandshakeGetsTheBackendsPlainAnswer(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:              "ws-disabled",
		DisableWebSockets: true,
		Backends:          []BackendSpec{{ID: "a"}},
	})

	_, resp, err := s.dialWebSocket("/ws")
	if !errors.Is(err, websocket.ErrBadStatus) || resp.StatusCode != http.StatusOK {
		t.Fatalf("the WebSocket client's handshake got %v; want the Backend's 200", err)
	}

	res := s.MustEcho(t, http.MethodGet, "/ws", nil, http.Header{
		"Connection":            {"Upgrade"},
		"Upgrade":               {"websocket"},
		"Sec-Websocket-Version": {"13"},
		"Sec-Websocket-Key":     {"dGhlIHNhbXBsZSBub25jZQ=="},
	})
	if res.Echo.Path != "/ws" || res.Echo.Method != http.MethodGet {
		t.Errorf("the Echo backend got %s %s, want GET /ws", res.Echo.Method, res.Echo.Path)
	}
	if upgrade := res.Echo.Header("Upgrade"); upgrade != "" {
		t.Errorf("the Echo backend got Upgrade: %q; with WebSockets disabled the handshake must arrive as a plain GET", upgrade)
	}
	if key := res.Echo.Header("Sec-Websocket-Key"); key == "" {
		t.Errorf("the Echo backend did not get the client's Sec-WebSocket-Key; only Upgrade is dropped")
	}
}

// Scenario 6: divisor_open_websockets follows the WebSockets open, and a closed WebSocket's Access log line counts
// the bytes it carried each way after the 101: bytes_in to the Backend, bytes_out to the client.
func TestOpenWebSocketsAreGaugedAndAClosedOnesAccessLogLineCountsItsBytes(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:             "ws-observed",
		ExposeMonitoring: true,
		AccessLog:        true,
		Backends:         []BackendSpec{{ID: "a"}},
	})
	openWebSockets := backendSeries(s, "divisor_open_websockets", s.Backend("a"))
	requireOpenWebSockets := func(want float64) {
		t.Helper()
		eventually(t, webSocketTimeout, "divisor_open_websockets follows the WebSockets open", func() error {
			samples, err := scrapeMetrics(s)
			if err != nil {
				return err
			}
			return requireSample(samples, openWebSockets, want)
		})
	}

	requireOpenWebSockets(0)
	chatty, _ := s.openWebSocket(t, "/ws")
	silent, _ := s.openWebSocket(t, "/ws")
	requireOpenWebSockets(2)

	messages := []string{"first message", "a second, longer message"}
	var bytesToTheBackend, bytesToTheClient int
	for _, message := range messages {
		chatty.requireEcho(t, websocket.MessageText, []byte(message))
		bytesToTheBackend += clientFrameOverhead + len(message)
		bytesToTheClient += serverFrameOverhead + len(message)
	}
	if lines := accessLogLinesByPath(t, s, "/ws")["/ws"]; len(lines) != 0 {
		t.Errorf("an Access log line arrived while the WebSockets were open: %v", lines)
	}

	// CloseNow drops the connection without a Close frame, so the bytes each way are the messages' frames alone.
	chatty.conn.CloseNow()
	requireOpenWebSockets(1)
	silent.conn.CloseNow()
	requireOpenWebSockets(0)

	var lines []map[string]any
	eventually(t, webSocketTimeout, "each closed WebSocket's Access log line arrives on stdout", func() error {
		lines = accessLogLinesByPath(t, s, "/ws")["/ws"]
		if len(lines) != 2 {
			return fmt.Errorf("got %d Access log lines for /ws, want 2", len(lines))
		}
		return nil
	})
	wantBytesByLine := map[float64]float64{float64(bytesToTheBackend): float64(bytesToTheClient), 0: 0}
	for _, line := range lines {
		if line["status"] != float64(http.StatusSwitchingProtocols) {
			t.Errorf("a WebSocket's status = %v, want 101", line["status"])
		}
		bytesIn, _ := line["bytes_in"].(float64)
		wantBytesOut, known := wantBytesByLine[bytesIn]
		if !known || line["bytes_out"] != wantBytesOut {
			t.Errorf("a WebSocket's line has bytes_in %v and bytes_out %v; want %d and %d for the chatty one, 0 and 0 for the silent one",
				line["bytes_in"], line["bytes_out"], bytesToTheBackend, bytesToTheClient)
		}
		delete(wantBytesByLine, bytesIn)
	}
}
