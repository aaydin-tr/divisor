package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core"
	"github.com/aaydin-tr/divisor/internal/monitoring"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/internal/server"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// startWebSocketBackend switches every WebSocket handshake and holds it open until divisor closes it, and answers
// its Probes.
func startWebSocketBackend(t *testing.T) *httptest.Server {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			return
		}
		conn, buffers, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = io.Copy(io.Discard, buffers)
	}))
	t.Cleanup(backend.Close)
	return backend
}

func openWebSocketThrough(t *testing.T, divisorAddress string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", divisorAddress)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, "GET /chat HTTP/1.1\r\nHost: chat.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	require.NoError(t, err)
	switched, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, switched.StatusCode)
	return conn
}

func TestGracefulShutdownWithOnlyWebSocketsOpenCompletesWellInsideItsTimeout(t *testing.T) {
	const gracefulShutdownTimeout = 30 * time.Second
	accessLogCore, accessLog := observer.New(zapcore.InfoLevel)
	t.Cleanup(logger.ReplaceAccessLogger(zap.New(accessLogCore)))
	backend := startWebSocketBackend(t)
	cfg := &config.Config{
		Host:     "127.0.0.1",
		Port:     "0",
		Backends: []config.Backend{{Url: backend.URL}},
		Server:   config.Server{GracefulShutdownTimeout: gracefulShutdownTimeout},
	}
	require.NoError(t, cfg.PrepareConfig())

	balancer := &shutdownRecordingLoadBalancer{LoadBalancer: core.NewBalancer(cfg, nil, proxy.NewProxyClient)}
	ln, err := server.Listen(cfg.GetAddr())
	require.NoError(t, err)
	srv, _, err := server.Start(cfg, balancer, ln, nil)
	require.NoError(t, err)
	monitoringServer, err := monitoring.Start(srv, balancer, nil, "127.0.0.1:0")
	require.NoError(t, err)

	const openWebSockets = 3
	var clientConns []net.Conn
	for range openWebSockets {
		clientConns = append(clientConns, openWebSocketThrough(t, ln.Addr().String()))
	}

	shutdownStarted := time.Now()
	require.NoError(t, performGracefulShutdown(srv, monitoringServer, func() {}, balancer, gracefulShutdownTimeout))

	assert.Less(t, time.Since(shutdownStarted), 2*time.Second)
	assert.Equal(t, openWebSockets, accessLog.Len(), "every WebSocket the drain closed has its Access log line")
	assert.True(t, balancer.shutDown.Load(), "the load balancer's shutdown step ran")
	for _, clientConn := range clientConns {
		require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(time.Second)))
		leftOver, err := io.ReadAll(clientConn)
		require.NoError(t, err, "divisor closed the WebSocket")
		assert.Empty(t, leftOver)
	}
}
