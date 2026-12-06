package core

import (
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
	// ApplyReload swaps in an accepted Reload's Backend set and Probe
	// settings; calls must not overlap.
	ApplyReload(plan *config.ReloadPlan)
}

// A client request gets at most this many Retries: 3 Attempts cover a rolling deploy with two Backends
// unreachable at once (ADR 0011).
const maxRetries = 2

type loadBalancer struct {
	pool                 *pool.Pool
	balancer             pool.Balancer
	newBackendProxy      func(*config.Backend) proxy.IProxyClient
	clientRequestHandler *proxy.ClientRequestHandler
	retryDisabled        bool
	// proxyTimeout is the budget a client request's Attempts share. PrepareConfig never leaves it zero; a test config
	// that skips PrepareConfig does, and then a Retry gets no deadline.
	proxyTimeout               time.Duration
	noAliveBackendRequestCount atomic.Uint64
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
	}
	poolAndBalancer := &loadBalancer{
		newBackendProxy: func(backendConfig *config.Backend) proxy.IProxyClient {
			return proxyFunc(backendConfig, cfg.CustomHeaders)
		},
		clientRequestHandler: proxy.NewClientRequestHandler(clientRequestPreparation, middlewareExecutor),
		retryDisabled:        cfg.Server.DisableRetry,
		proxyTimeout:         cfg.Server.ProxyTimeout,
	}
	backends := make([]*pool.Backend, 0, len(cfg.Backends))
	for i := range cfg.Backends {
		backend := poolAndBalancer.newBackend(&cfg.Backends[i])
		backend.Index = i
		backends = append(backends, backend)
	}

	poolAndBalancer.balancer = newBalancer(cfg)
	poolAndBalancer.pool = pool.NewPool(backends, cfg.HealthCheckerFunc, cfg.HealthCheckerTime, poolAndBalancer.balancer)
	if poolAndBalancer.pool.AliveBackendCount() == 0 {
		zap.S().Warn("No Backend is Alive at startup; serving 503 until a Probe succeeds")
	}
	poolAndBalancer.pool.StartHealthChecker()

	return poolAndBalancer
}

func (l *loadBalancer) newBackend(backendConfig *config.Backend) *pool.Backend {
	return &pool.Backend{
		Addr:                backendConfig.Url,
		Weight:              backendConfig.Weight,
		ProbeURL:            backendConfig.GetHealthCheckURL(),
		ExpectedProbeStatus: backendConfig.HealthCheckStatus,
		Proxy:               l.newBackendProxy(backendConfig),
	}
}

// ApplyReload relies on the Pool listing its Backends in the running config's
// order, which holds while Reloads do not overlap.
func (l *loadBalancer) ApplyReload(plan *config.ReloadPlan) {
	nextConfig := plan.NextConfig
	runningBackends := l.pool.Backends()
	nextBackends := make([]*pool.Backend, len(nextConfig.Backends))
	for _, kept := range plan.KeptBackends {
		nextBackends[kept.NextPosition] = runningBackends[kept.RunningPosition]
	}
	for _, nextPosition := range plan.AddedBackendNextPositions {
		nextBackends[nextPosition] = l.newBackend(&nextConfig.Backends[nextPosition])
	}

	// Setting them restarts the Probe loop's timer: frequent Reloads would starve its rounds.
	if plan.ProbeSettingsChanged {
		l.pool.SetProbeSettings(nextConfig.HealthCheckerFunc, nextConfig.HealthCheckerTime)
	}
	l.pool.ReplaceBackends(nextBackends)
}

func (l *loadBalancer) Serve() func(ctx *fasthttp.RequestCtx) {
	return func(ctx *fasthttp.RequestCtx) {
		firstBackend := l.balancer.Pick(ctx)
		if firstBackend == nil {
			l.noAliveBackendRequestCount.Add(1)
			proxy.NoAliveBackends(ctx)
			return
		}
		l.clientRequestHandler.Serve(ctx, firstBackend.Proxy, func(firstAttempt *proxy.Attempt) *proxy.Attempt { //nolint:errcheck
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
	return l.pool.Shutdown()
}
