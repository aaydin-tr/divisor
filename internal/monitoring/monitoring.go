package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/aaydin-tr/divisor/internal/server"
	"github.com/fasthttp/router"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	gopsutilProcess "github.com/shirou/gopsutil/v4/process"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
	"go.uber.org/zap"
)

type Monitoring struct {
	Backends            []types.ProxyStat `json:"backends"`
	Memory              MemStats          `json:"memory"`
	Cpu                 CPUStats          `json:"cpu"`
	TotalGoroutine      int               `json:"total_goroutine"`
	OpenConnectionCount int32             `json:"open_conn_count"`
}

type CPUStats struct {
	ProcessPercent float64 `json:"process_percent"`
	TotalPercent   float64 `json:"total_percent"`
}

type MemStats struct {
	ProcessPercent float32 `json:"process_percent"`
	TotalPercent   float64 `json:"total_percent"`
	ProcessMB      float64 `json:"process_mb"`
}

// ClientConnectionsCounter is the one thing monitoring needs from the running
// server, whichever stack serves it; measured is false where the stack cannot count.
type ClientConnectionsCounter interface {
	ClientConnectionsCount() (count int32, measured bool)
}

// StatsAndMetricsSource is what the Monitoring server reads from the Pool and its
// Balancer: /stats and the dashboard read Stats, /metrics reads Metrics.
type StatsAndMetricsSource interface {
	Stats() []types.ProxyStat
	Metrics() types.Metrics
}

// systemStats is the part of a snapshot read from the OS through gopsutil,
// the only part that can fail.
type systemStats struct {
	Cpu    CPUStats
	Memory MemStats
}

type systemStatsReader func() (systemStats, error)

// statsCollector assembles Monitoring snapshots. Backend rows and the
// connection count come from the process itself and are always current; the
// system stats keep their last good values when a read fails, so one gopsutil
// hiccup never publishes a zeroed snapshot.
type statsCollector struct {
	connections     ClientConnectionsCounter
	statsAndMetrics StatsAndMetricsSource
	readSystem      systemStatsReader

	mu             sync.Mutex
	lastGoodSystem systemStats
}

func newStatsCollector(connections ClientConnectionsCounter, statsAndMetrics StatsAndMetricsSource, readSystem systemStatsReader) *statsCollector {
	return &statsCollector{connections: connections, statsAndMetrics: statsAndMetrics, readSystem: readSystem}
}

func (c *statsCollector) Snapshot() Monitoring {
	system := c.systemStatsKeepingLastGood()
	openConnectionCount, _ := c.connections.ClientConnectionsCount()
	return Monitoring{
		Backends:            c.statsAndMetrics.Stats(),
		TotalGoroutine:      runtime.NumGoroutine(),
		OpenConnectionCount: openConnectionCount,
		Cpu:                 system.Cpu,
		Memory:              system.Memory,
	}
}

func (c *statsCollector) systemStatsKeepingLastGood() systemStats {
	system, err := c.readSystem()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		zap.S().Errorf("System stats unavailable, reporting the last good values: %v", err)
	} else {
		c.lastGoodSystem = system
	}
	return c.lastGoodSystem
}

var processID = os.Getpid()

// minimumProcessCPUWindow keeps a read right after another from dividing one CPU accounting tick by a
// near-empty window.
const minimumProcessCPUWindow = time.Second

// osSystemStatsReader keeps one gopsutil Process, whose Percent(0) measures
// the CPU the process used since the previous measurement.
type osSystemStatsReader struct {
	mu                   sync.Mutex
	process              *gopsutilProcess.Process
	processCPUPercent    float64
	processCPUMeasuredAt time.Time
}

func (r *osSystemStatsReader) ReadSystemStats() (systemStats, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.measureProcessCPU(); err != nil {
		return systemStats{}, err
	}

	var stats systemStats
	stats.Cpu.ProcessPercent = r.processCPUPercent

	totalCpuUsage, err := cpu.Percent(0, false)
	if err != nil {
		return systemStats{}, fmt.Errorf("total cpu percent: %w", err)
	}
	if len(totalCpuUsage) == 0 {
		return systemStats{}, fmt.Errorf("total cpu percent: no cpu reported")
	}
	stats.Cpu.TotalPercent = totalCpuUsage[0]

	virtualMemory, err := mem.VirtualMemory()
	if err != nil {
		return systemStats{}, fmt.Errorf("virtual memory: %w", err)
	}
	processMemoryPercent, err := r.process.MemoryPercent()
	if err != nil {
		return systemStats{}, fmt.Errorf("process memory percent: %w", err)
	}

	stats.Memory.ProcessMB = float64(processMemoryPercent * float32(ByteToMB(virtualMemory.Total)) / 100) //nolint:mnd
	stats.Memory.ProcessPercent = processMemoryPercent
	stats.Memory.TotalPercent = virtualMemory.UsedPercent
	return stats, nil
}

func (r *osSystemStatsReader) measureProcessCPU() error {
	if r.process == nil {
		return r.startMeasuringProcessCPU()
	}
	if time.Since(r.processCPUMeasuredAt) < minimumProcessCPUWindow {
		return nil
	}
	processCPUPercent, err := r.process.Percent(0)
	if err != nil {
		return fmt.Errorf("process cpu percent: %w", err)
	}
	r.processCPUPercent = processCPUPercent
	r.processCPUMeasuredAt = time.Now()
	return nil
}

// startMeasuringProcessCPU primes Percent(0), which answers 0 on its first call, and reports the average
// since the process started until a first window is measured.
func (r *osSystemStatsReader) startMeasuringProcessCPU() error {
	process, err := gopsutilProcess.NewProcess(int32(processID))
	if err != nil {
		return fmt.Errorf("process %d: %w", processID, err)
	}
	averageSinceProcessStart, err := process.CPUPercent()
	if err != nil {
		return fmt.Errorf("process cpu percent: %w", err)
	}
	if _, err := process.Percent(0); err != nil {
		return fmt.Errorf("process cpu percent: %w", err)
	}
	r.process = process
	r.processCPUPercent = averageSinceProcessStart
	r.processCPUMeasuredAt = time.Now()
	return nil
}

// Server is the monitoring HTTP server (dashboard, /stats, /metrics, probe
// endpoints). Start binds and serves it; once Shutdown returns, nothing it
// serves touches the Pool.
type Server struct {
	httpServer *fasthttp.Server
	// ready gates /ready only. Backend health never does: zero Alive
	// Backends is divisor working, and gating on it risks a bootstrap deadlock.
	ready        atomic.Bool
	boundAddress string
}

// Address is the address the server is bound to: the port the system picked when Start was given port 0.
func (s *Server) Address() string { return s.boundAddress }

// Start binds addr synchronously, so a bind failure is reported to the
// caller instead of being logged from a goroutine. servedCertificate is nil with TLS off.
func Start(connections ClientConnectionsCounter, statsAndMetrics StatsAndMetricsSource, servedCertificate *certificate.ServedCertificate, addr string) (*Server, error) {
	return start(connections, statsAndMetrics, servedCertificate, addr, (&osSystemStatsReader{}).ReadSystemStats)
}

func start(
	connections ClientConnectionsCounter, statsAndMetrics StatsAndMetricsSource, servedCertificate *certificate.ServedCertificate,
	addr string, readSystem systemStatsReader,
) (*Server, error) {
	listener, err := server.Listen(addr)
	if err != nil {
		return nil, fmt.Errorf("monitoring server listen on %s: %w", addr, err)
	}

	s := &Server{boundAddress: listener.Addr().String()}
	s.httpServer = newMonitoringHTTPServer(
		newStatsCollector(connections, statsAndMetrics, readSystem),
		&metricsCollector{clientConnections: connections, statsAndMetrics: statsAndMetrics},
		servedCertificate,
		&s.ready)
	s.ready.Store(true)
	go s.serve(listener, addr)
	return s, nil
}

// MarkNotReady flips /ready to 503; the entrypoint calls it the moment
// graceful shutdown begins, so orchestrators stop routing new traffic.
func (s *Server) MarkNotReady() { s.ready.Store(false) }

func newMonitoringHTTPServer(
	statsCollector *statsCollector, metricsCollector *metricsCollector, servedCertificate *certificate.ServedCertificate, ready *atomic.Bool,
) *fasthttp.Server {
	r := router.New()
	r.GET("/", func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set("Content-Type", "text/html")
		ctx.Response.SetBodyString(index)
	})

	r.GET("/assets/chart.umd.js", func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set("Content-Type", "text/javascript; charset=utf-8")
		ctx.Response.SetBodyRaw(chartJS)
	})

	r.GET("/healthz", func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(fasthttp.StatusOK)
	})

	r.GET("/ready", func(ctx *fasthttp.RequestCtx) {
		if ready.Load() {
			ctx.SetStatusCode(fasthttp.StatusOK)
		} else {
			ctx.SetStatusCode(fasthttp.StatusServiceUnavailable)
		}
	})

	r.GET("/stats", func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set("Content-Type", "application/json")
		body, err := json.Marshal(statsCollector.Snapshot())
		if err != nil {
			zap.S().Errorf("Error while parsing json, err: %v", err)
			return
		}
		ctx.Response.SetBodyRaw(body)
	})

	r.GET("/metrics", fasthttpadaptor.NewFastHTTPHandler(newMetricsHandler(metricsCollector, servedCertificate)))

	return &fasthttp.Server{
		Handler:               r.Handler,
		MaxIdleWorkerDuration: 15 * time.Second,
		TCPKeepalivePeriod:    15 * time.Second,
		TCPKeepalive:          true,
		NoDefaultServerHeader: true,
	}
}

// newMetricsHandler serves the default registry (go_*, process_*, promhttp_*) beside this server's own
// registry, so more than one Monitoring server can run in one process.
func newMetricsHandler(collector *metricsCollector, servedCertificate *certificate.ServedCertificate) http.Handler {
	divisorSeries := prometheus.NewRegistry()
	divisorSeries.MustRegister(collector)
	if servedCertificate != nil {
		divisorSeries.MustRegister(newCertificateExpiryGauge(servedCertificate))
	}
	gatherers := prometheus.Gatherers{prometheus.DefaultGatherer, divisorSeries}
	return promhttp.InstrumentMetricHandler(prometheus.DefaultRegisterer, promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{}))
}

func (s *Server) serve(listener net.Listener, addr string) {
	zap.S().Infof("Monitoring server is running on http://%s", addr)
	// fasthttp returns nil from Serve once Shutdown closes the listener.
	if err := s.httpServer.Serve(listener); err != nil {
		zap.S().Errorf("Monitoring server stopped serving: %s", err)
	}
}

// Shutdown waits within ctx for the requests in flight, a scrape included,
// and closes the listener. Safe to call more than once.
func (s *Server) Shutdown(ctx context.Context) error {
	// Defensive: Shutdown alone must never leave /ready answering 200.
	s.MarkNotReady()
	return s.httpServer.ShutdownWithContext(ctx)
}

func ByteToMB(b uint64) uint64 {
	return b / 1024 / 1024 //nolint:mnd
}
