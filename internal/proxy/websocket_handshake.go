package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/valyala/fasthttp"
)

var (
	upgradeHeader          = []byte(fasthttp.HeaderUpgrade)
	upgradeToken           = []byte("upgrade")
	webSocketProtocol      = []byte("websocket")
	transferEncodingHeader = []byte(fasthttp.HeaderTransferEncoding)
)

// isWebSocketHandshake is the one handshake rule (ADR 0017), read from the request as it arrived; the
// Sec-WebSocket-* headers are the Backend's to judge.
func isWebSocketHandshake(header *fasthttp.RequestHeader) bool {
	return header.IsGet() && header.IsHTTP11() && upgradesToWebSocketOnly(header) && connectionListsUpgrade(header) &&
		!declaresABody(header)
}

// upgradesToWebSocketOnly: another protocol beside websocket (h2c above all) must never reach a Backend.
func upgradesToWebSocketOnly(header *fasthttp.RequestHeader) bool {
	upgrades := header.PeekAll(helper.B2S(upgradeHeader))
	return len(upgrades) == 1 && namesTheWebSocketProtocol(upgrades[0])
}

func namesTheWebSocketProtocol(upgrade []byte) bool {
	return bytes.EqualFold(bytes.TrimSpace(upgrade), webSocketProtocol)
}

func connectionListsUpgrade(header *fasthttp.RequestHeader) bool {
	for _, value := range header.PeekAll(fasthttp.HeaderConnection) {
		for token := range bytes.SplitSeq(value, helper.S2B(",")) {
			if bytes.EqualFold(bytes.TrimSpace(token), upgradeToken) {
				return true
			}
		}
	}
	return false
}

// declaresABody: a Content-Length above 0, or a Transfer-Encoding of any value (fasthttp reads chunked as length -1).
func declaresABody(header *fasthttp.RequestHeader) bool {
	return header.ContentLength() > 0 || header.ContentLength() == -1 || len(header.PeekBytes(transferEncodingHeader)) > 0
}

// webSocketHandshake is a client request recognized as a WebSocket handshake, from its first Attempt to the switch:
// the Attempt that gets the Backend's 101 leaves its WebSocket here.
type webSocketHandshake struct {
	webSocket *webSocket
}

// webSocketHandshakeKey marks a request whose Attempts forward a handshake: the Attempt carries no field of its own
// for it, which would move every client request's Attempt up an allocation size class.
type webSocketHandshakeKey struct{}

func markAsWebSocketHandshake(req *fasthttp.Request) *webSocketHandshake {
	handshake := &webSocketHandshake{}
	req.SetUserValue(webSocketHandshakeKey{}, handshake)
	return handshake
}

// switchingWebSocket is the WebSocket a handshake's Attempt got a 101 for; nil for a request that is not a handshake.
func (handshake *webSocketHandshake) switchingWebSocket() *webSocket {
	if handshake == nil {
		return nil
	}
	return handshake.webSocket
}

func webSocketHandshakeOf(req *fasthttp.Request) *webSocketHandshake {
	handshake, _ := req.UserValue(webSocketHandshakeKey{}).(*webSocketHandshake)
	return handshake
}

// upgradeHeaders is a request's or a response's header.
type upgradeHeaders interface {
	Set(key, value string)
	SetBytesKV(key, value []byte)
}

// setTheWebSocketUpgradeHeaders sets the two hop-by-hop headers that ask for the switch, on a handshake, and make it,
// on the 101.
func setTheWebSocketUpgradeHeaders(header upgradeHeaders) {
	header.Set(fasthttp.HeaderConnection, "Upgrade")
	header.SetBytesKV(upgradeHeader, webSocketProtocol)
}

var errSwitchToAnotherProtocol = errors.New("the Backend answered a WebSocket handshake with 101 to a protocol other than websocket")

// forwardWebSocketHandshake sends a handshake on a connection of its own: fasthttp's HostClient closes the
// connection a 101 arrives on. proxy_timeout bounds it until the Backend's answer is read, which the Score samples.
func (h *ProxyClient) forwardWebSocketHandshake(handshake *webSocketHandshake, req *fasthttp.Request, res *fasthttp.Response, start, deadline time.Time) error {
	if deadline.IsZero() && h.proxyTimeout > 0 {
		deadline = start.Add(h.proxyTimeout)
	}
	h.webSocketPendingRequestCount.Add(1)
	backendConn, backendReader, err := h.sendWebSocketHandshake(req, res, deadline)
	if err != nil {
		h.webSocketPendingRequestCount.Add(-1)
		h.recordFailure(time.Since(start))
		return err
	}
	if res.StatusCode() != fasthttp.StatusSwitchingProtocols {
		h.closeHandshakeConnection(backendConn)
		h.recordResponseTime(time.Since(start))
		return nil
	}
	if !namesTheWebSocketProtocol(res.Header.PeekBytes(upgradeHeader)) {
		return h.failHandshakeAfterItsAnswer(backendConn, time.Since(start), errSwitchToAnotherProtocol)
	}
	answeredIn := time.Since(start)
	if err := backendConn.SetDeadline(time.Time{}); err != nil {
		return h.failHandshakeAfterItsAnswer(backendConn, answeredIn, err)
	}
	h.recordResponseTime(answeredIn)
	handshake.webSocket = h.newWebSocket(backendConn, backendReader)
	return nil
}

// closeHandshakeConnection closes the connection a handshake went out on when no WebSocket comes of it: the handshake
// is no Pending request any more.
func (h *ProxyClient) closeHandshakeConnection(backendConn net.Conn) {
	backendConn.Close()
	h.webSocketPendingRequestCount.Add(-1)
}

func (h *ProxyClient) failHandshakeAfterItsAnswer(backendConn net.Conn, answeredIn time.Duration, err error) error {
	h.closeHandshakeConnection(backendConn)
	h.recordFailure(answeredIn)
	return err
}

// sendWebSocketHandshake dials the Backend as its connection pool does, writes the handshake and reads the answer
// whole into res; the reader keeps whatever the Backend sent behind a 101.
func (h *ProxyClient) sendWebSocketHandshake(req *fasthttp.Request, res *fasthttp.Response, deadline time.Time) (net.Conn, *bufio.Reader, error) {
	var requestTimeLeft time.Duration
	if !deadline.IsZero() {
		if requestTimeLeft = time.Until(deadline); requestTimeLeft <= 0 {
			return nil, nil, fasthttp.ErrTimeout
		}
	}
	backendConn, err := h.dialBackend(h.Addr, requestTimeLeft)
	if err != nil {
		return nil, nil, err
	}
	if err := backendConn.SetDeadline(deadline); err != nil {
		backendConn.Close()
		return nil, nil, err
	}
	// Divisor writes these two itself, whatever a Middleware did to them: a Middleware refuses a handshake by
	// Short-circuiting.
	setTheWebSocketUpgradeHeaders(&req.Header)
	backendWriter := bufio.NewWriter(backendConn)
	err = req.Write(backendWriter)
	if err == nil {
		err = backendWriter.Flush()
	}
	backendReader := bufio.NewReader(backendConn)
	if err == nil {
		err = res.ReadLimitBody(backendReader, 0)
	}
	if err != nil {
		backendConn.Close()
		return nil, nil, handshakeFailure(err)
	}
	return backendConn, backendReader, nil
}

// handshakeFailure names a failure as the connection pool's forward does, so the failure classification reads both
// alike: a deadline is fasthttp's timeout, a Backend closing before its answer fasthttp's ErrConnectionClosed.
func handshakeFailure(err error) error {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fasthttp.ErrTimeout
	case errors.Is(err, io.EOF):
		return fasthttp.ErrConnectionClosed
	default:
		return err
	}
}
