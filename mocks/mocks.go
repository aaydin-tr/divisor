package mocks

import (
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/valyala/fasthttp"
)

// MockProxy satisfies proxy.IProxyClient with values a test sets directly
// (Pending, ResTime in ms); Stat counts the requests routed to it, and every
// Attempt it forwards gets a response.
type MockProxy struct {
	Addr string
	// ResolvedEntryURL is the Resolved entry the Backend came from; empty, its entry is Addr.
	ResolvedEntryURL string
	ResTime          float64
	Pending          int
	IsCalled         bool
	CloseCalled      bool
	// Guards ResTime in the methods: the Probe loop resets it while
	// selection reads it, and the real ProxyClient is atomic there.
	resTimeMu       sync.Mutex
	requestCount    atomic.Uint64
	trialRequestDue atomic.Bool
	// scoreExpired lasts from ExpireRecentResponseTime until an Attempt forwarded here samples the Score.
	scoreExpired atomic.Bool
}

func (m *MockProxy) Address() string { return m.Addr }

func (m *MockProxy) HostPerAttempt() string { return m.Addr }

func (m *MockProxy) ResolvedEntry() string { return m.ResolvedEntryURL }

func (m *MockProxy) entry() string {
	if m.ResolvedEntryURL != "" {
		return m.ResolvedEntryURL
	}
	return m.Addr
}

func (m *MockProxy) PrepareAttempt(*fasthttp.Request) uint64 {
	return m.requestCount.Add(1)
}

func (m *MockProxy) PrepareRetry(*fasthttp.Request, string, uint64) uint64 {
	return m.requestCount.Add(1)
}

func (m *MockProxy) ForwardAttempt(*fasthttp.Request, *fasthttp.Response, time.Time, time.Time) proxy.AttemptOutcome {
	m.IsCalled = true
	m.scoreExpired.Store(false)
	return proxy.AttemptOutcome{}
}

func (m *MockProxy) HandBackTrialRequest() {
	m.trialRequestDue.Store(true)
}

func (m *MockProxy) RecordAnsweredRequest(int, time.Duration) {}

func (m *MockProxy) Stat() types.ProxyStat {
	return types.ProxyStat{
		Addr:          m.Addr,
		Entry:         m.entry(),
		TotalReqCount: m.TotalRequestCount(),
	}
}

func (m *MockProxy) Metrics() types.BackendMetrics {
	return types.BackendMetrics{Address: m.Addr, Entry: m.entry()}
}

func (m *MockProxy) TotalRequestCount() uint64 {
	return m.requestCount.Load()
}

func (m *MockProxy) PendingRequests() int {
	return m.Pending
}

func (m *MockProxy) AvgResponseTime() float64 {
	return 0
}

func (m *MockProxy) RecentResponseTime() float64 {
	m.resTimeMu.Lock()
	resTime := m.ResTime
	m.resTimeMu.Unlock()
	return resTime
}

func (m *MockProxy) ResetRecentResponseTime() {
	m.resTimeMu.Lock()
	m.ResTime = 0
	m.resTimeMu.Unlock()
	m.trialRequestDue.Store(false)
	m.scoreExpired.Store(false)
}

func (m *MockProxy) ExpireRecentResponseTime() {
	m.trialRequestDue.Store(true)
	m.scoreExpired.Store(true)
}

func (m *MockProxy) ScoreExpired() bool {
	return m.scoreExpired.Load()
}

func (m *MockProxy) ClaimTrialRequest() bool {
	return m.trialRequestDue.CompareAndSwap(true, false)
}

func (m *MockProxy) Close() error {
	m.CloseCalled = true
	return nil
}

func CreateNewMockProxy(entryConfig *config.Backend, dialedAddress string, _ map[string]string) proxy.IProxyClient {
	mockProxy := &MockProxy{Addr: dialedAddress}
	if entryConfig.Resolve {
		mockProxy.ResolvedEntryURL = entryConfig.Url
	}
	return mockProxy
}

// MockBalancer satisfies types.IBalancer with a no-op handler, for tests that
// need a balancer to hand to the server or monitoring layers.
type MockBalancer struct{}

func (m *MockBalancer) Serve() func(ctx *fasthttp.RequestCtx) { return func(*fasthttp.RequestCtx) {} }
func (m *MockBalancer) Stats() []types.ProxyStat              { return nil }
func (m *MockBalancer) Metrics() types.Metrics                { return types.Metrics{} }
func (m *MockBalancer) Shutdown() error                       { return nil }

const firstBackendPort = 8080

// Backends builds n Backends on localhost:8080.. with a MockProxy each.
func NewBackends(n int) []*pool.Backend {
	backends := make([]*pool.Backend, n)
	for i := range backends {
		addr := fmt.Sprintf("localhost:%d", firstBackendPort+i)
		backends[i] = &pool.Backend{Index: i, Addr: addr, Weight: 1, ProbeURL: "http://" + addr + "/", ProbeHost: addr, Proxy: &MockProxy{Addr: addr}}
	}
	return backends
}

// NewBackend is one Backend at addr as a Reload hands it to the Pool: the
// Pool, not the caller, gives it its Index.
func NewBackend(addr string) *pool.Backend {
	return &pool.Backend{Addr: addr, Weight: 1, ProbeURL: "http://" + addr + "/", ProbeHost: addr, Proxy: &MockProxy{Addr: addr}}
}

func MockProxyOf(b *pool.Backend) *MockProxy { return b.Proxy.(*MockProxy) }

func JoinAll(b pool.Balancer, backends []*pool.Backend) {
	for _, backend := range backends {
		b.Join(backend)
	}
}

// RequestFrom is a request whose client IP is ip, for ip-hash and Serve tests.
func RequestFrom(ip string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&fasthttp.Request{}, &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}, nil)
	return ctx
}

// RecordingBalancer is the fake on the Pool → Balancer seam: it records every
// transition and picks the first Backend it was handed.
type RecordingBalancer struct {
	mu            sync.Mutex
	joins         []*pool.Backend
	leaves        []*pool.Backend
	aliveBackends []*pool.Backend
}

func (r *RecordingBalancer) Join(b *pool.Backend) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.joins = append(r.joins, b)
	r.aliveBackends = append(r.aliveBackends, b)
}

func (r *RecordingBalancer) Leave(b *pool.Backend) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leaves = append(r.leaves, b)
	kept := r.aliveBackends[:0]
	for _, a := range r.aliveBackends {
		if a != b {
			kept = append(kept, a)
		}
	}
	r.aliveBackends = kept
}

func (r *RecordingBalancer) Pick(*fasthttp.RequestCtx) *pool.Backend {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.aliveBackends) == 0 {
		return nil
	}
	return r.aliveBackends[0]
}

func (r *RecordingBalancer) PickUntried(_ *fasthttp.RequestCtx, triedBackends []*pool.Backend) *pool.Backend {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, alive := range r.aliveBackends {
		if !slices.Contains(triedBackends, alive) {
			return alive
		}
	}
	return nil
}

// Snapshot returns copies of the Join and Leave calls seen so far.
func (r *RecordingBalancer) Transitions() (joins, leaves []*pool.Backend) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*pool.Backend(nil), r.joins...), append([]*pool.Backend(nil), r.leaves...)
}

// ProbeTable answers Probes per Backend with the status its health endpoint
// would send, judged by the real Probe rule; Backends it was not told about
// answer 200.
type ProbeTable struct {
	mu               sync.Mutex
	answeredStatuses map[string]int
}

func (p *ProbeTable) SetAlive(b *pool.Backend, alive bool) {
	if alive {
		p.SetAnsweredStatus(b, fasthttp.StatusOK)
		return
	}
	p.SetAnsweredStatus(b, fasthttp.StatusServiceUnavailable)
}

func (p *ProbeTable) SetAnsweredStatus(b *pool.Backend, status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.answeredStatuses == nil {
		p.answeredStatuses = map[string]int{}
	}
	p.answeredStatuses[b.ProbeURL] = status
}

func (p *ProbeTable) Probe(url, _ string, expectedStatus types.ExpectedProbeStatus) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	answeredStatus, ok := p.answeredStatuses[url]
	if !ok {
		answeredStatus = fasthttp.StatusOK
	}
	return expectedStatus.IsSatisfiedBy(answeredStatus)
}
