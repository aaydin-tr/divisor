package proxy

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// newSwitchingBackend answers one WebSocket handshake with a 101 and reports when divisor closes that connection.
func newSwitchingBackend(t *testing.T) (address string, connectionClosed <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	closed := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if _, err := http.ReadRequest(reader); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = io.Copy(io.Discard, reader)
		close(closed)
	}()
	return ln.Addr().String(), closed
}

func webSocketHandshakeCtx() *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&fasthttp.Request{}, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1234}, nil)
	ctx.Request.SetRequestURI("/chat")
	ctx.Request.Header.SetHost("chat.example.com")
	ctx.Request.Header.Set("Connection", "Upgrade")
	ctx.Request.Header.Set("Upgrade", "websocket")
	ctx.Request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	ctx.Request.Header.Set("Sec-WebSocket-Version", "13")
	return ctx
}

// A listener stack may never take over a client connection it switched: fasthttp drops a hijack whose last flush or
// deadline reset fails. The drain still ends that WebSocket, closing its Backend connection.
func TestTheDrainEndsAWebSocketNoListenerStackTookOver(t *testing.T) {
	accessLog := observeAccessLog(t)
	applicationLog := observeDebugLog(t)
	backendAddr, backendConnectionClosed := newSwitchingBackend(t)
	p := newTestProxy(&config.Backend{Url: backendAddr}, nil, nil)
	ctx := webSocketHandshakeCtx()

	require.NoError(t, p.serveClientRequest(ctx))
	require.Equal(t, fasthttp.StatusSwitchingProtocols, ctx.Response.StatusCode())
	require.Equal(t, 1, p.PendingRequests())

	_, _ = within(t, time.Second, func() (struct{}, error) {
		p.clientRequests.BeginDrain()
		return struct{}{}, nil
	})

	requireClosedWithin(t, backendConnectionClosed, "the Backend connection of a WebSocket no listener stack took over")
	closedLines := applicationLog.FilterMessage("WebSocket closed").FilterField(zap.String("backend", backendAddr)).All()
	require.Len(t, closedLines, 1, "the drain returns once the WebSocket closed line is written")
	assert.Equal(t, "shutdown", closedLines[0].ContextMap()["cause"])
	require.Len(t, accessLogLinesFor(accessLog, backendAddr), 1, "the drain returns once the Access log line is written")
	assert.Zero(t, p.PendingRequests())
	assert.Zero(t, p.OpenWebSocketCount())
}
