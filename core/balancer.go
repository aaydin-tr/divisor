package core

import (
	"sync"
	"sync/atomic"
	"time"

	ip_hash "github.com/aaydin-tr/divisor/core/ip-hash"
	least_connection "github.com/aaydin-tr/divisor/core/least-connection"
	least_response_time "github.com/aaydin-tr/divisor/core/least-response-time"
	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/core/random"
	round_robin "github.com/aaydin-tr/divisor/core/round-robin"
	"github.com/aaydin-tr/divisor/core/types"
	w_round_robin "github.com/aaydin-tr/divisor/core/w-round-robin"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

var balancers = map[string]func(*config.Config) pool.Balancer{
	config.RoundRobinType:         round_robin.New,
	config.WeightedRoundRobinType: w_round_robin.New,
	config.IPHashType:             ip_hash.New,
	config.RandomType:             random.New,
	config.LeastConnectionType:    least_connection.New,
	config.LeastResponseTimeType:  least_response_time.New,
}

// LoadBalancer is the Pool plus a Balancer, as the rest of the process sees
// them.
type LoadBalancer interface {
	types.IBalancer
	// Metrics is the read beside Stats that /metrics takes on every scrape.
	Metrics() types.Metrics
	// ApplyReload swaps in an accepted Reload's Backend entries, Probe
	// settings and Lookup interval; calls must not overlap.
	ApplyReload(plan *config.ReloadPlan) types.AppliedReload
	// LookUpResolvedEntries runs one Lookup pass now, as the loop does every resolve_interval.
	LookUpResolvedEntries()
	LookupLoop
	Drain
}

// Drain is the start of the drain as graceful shutdown sees it.
type Drain interface {
	// BeginDrain is proxy.ClientRequestHandler.BeginDrain; graceful shutdown calls it before the server stops.
	BeginDrain()
}

// LookupLoop is the Lookup loop as graceful shutdown sees it.
type LookupLoop interface {
	// StopLookupLoop stops the Lookup loop, waiting for a pass in flight; graceful shutdown calls it first.
	StopLookupLoop()
}

// A client request gets at most this many Retries: 3 Attempts cover a rolling deploy with two Backends
// unreachable at once (ADR 0011).
const maxRetries = 2

type loadBalancer struct {
	pool                 *pool.Pool
	balancer             pool.Balancer
	newBackendProxy      func(entryConfig *config.Backend, dialedAddress string) proxy.IProxyClient
	clientRequestHandler *proxy.ClientRequestHandler
	retryDisabled        bool
	// proxyTimeout is the budget a client request's Attempts share. PrepareConfig never leaves it zero; a test config
	// that skips PrepareConfig does, and then a Retry gets no deadline.
	proxyTimeout               time.Duration
	noAliveBackendRequestCount atomic.Uint64

	// backendSetChangesMu applies a Reload and a Lookup pass's answers one at a time, the Pool's replace included;
	// it guards backendEntries.
	backendSetChangesMu sync.Mutex
	backendEntries      *backendEntries
	// lookupPassMu runs one Lookup pass at a time, so an entry's Lookups never overlap.
	lookupPassMu          sync.Mutex
	lookupInterval        atomic.Int64
	lookupIntervalChanged chan struct{}
	stopLookupLoop        chan struct{}
	lookupLoopDone        chan struct{}
	stopLookupLoopOnce    sync.Once
}

// NewBalancer wires the config into Backends, a Balancer and a Pool. It
// returns nil only when the type is unknown; zero Alive Backends at startup
// is a served state (503 until a Probe lets one Rejoin), so orchestrated
// deploys can start divisor before its Backends.
func NewBalancer(cfg *config.Config, middlewareExecutor *middleware.Executor, proxyFunc proxy.ProxyFunc) LoadBalancer {
	newBalancer, ok := balancers[cfg.Type]
	if !ok {
		zap.S().Errorf("Unknown balancer type %q", cfg.Type)
		return nil
	}

	clientRequestPreparation := proxy.ClientRequestPreparation{
		CustomHeaders:            cfg.CustomHeaders,
		SendBackendAddressAsHost: cfg.Server.HostHeader == config.HostHeaderBackend,
		ServesTLS:                cfg.Server.ServesTLS(),
		TrustedProxies:           cfg.Server.TrustedProxyList,
		DisableWebSockets:        cfg.Server.DisableWebSockets,
	}
	poolAndBalancer := &loadBalancer{
		newBackendProxy: func(entryConfig *config.Backend, dialedAddress string) proxy.IProxyClient {
			return proxyFunc(entryConfig, dialedAddress, cfg.CustomHeaders)
		},
		clientRequestHandler:  proxy.NewClientRequestHandler(clientRequestPreparation, middlewareExecutor),
		retryDisabled:         cfg.Server.DisableRetry,
		proxyTimeout:          cfg.Server.ProxyTimeout,
		lookupIntervalChanged: make(chan struct{}, 1),
		stopLookupLoop:        make(chan struct{}),
		lookupLoopDone:        make(chan struct{}),
	}
	poolAndBalancer.backendEntries = newBackendEntries(cfg.Backends, cfg.LookupFunc, poolAndBalancer.newBackend)

	poolAndBalancer.balancer = newBalancer(cfg)
	poolAndBalancer.pool = pool.NewPool(poolAndBalancer.backendEntries.bootBackendList(), cfg.HealthCheckerFunc, cfg.HealthCheckerTime, poolAndBalancer.balancer)
	if poolAndBalancer.pool.AliveBackendCount() == 0 {
		zap.S().Warn("No Backend is Alive at startup; serving 503 until a Probe succeeds")
	}
	poolAndBalancer.pool.StartHealthChecker()
	poolAndBalancer.startLookupLoop(cfg.ResolveInterval)

	return poolAndBalancer
}

// newBackend is a Backend of the entry at dialedAddress: the entry's url, or one of its resolved addresses. Its Probe
// connects there and sends the entry's url as Host.
func (l *loadBalancer) newBackend(entryConfig *config.Backend, dialedAddress string) *pool.Backend {
	return &pool.Backend{
		Addr:                dialedAddress,
		Weight:              entryConfig.Weight,
		ProbeURL:            entryConfig.ProbeURLAt(dialedAddress),
		ProbeHost:           entryConfig.Url,
		ExpectedProbeStatus: entryConfig.HealthCheckStatus,
		Proxy:               l.newBackendProxy(entryConfig, dialedAddress),
	}
}

func (l *loadBalancer) ApplyReload(plan *config.ReloadPlan) types.AppliedReload {
	// Looked up before the lock: a DNS query never holds it (ADR 0015).
	addedEntries := l.backendEntries.newAddedEntries(plan)
	l.backendSetChangesMu.Lock()
	defer l.backendSetChangesMu.Unlock()
	nextConfig := plan.NextConfig
	nextBackends, appliedReload := l.backendEntries.applyReload(plan, addedEntries)

	// Setting them restarts the Probe loop's and the Lookup loop's timers: frequent Reloads would starve them.
	if plan.ProbeSettingsChanged {
		l.pool.SetProbeSettings(nextConfig.HealthCheckerFunc, nextConfig.HealthCheckerTime)
	}
	if plan.ResolveIntervalChanged {
		l.setLookupInterval(nextConfig.ResolveInterval)
	}
	l.pool.ReplaceBackends(nextBackends)
	return appliedReload
}

func (l *loadBalancer) Serve() func(ctx *fasthttp.RequestCtx) {
	return func(ctx *fasthttp.RequestCtx) {
		tcpPeer := l.clientRequestHandler.MakeClientIPTheRemoteAddress(ctx)
		firstBackend := l.balancer.Pick(ctx)
		if firstBackend == nil {
			l.noAliveBackendRequestCount.Add(1)
			proxy.NoAliveBackends(ctx, tcpPeer)
			return
		}
		l.clientRequestHandler.Serve(ctx, tcpPeer, firstBackend.Proxy, func(firstAttempt *proxy.Attempt) *proxy.Attempt { //nolint:errcheck
			firstAttempt.Forward()
			if !firstAttempt.EndedInConnectionFailure() || l.retryDisabled {
				return firstAttempt
			}
			return l.retryOnUntriedBackends(ctx, firstBackend, firstAttempt)
		})
	}
}

// retryOnUntriedBackends Retries a client request whose Attempt ended in a Connection failure on Backends the
// Balancer picks among the untried ones, and returns its last Attempt.
func (l *loadBalancer) retryOnUntriedBackends(ctx *fasthttp.RequestCtx, firstBackend *pool.Backend, failedAttempt *proxy.Attempt) *proxy.Attempt {
	triedBackends := make([]*pool.Backend, 1, maxRetries+1)
	triedBackends[0] = firstBackend
	for range maxRetries {
		nextBackend := l.balancer.PickUntried(ctx, triedBackends)
		if nextBackend == nil {
			return failedAttempt
		}
		retry := failedAttempt.RetryAt(nextBackend.Proxy, l.proxyTimeout)
		if retry == nil {
			return failedAttempt
		}
		retry.Forward()
		if !retry.EndedInConnectionFailure() {
			return retry
		}
		triedBackends = append(triedBackends, nextBackend)
		failedAttempt = retry
	}
	return failedAttempt
}

func (l *loadBalancer) BeginDrain() {
	l.clientRequestHandler.BeginDrain()
}

func (l *loadBalancer) Stats() []types.ProxyStat {
	return l.pool.Stats()
}

func (l *loadBalancer) Metrics() types.Metrics {
	return types.Metrics{
		Backends:               l.pool.BackendMetrics(),
		NoAliveBackendRequests: types.RequestCount{StatusCode: proxy.NoAliveBackendsStatusCode, Count: l.noAliveBackendRequestCount.Load()},
	}
}

func (l *loadBalancer) Shutdown() error {
	l.StopLookupLoop()
	return l.pool.Shutdown()
}
