package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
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

type shutdownRecordingLoadBalancer struct {
	core.LoadBalancer
	shutDown atomic.Bool
}

func (b *shutdownRecordingLoadBalancer) Shutdown() error {
	b.shutDown.Store(true)
	return b.LoadBalancer.Shutdown()
}

// startEventStreamBackend holds every event stream at eventStreamPath open until divisor closes it, and answers its
// Probes.
func startEventStreamBackend(t *testing.T) *httptest.Server {
	t.Helper()
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != eventStreamPath {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 0\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	backend.Config.BaseContext = func(net.Listener) context.Context { return t.Context() }
	backend.Start()
	t.Cleanup(func() {
		backend.CloseClientConnections()
		backend.Close()
	})
	return backend
}

const eventStreamPath = "/events"

func TestGracefulShutdownWithOnlyEventStreamsOpenCompletesWellInsideItsTimeout(t *testing.T) {
	const gracefulShutdownTimeout = 30 * time.Second
	accessLogCore, accessLog := observer.New(zapcore.InfoLevel)
	t.Cleanup(logger.ReplaceAccessLogger(zap.New(accessLogCore)))
	backend := startEventStreamBackend(t)
	cfg := &config.Config{
		Host:     "127.0.0.1",
		Port:     "0",
		Backends: []config.Backend{{Url: backend.URL}},
		Server:   config.Server{Streaming: true, GracefulShutdownTimeout: gracefulShutdownTimeout},
	}
	require.NoError(t, cfg.PrepareConfig())

	balancer := &shutdownRecordingLoadBalancer{LoadBalancer: core.NewBalancer(cfg, nil, proxy.NewProxyClient)}
	ln, err := server.Listen(cfg.GetAddr())
	require.NoError(t, err)
	srv, _, err := server.Start(cfg, balancer, ln, nil)
	require.NoError(t, err)
	monitoringServer, err := monitoring.Start(srv, balancer, nil, "127.0.0.1:0")
	require.NoError(t, err)

	const openEventStreams = 3
	for range openEventStreams {
		res, err := http.Get("http://" + ln.Addr().String() + eventStreamPath) //nolint:noctx
		require.NoError(t, err)
		t.Cleanup(func() { _ = res.Body.Close() })
		frame, err := bufio.NewReader(res.Body).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "data: 0\n", frame)
	}

	shutdownStarted := time.Now()
	require.NoError(t, performGracefulShutdown(srv, monitoringServer, func() {}, balancer, gracefulShutdownTimeout))

	assert.Less(t, time.Since(shutdownStarted), 2*time.Second)
	assert.Equal(t, openEventStreams, accessLog.Len(), "every event stream the drain cut has its Access log line")
	assert.True(t, balancer.shutDown.Load(), "the load balancer's shutdown step ran")
	_, err = net.DialTimeout("tcp", monitoringServer.Address(), time.Second)
	assert.Error(t, err, "the monitoring server's shutdown step ran")
}
