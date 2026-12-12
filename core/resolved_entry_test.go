package core

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// lookupTable is the Lookup a test controls: an outcome per hostname; a hostname it was not told about is not found.
type lookupTable struct {
	mu                 sync.Mutex
	outcomesByHostname map[string]types.LookupOutcome
}

func (l *lookupTable) answer(hostname string, addresses ...string) {
	parsedAddresses := make([]netip.Addr, len(addresses))
	for i, address := range addresses {
		parsedAddresses[i] = netip.MustParseAddr(address)
	}
	l.setOutcome(hostname, types.LookupOutcome{Addresses: parsedAddresses})
}

func (l *lookupTable) fail(hostname string, err error) {
	l.setOutcome(hostname, types.LookupOutcome{Err: err})
}

func (l *lookupTable) setOutcome(hostname string, outcome types.LookupOutcome) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.outcomesByHostname == nil {
		l.outcomesByHostname = map[string]types.LookupOutcome{}
	}
	l.outcomesByHostname[hostname] = outcome
}

func (l *lookupTable) lookup(hostname string) types.LookupOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.outcomesByHostname[hostname]
}

// resolvedConfig is balancerConfig whose entries at resolvedPositions are Resolved entries answered by lookups.
func resolvedConfig(balancerType string, probe types.IsHostAlive, lookups *lookupTable, entryURLs []string, resolvedPositions ...int) *config.Config {
	cfg := balancerConfig(balancerType, probe, entryURLs...)
	cfg.LookupFunc = lookups.lookup
	for _, position := range resolvedPositions {
		cfg.Backends[position].Resolve = true
	}
	return cfg
}

func statAddresses(b types.IBalancer) []string {
	var addresses []string
	for _, stat := range b.Stats() {
		addresses = append(addresses, stat.Addr)
	}
	return addresses
}

func observeApplicationLog(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	applicationLogCore, applicationLog := observer.New(zapcore.InfoLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(applicationLogCore)))
	return applicationLog
}

func TestAResolvedEntryYieldsOneBackendPerAddressEachProbedOnItsOwn(t *testing.T) {
	lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2", "10.0.0.3")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	require.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080"}, statAddresses(b), "one Backend per address, on the entry's port")
	for range 3 {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}
	for _, stat := range b.Stats() {
		assert.True(t, stat.IsHostAlive)
		assert.Equal(t, uint64(1), stat.TotalReqCount, "requests reach %s", stat.Addr)
	}

	probes.SetAlive(backendsOf(b)[1], false)
	probeAllBackends(b)
	for range 4 {
		ctx := mocks.RequestFrom("10.1.0.1")
		b.Serve()(ctx)
		assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	}

	stats := b.Stats()
	assert.Equal(t, []bool{true, false, true}, []bool{stats[0].IsHostAlive, stats[1].IsHostAlive, stats[2].IsHostAlive}, "only the address whose Probe failed is Down")
	assert.Equal(t, []uint64{3, 1, 3}, []uint64{stats[0].TotalReqCount, stats[1].TotalReqCount, stats[2].TotalReqCount}, "the other two keep serving")
}

func TestTheBackendListIsTheEntriesInConfigOrderEachResolvedOneByAscendingAddress(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "192.168.0.1", "10.0.0.10", "10.0.0.9", "10.0.0.10")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"first:8080", "app:9000", "last:8080"}, 1), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	assert.Equal(t, []string{"first:8080", "10.0.0.9:9000", "10.0.0.10:9000", "192.168.0.1:9000", "last:8080"}, statAddresses(b),
		"addresses compared as addresses, not as text, and one listed twice is one Backend")
	var indexes []uint32
	for _, stat := range b.Stats() {
		indexes = append(indexes, stat.BackendHash)
	}
	assert.Equal(t, []uint32{0, 1, 2, 3, 4}, indexes, "the boot Indexes follow the list")
}

func TestAnIPv6AddressIsDialedBracketed(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "fd00::2", "fd00::1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	assert.Equal(t, []string{"[fd00::1]:8080", "[fd00::2]:8080"}, statAddresses(b))
}

func TestABackendAtAnIPv6AddressIsProbedAndServed(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	backend := &recordingBackend{}
	backend.server = httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	backend.server.Listener = listener
	backend.server.Start()
	t.Cleanup(backend.server.Close)
	_, port, err := net.SplitHostPort(backend.address())
	require.NoError(t, err)
	cfg := preparedConfigWithServerKey(t, "host_header: backend", "app.internal:"+port)
	cfg.Backends[0].Resolve = true
	lookups := &lookupTable{}
	lookups.answer("app.internal", "::1")
	cfg.LookupFunc = lookups.lookup

	balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	require.Equal(t, []string{"[::1]:" + port}, statAddresses(balancer))
	ctx := mocks.RequestFrom("10.0.0.7")
	balancer.Serve()(ctx)

	assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "the Probe found it Alive and the request was dialed")
}

func TestTheSameAddressFromTwoEntriesIsTwoBackends(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("first", "10.0.0.1")
	lookups.answer("second", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.IPHashType, alwaysAlive, lookups, []string{"first:8080", "second:8080", "10.0.0.1:8080"}, 0, 1), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	backends := backendsOf(b)
	require.Len(t, backends, 3)
	for occurrence, backend := range backends {
		assert.Equal(t, "10.0.0.1:8080", backend.Addr)
		assert.Equal(t, occurrence, backend.AddressOccurrence)
	}
}

func TestUnderWeightedRoundRobinEachResolvedBackendHasTheEntrysWeight(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	cfg := resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
	cfg.Backends[0].Weight = 3
	b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	for range 2 * (3 + 3 + 1) {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}

	var requestCounts []uint64
	for _, stat := range b.Stats() {
		requestCounts = append(requestCounts, stat.TotalReqCount)
	}
	assert.Equal(t, []uint64{6, 6, 2}, requestCounts)
}

func TestABootLookupThatFindsNoAddressOrFailsLeavesTheEntryEmpty(t *testing.T) {
	for _, test := range []struct {
		name            string
		answer          func(*lookupTable)
		expectedMessage string
	}{
		{"failed", func(l *lookupTable) { l.fail("app", errors.New("server misbehaving")) }, "Lookup failed, the entry starts with no Backends"},
		{"no address found", func(*lookupTable) {}, "Lookup found no address, the entry starts with no Backends"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Run("beside another entry", func(t *testing.T) {
				applicationLog := observeApplicationLog(t)
				lookups := &lookupTable{}
				test.answer(lookups)
				b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0), nil, mocks.CreateNewMockProxy)
				require.NotNil(t, b)
				defer b.Shutdown() //nolint:errcheck

				assert.Equal(t, []string{"other:8080"}, statAddresses(b))
				ctx := mocks.RequestFrom("10.1.0.1")
				b.Serve()(ctx)
				assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "the other entry serves")

				warnings := applicationLog.FilterMessage(test.expectedMessage).All()
				require.Len(t, warnings, 1)
				assert.Equal(t, zapcore.WarnLevel, warnings[0].Level)
				assert.Equal(t, "app:8080", warnings[0].ContextMap()["entry"])
			})
			t.Run("alone", func(t *testing.T) {
				lookups := &lookupTable{}
				test.answer(lookups)
				b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
				require.NotNil(t, b, "divisor starts")
				defer b.Shutdown() //nolint:errcheck

				assert.Empty(t, b.Stats())
				ctx := mocks.RequestFrom("10.1.0.1")
				b.Serve()(ctx)
				assert.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode())
			})
		})
	}
}

func TestAFailedBootLookupLogsItsError(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups := &lookupTable{}
	lookups.fail("app", errors.New("server misbehaving"))
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	warnings := applicationLog.FilterMessage("Lookup failed, the entry starts with no Backends").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, "server misbehaving", warnings[0].ContextMap()["error"])
}

// Each boot Lookup waits until every one has started: run one after the other, they would all time out.
func TestTheBootLookupsRunConcurrentlyBeforeTheFirstProbeRound(t *testing.T) {
	const resolvedEntryCount = 3
	var startedLookups atomic.Int64
	everyLookupStarted := make(chan struct{})
	concurrentLookup := func(hostname string) types.LookupOutcome {
		if startedLookups.Add(1) == resolvedEntryCount {
			close(everyLookupStarted)
		}
		select {
		case <-everyLookupStarted:
		case <-time.After(5 * time.Second):
			return types.LookupOutcome{Err: errors.New("the other Lookups did not start")}
		}
		return types.LookupOutcome{Addresses: []netip.Addr{netip.MustParseAddr(map[string]string{"a": "10.0.0.1", "b": "10.0.0.2", "c": "10.0.0.3"}[hostname])}}
	}
	cfg := balancerConfig(config.RoundRobinType, (&mocks.ProbeTable{}).Probe, "a:8080", "b:8080", "c:8080")
	cfg.LookupFunc = concurrentLookup
	for position := range cfg.Backends {
		cfg.Backends[position].Resolve = true
	}

	b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080"}, statAddresses(b))
	for _, stat := range b.Stats() {
		assert.True(t, stat.IsHostAlive, "the first Probe round covered %s", stat.Addr)
	}
}

// The client request's Host is the entry's host:port under host_header: backend; a Probe's always is.
func TestAResolvedBackendReceivesTheEntrysHostPortAsHost(t *testing.T) {
	for _, test := range []struct {
		hostHeader                  string
		clientRequestHostIsTheEntry bool
	}{
		{config.HostHeaderBackend, true},
		{config.HostHeaderClient, false},
	} {
		t.Run(test.hostHeader, func(t *testing.T) {
			backend := newRecordingBackend(t)
			_, port, err := net.SplitHostPort(backend.address())
			require.NoError(t, err)
			entryURL := "app.internal:" + port
			cfg := preparedConfigWithServerKey(t, "host_header: "+test.hostHeader, entryURL)
			cfg.Backends[0].Resolve = true
			lookups := &lookupTable{}
			lookups.answer("app.internal", "127.0.0.1")
			cfg.LookupFunc = lookups.lookup

			balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck
			require.Equal(t, []string{backend.address()}, statAddresses(balancer), "dialed at its resolved address")
			ctx := mocks.RequestFrom("10.0.0.7")
			ctx.Request.Header.SetHost("public.example")
			balancer.Serve()(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())

			served := backend.servedRequests()
			require.Len(t, served, 2, "the first Probe round, then the client request")
			assert.Equal(t, entryURL, served[0].host, "the Probe")
			expectedClientRequestHost := "public.example"
			if test.clientRequestHostIsTheEntry {
				expectedClientRequestHost = entryURL
			}
			assert.Equal(t, expectedClientRequestHost, served[1].host, "the client request")
		})
	}
}
