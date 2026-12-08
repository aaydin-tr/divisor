package monitoring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fixedStatsAndMetrics struct{}

func (fixedStatsAndMetrics) Stats() []types.ProxyStat {
	return []types.ProxyStat{{Addr: "backend-a:80", TotalReqCount: 7, IsHostAlive: true}}
}
func (fixedStatsAndMetrics) Metrics() types.Metrics { return types.Metrics{} }

type fixedConnections int32

func (c fixedConnections) ClientConnectionsCount() (count int32, measured bool) {
	return int32(c), true
}

// anyFreePort lets the system pick the Monitoring server's port at bind time; Server.Address reads it back.
const anyFreePort = "127.0.0.1:0"

func TestSnapshotKeepsLastGoodSystemStatsOnError(t *testing.T) {
	var readShouldFail atomic.Bool
	good := systemStats{Cpu: CPUStats{ProcessPercent: 12.5, TotalPercent: 40}, Memory: MemStats{ProcessPercent: 3, TotalPercent: 55, ProcessMB: 128}}
	read := func() (systemStats, error) {
		if readShouldFail.Load() {
			return systemStats{}, errors.New("gopsutil hiccup")
		}
		return good, nil
	}
	balancer := fixedStatsAndMetrics{}
	collector := newStatsCollector(fixedConnections(3), balancer, read)

	first := collector.Snapshot()
	assert.Equal(t, good.Cpu, first.Cpu)
	assert.Equal(t, good.Memory, first.Memory)

	readShouldFail.Store(true)
	second := collector.Snapshot()
	assert.Equal(t, good.Cpu, second.Cpu, "a failed read keeps the last good CPU values")
	assert.Equal(t, good.Memory, second.Memory, "a failed read keeps the last good memory values")
	assert.Len(t, second.Backends, 1, "Backend rows never depend on the system stats read")
	assert.Equal(t, int32(3), second.OpenConnectionCount)
	assert.Positive(t, second.TotalGoroutine)
}

func TestSnapshotBeforeAnySuccessfulReadReportsZeroSystemStats(t *testing.T) {
	read := func() (systemStats, error) { return systemStats{}, errors.New("never works") }
	collector := newStatsCollector(fixedConnections(0), fixedStatsAndMetrics{}, read)

	snapshot := collector.Snapshot()
	assert.Equal(t, CPUStats{}, snapshot.Cpu)
	assert.Len(t, snapshot.Backends, 1)
}

func TestStartServesStatsAndShutdownClosesTheListener(t *testing.T) {
	balancer := fixedStatsAndMetrics{}
	read := func() (systemStats, error) { return systemStats{Cpu: CPUStats{TotalPercent: 1}}, nil }

	s, err := start(fixedConnections(2), balancer, nil, anyFreePort, read)
	require.NoError(t, err)
	addr := s.Address()

	res, err := http.Get(fmt.Sprintf("http://%s/stats", addr))
	require.NoError(t, err)
	defer res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
	var body Monitoring
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	assert.Equal(t, "backend-a:80", body.Backends[0].Addr)
	assert.Equal(t, int32(2), body.OpenConnectionCount)
	assert.Equal(t, float64(1), body.Cpu.TotalPercent)

	metrics, err := http.Get(fmt.Sprintf("http://%s/metrics", addr))
	require.NoError(t, err)
	metrics.Body.Close()
	assert.Equal(t, http.StatusOK, metrics.StatusCode)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
	require.NoError(t, s.Shutdown(ctx), "Shutdown is idempotent")

	_, err = http.Get(fmt.Sprintf("http://%s/stats", addr))
	assert.Error(t, err, "the monitoring listener is closed after Shutdown")
}

func probeStatus(t *testing.T, addr, path string) int {
	t.Helper()
	res, err := http.Get(fmt.Sprintf("http://%s%s", addr, path))
	require.NoError(t, err)
	res.Body.Close()
	return res.StatusCode
}

func TestProbeEndpointTransitionsAcrossLifecycle(t *testing.T) {
	s, err := start(fixedConnections(0), fixedStatsAndMetrics{}, nil, anyFreePort, func() (systemStats, error) { return systemStats{}, nil })
	require.NoError(t, err)
	addr := s.Address()

	assert.Equal(t, http.StatusOK, probeStatus(t, addr, "/healthz"), "liveness answers 200 while serving")
	assert.Equal(t, http.StatusOK, probeStatus(t, addr, "/ready"), "readiness answers 200 once the listener is bound")

	s.MarkNotReady()
	assert.Equal(t, http.StatusServiceUnavailable, probeStatus(t, addr, "/ready"), "readiness flips to 503 the moment graceful shutdown begins")
	assert.Equal(t, http.StatusOK, probeStatus(t, addr, "/healthz"), "liveness stays 200 while the process drains")
	assert.Equal(t, http.StatusOK, probeStatus(t, addr, "/stats"), "the monitoring server still serves during the drain")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
	_, err = http.Get(fmt.Sprintf("http://%s/healthz", addr))
	assert.Error(t, err, "the monitoring listener is closed after Shutdown")
}

// flippableStatsAndMetrics reports one Backend whose liveness the test flips.
type flippableStatsAndMetrics struct{ backendAlive atomic.Bool }

func (b *flippableStatsAndMetrics) Metrics() types.Metrics { return types.Metrics{} }
func (b *flippableStatsAndMetrics) Stats() []types.ProxyStat {
	return []types.ProxyStat{{Addr: "backend-a:80", IsHostAlive: b.backendAlive.Load()}}
}

func TestBackendLivenessGatesNeitherProbeEndpoint(t *testing.T) {
	balancer := &flippableStatsAndMetrics{}
	balancer.backendAlive.Store(true)
	s, err := start(fixedConnections(0), balancer, nil, anyFreePort, func() (systemStats, error) { return systemStats{}, nil })
	require.NoError(t, err)
	addr := s.Address()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Shutdown(ctx) //nolint:errcheck
	}()

	for _, backendAlive := range []bool{true, false, true} {
		balancer.backendAlive.Store(backendAlive)
		assert.Equal(t, http.StatusOK, probeStatus(t, addr, "/healthz"), "backendAlive=%t must not gate liveness", backendAlive)
		assert.Equal(t, http.StatusOK, probeStatus(t, addr, "/ready"), "backendAlive=%t must not gate readiness: zero Alive Backends is divisor working", backendAlive)
	}
}

func TestStartReportsBindFailure(t *testing.T) {
	s, err := start(fixedConnections(0), fixedStatsAndMetrics{}, nil, "256.0.0.1:1", func() (systemStats, error) { return systemStats{}, nil })
	require.Error(t, err)
	assert.Nil(t, s)
}
