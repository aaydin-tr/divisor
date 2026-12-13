package proxy

import (
	"bufio"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// webSocketEndCause is why a WebSocket ended, as the debug line names it.
type webSocketEndCause string

const (
	webSocketEndClientClosed  webSocketEndCause = "client closed"
	webSocketEndBackendClosed webSocketEndCause = "backend closed"
	webSocketEndClientFailed  webSocketEndCause = "client failed"
	webSocketEndBackendFailed webSocketEndCause = "backend failed"
)

// webSocketEnd is how a WebSocket ended and the bytes it wrote to each side after the switch.
type webSocketEnd struct {
	cause          webSocketEndCause
	err            error
	bytesToClient  int64
	bytesToBackend int64
}

// One buffer per direction, as net/http's ReverseProxy copies the two connections of a protocol switch.
const webSocketCopyBufferSize = 32 * 1024

// webSocket is a client connection divisor has switched, and its Backend connection. Its first end cause wins and
// closes both at once: a clean close is never forwarded as a half-close (ADR 0017).
type webSocket struct {
	backend       *ProxyClient
	backendConn   net.Conn
	backendReader *bufio.Reader
	// switchingProtocolsHead is the 101 divisor writes on the client connection, the same on every listener stack.
	switchingProtocolsHead []byte
	bytesToClient          atomic.Int64
	bytesToBackend         atomic.Int64
	// onEnd runs once both copies have stopped, so the byte counts it gets are final.
	onEnd func(webSocketEnd)

	endOnce sync.Once
	end     atomic.Pointer[webSocketEnd]
	// clientConnMu makes a client connection handed over after the end close at once.
	clientConnMu sync.Mutex
	clientConn   net.Conn
	ended        bool

	idleWatch webSocketIdleWatch

	reportOnce        sync.Once
	drainRegistration webSocketDrainRegistration
}

func (h *ProxyClient) newWebSocket(backendConn net.Conn, backendReader *bufio.Reader) *webSocket {
	return &webSocket{backend: h, backendConn: backendConn, backendReader: backendReader, onEnd: h.webSocketEnded}
}

// webSocketEnded runs once per switched WebSocket: it stops being a Pending request of its Backend.
func (h *ProxyClient) webSocketEnded(end webSocketEnd) {
	h.openWebSocketCount.Add(-1)
	h.webSocketPendingRequestCount.Add(-1)
	fields := []any{"backend", h.Addr, "cause", string(end.cause), "bytes_to_client", end.bytesToClient, "bytes_to_backend", end.bytesToBackend}
	if end.cause == webSocketEndClientFailed || end.cause == webSocketEndBackendFailed {
		fields = append(fields, "error", end.err)
	}
	zap.S().Debugw("WebSocket closed", fields...)
}

// OpenWebSocketCount is the WebSockets switched at the Backend that have not ended.
func (h *ProxyClient) OpenWebSocketCount() int64 {
	return h.openWebSocketCount.Load()
}

// closeBeforeTheSwitch is for a Backend's 101 the client never gets: a Middleware or the drain replaced it.
func (w *webSocket) closeBeforeTheSwitch() {
	w.backend.closeHandshakeConnection(w.backendConn)
}

// switchTo marks res as the switch, as a Streamed response's body marks it streamed: the listener stack takes the
// client connection over once the handler returns and hands it to carryBytes.
func (w *webSocket) switchTo(res *fasthttp.Response) {
	setTheWebSocketUpgradeHeaders(&res.Header)
	w.switchingProtocolsHead = res.Header.AppendBytes(nil)
	res.SetBodyStream(w, -1)
	w.backend.openWebSocketCount.Add(1)
}

func webSocketOf(res *fasthttp.Response) (*webSocket, bool) {
	switched, isSwitch := res.BodyStream().(*webSocket)
	return switched, isSwitch
}

var errAWebSocketIsNotABody = errors.New("a switched response has no body: its listener stack must take the client connection over")

// Read makes a switch written as an ordinary response fail at once instead of hanging on the WebSocket's bytes.
func (w *webSocket) Read([]byte) (int, error) {
	return 0, errAWebSocketIsNotABody
}

// carryBytes writes the 101 and copies bytes both ways, returning once both copies stopped; clientReader first returns
// what the listener stack already read from the client, so no byte sent behind the handshake is lost.
func (w *webSocket) carryBytes(clientConn net.Conn, clientReader io.Reader) {
	defer w.reportEnd()
	if !w.attachClientConn(clientConn) {
		return
	}
	w.idleWatch.start(w.backend.webSocketIdleTimeout, func() { w.endWith(webSocketEndIdleTimeout, nil) })
	defer w.idleWatch.stop()
	if _, err := clientConn.Write(w.switchingProtocolsHead); err != nil {
		w.endWith(webSocketEndClientFailed, err)
		return
	}
	backendToClientStopped := make(chan struct{})
	go func() {
		defer close(backendToClientStopped)
		w.copyBytes(w.backendReader, w.idleWatch.writesTo(clientConn, &w.idleWatch.writesToClient), &w.bytesToClient, backendSideOfAWebSocket, clientSideOfAWebSocket)
	}()
	w.copyBytes(clientReader, w.idleWatch.writesTo(w.backendConn, &w.idleWatch.writesToBackend), &w.bytesToBackend, clientSideOfAWebSocket, backendSideOfAWebSocket)
	<-backendToClientStopped
}

// notCarried ends a switched WebSocket whose listener stack could not take the client connection over.
func (w *webSocket) notCarried(err error) {
	w.endWith(webSocketEndClientFailed, err)
	w.reportEnd()
}

func (w *webSocket) attachClientConn(clientConn net.Conn) bool {
	w.clientConnMu.Lock()
	defer w.clientConnMu.Unlock()
	if w.ended {
		clientConn.Close()
		return false
	}
	w.clientConn = clientConn
	return true
}

// webSocketSide names the end causes of one side of a WebSocket.
type webSocketSide struct {
	closed webSocketEndCause
	failed webSocketEndCause
}

var (
	clientSideOfAWebSocket  = webSocketSide{closed: webSocketEndClientClosed, failed: webSocketEndClientFailed}
	backendSideOfAWebSocket = webSocketSide{closed: webSocketEndBackendClosed, failed: webSocketEndBackendFailed}
)

// copyBytes writes what it read before it ends the WebSocket on the read's error: the last bytes a closing side
// sent reach the other side before its connection closes.
func (w *webSocket) copyBytes(from io.Reader, to io.Writer, forwardedBytes *atomic.Int64, fromSide, toSide webSocketSide) {
	buffer := make([]byte, webSocketCopyBufferSize)
	for {
		readCount, readErr := from.Read(buffer)
		if readCount > 0 {
			writtenCount, writeErr := to.Write(buffer[:readCount])
			forwardedBytes.Add(int64(writtenCount))
			if writeErr != nil {
				w.endWith(toSide.failed, writeErr)
				return
			}
		}
		if readErr != nil {
			cause := fromSide.failed
			if errors.Is(readErr, io.EOF) {
				cause = fromSide.closed
			}
			w.endWith(cause, readErr)
			return
		}
	}
}

// endWith ends the WebSocket unless it has ended already: it closes both connections, which stops both copies.
func (w *webSocket) endWith(cause webSocketEndCause, err error) {
	w.endOnce.Do(func() {
		w.end.Store(&webSocketEnd{cause: cause, err: err})
		w.clientConnMu.Lock()
		w.ended = true
		clientConn := w.clientConn
		w.clientConnMu.Unlock()
		w.backendConn.Close()
		if clientConn != nil {
			clientConn.Close()
		}
	})
}

// reportEnd runs onEnd once, whoever reports: the drain reports a WebSocket no listener stack carries.
func (w *webSocket) reportEnd() {
	w.reportOnce.Do(func() {
		end := *w.end.Load()
		end.bytesToClient, end.bytesToBackend = w.bytesToClient.Load(), w.bytesToBackend.Load()
		w.onEnd(end)
		w.leaveTheDrain()
	})
}
