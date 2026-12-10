package core

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap/zapcore"
)

// lookUpResolvedEntries runs one Lookup pass now instead of waiting for the loop.
func lookUpResolvedEntries(b types.IBalancer) { b.(*loadBalancer).LookUpResolvedEntries() }

func statIndexes(b types.IBalancer) []uint32 {
	var indexes []uint32
	for _, stat := range b.Stats() {
		indexes = append(indexes, stat.BackendHash)
	}
	return indexes
}

func requestCountsByAddress(b types.IBalancer) map[string]uint64 {
	requestCounts := map[string]uint64{}
	for _, stat := range b.Stats() {
		requestCounts[stat.Addr] = stat.TotalReqCount
	}
	return requestCounts
}

func TestAnAddressALookupAddsIsProbedBeforeItGetsTrafficWithANeverUsedIndexInItsPlace(t *testing.T) {
	lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.3")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"first:8080", "app:8080", "last:8080"}, 1), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	addedAddress := &pool.Backend{ProbeURL: "http://10.0.0.2:8080"}
	probes.SetAlive(addedAddress, false)

	lookups.answer("app", "10.0.0.3", "10.0.0.2", "10.0.0.1")
	lookUpResolvedEntries(b)

	require.Equal(t, []string{"first:8080", "10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080", "last:8080"}, statAddresses(b), "in its place by ascending address")
	assert.Equal(t, []uint32{0, 1, 4, 2, 3}, statIndexes(b), "the added Backend gets a never-used Index, the others keep theirs")
	assert.False(t, b.Stats()[2].IsHostAlive, "its Probe failed, so it starts Down")
	for range 8 {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}
	assert.Zero(t, requestCountsByAddress(b)["10.0.0.2:8080"], "a Down Backend gets no traffic")

	probes.SetAlive(addedAddress, true)
	probeAllBackends(b)
	for range 5 {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}
	assert.Equal(t, uint64(1), requestCountsByAddress(b)["10.0.0.2:8080"], "it Joins once a Probe succeeds")
}

func TestAnAddressALookupRemovesLeavesStatsWhileItsRequestInFlightGetsItsResponse(t *testing.T) {
	requestArrived, releaseResponse := make(chan struct{}), make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestArrived)
		<-releaseResponse
		_, _ = io.WriteString(w, "served")
	}))
	t.Cleanup(backend.Close)
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	require.NoError(t, err)
	cfg := preparedConfigWithServerKey(t, "host_header: client", "app.internal:"+port)
	cfg.Backends[0].Resolve = true
	cfg.HealthCheckerFunc = alwaysAlive
	lookups := &lookupTable{}
	lookups.answer("app.internal", "127.0.0.1")
	cfg.LookupFunc = lookups.lookup
	b := NewBalancer(cfg, nil, proxy.NewProxyClient)
	defer b.Shutdown() //nolint:errcheck

	ctx := mocks.RequestFrom("10.1.0.1")
	served := make(chan struct{})
	go func() {
		defer close(served)
		b.Serve()(ctx)
	}()
	<-requestArrived

	lookups.answer("app.internal", "127.0.0.2")
	lookUpResolvedEntries(b)
	assert.Equal(t, []string{"127.0.0.2:" + port}, statAddresses(b), "the removed address is gone from /stats")

	close(releaseResponse)
	<-served
	assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	assert.Equal(t, "served", string(ctx.Response.Body()), "the request in flight on it gets its response")
}

func TestAnAddressThatLeftAndReturnedIsANewBackend(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	b := NewBalancer(resolvedConfig(config.LeastResponseTimeType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	for range 4 {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}
	leaving := backendsOf(b)[1]
	mocks.MockProxyOf(leaving).ResTime = 5
	require.NotZero(t, b.Stats()[1].TotalReqCount)

	lookups.answer("app", "10.0.0.1")
	lookUpResolvedEntries(b)
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	lookUpResolvedEntries(b)

	require.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b))
	returned := backendsOf(b)[1]
	assert.NotSame(t, leaving, returned)
	assert.True(t, mocks.MockProxyOf(leaving).CloseCalled, "the Backend that left closed its connections")
	assert.Equal(t, []uint32{0, 2}, statIndexes(b), "a new Index, not the one it had")
	assert.Zero(t, b.Stats()[1].TotalReqCount, "fresh stats")
	assert.Zero(t, mocks.MockProxyOf(returned).ResTime, "an unmeasured Score")
}

func TestAnUnchangedAnswerChangesNothingAndLogsNothing(t *testing.T) {
	lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"app:8080", "other:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	probes.SetAlive(backendsOf(b)[1], false)
	probeAllBackends(b)
	for range 4 {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}
	backendsBefore, statsBefore := backendsOf(b), b.Stats()
	applicationLog := observeApplicationLog(t)

	lookups.answer("app", "10.0.0.2", "10.0.0.1", "10.0.0.2")
	lookUpResolvedEntries(b)

	assert.Equal(t, backendsBefore, backendsOf(b), "the same Backends")
	assert.Equal(t, statsBefore, b.Stats(), "the same Indexes, liveness and stats")
	assert.Zero(t, applicationLog.Len(), "no log line")
}

func TestLookupAppliedIsLoggedOncePerChangedSet(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	lookups.answer("api", "10.0.1.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "api:9000"}, 0, 1), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	applicationLog := observeApplicationLog(t)

	lookups.answer("app", "10.0.0.2", "10.0.0.3", "10.0.0.4")
	lookUpResolvedEntries(b)
	lookUpResolvedEntries(b)

	applied := applicationLog.FilterMessage("Lookup applied").All()
	require.Len(t, applied, 1, "one line for the one entry whose set changed, none for the unchanged pass after")
	assert.Equal(t, zapcore.InfoLevel, applied[0].Level)
	assert.Equal(t, "app:8080", applied[0].ContextMap()["entry"])
	assert.Equal(t, []any{"10.0.0.3:8080", "10.0.0.4:8080"}, applied[0].ContextMap()["added"])
	assert.Equal(t, []any{"10.0.0.1:8080"}, applied[0].ContextMap()["removed"])
}

// divisor instances sharing a config agree on ip-hash once they hold the same answer, whatever answers came before.
func TestIPHashRoutesLikeAFreshBootAfterLookupsChangedTheSet(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2", "10.0.0.3")
	entryURLs := []string{"10.0.0.2:8080", "app:8080"}
	lookedUp := NewBalancer(resolvedConfig(config.IPHashType, alwaysAlive, lookups, entryURLs, 1), nil, mocks.CreateNewMockProxy)
	defer lookedUp.Shutdown() //nolint:errcheck
	lookups.answer("app", "10.0.0.3", "10.0.0.4")
	lookUpResolvedEntries(lookedUp)
	lookups.answer("app", "10.0.0.1", "10.0.0.2", "10.0.0.4")
	lookUpResolvedEntries(lookedUp)

	booted := NewBalancer(resolvedConfig(config.IPHashType, alwaysAlive, lookups, entryURLs, 1), nil, mocks.CreateNewMockProxy)
	defer booted.Shutdown() //nolint:errcheck

	require.Equal(t, statAddresses(booted), statAddresses(lookedUp))
	for i := 0; i < 1000; i++ {
		ip := fmt.Sprintf("10.%d.%d.%d", i/65536, i/256%256, i%256)
		assert.Equal(t, pickedAddress(booted, ip), pickedAddress(lookedUp, ip), "Client IP %s", ip)
	}
}

// blockingLookup answers from lookups; once blocking, each Lookup it starts waits until released.
type blockingLookup struct {
	lookups        *lookupTable
	release        chan struct{}
	blocking       atomic.Bool
	startedLookups atomic.Int64
	releaseOnce    sync.Once
	firstBlocked   chan struct{}
	firstBlockOnce sync.Once
}

// releaseLookups is deferred after Shutdown, so it runs first: a failing test does not hang on a blocked Lookup.
func (l *blockingLookup) releaseLookups() {
	l.blocking.Store(false)
	l.releaseOnce.Do(func() { close(l.release) })
}

func newBlockingLookup(lookups *lookupTable) *blockingLookup {
	return &blockingLookup{lookups: lookups, release: make(chan struct{}), firstBlocked: make(chan struct{})}
}

func (l *blockingLookup) lookup(hostname string) types.LookupOutcome {
	l.startedLookups.Add(1)
	if l.blocking.Load() {
		l.firstBlockOnce.Do(func() { close(l.firstBlocked) })
		<-l.release
	}
	return l.lookups.lookup(hostname)
}

func completesWhileTheLookupBlocks(t *testing.T, what string, step func()) {
	t.Helper()
	completed := make(chan struct{})
	go func() {
		defer close(completed)
		step()
	}()
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waited for the blocked Lookup", what)
	}
}

func TestALookupThatBlocksHoldsUpNeitherAProbeRoundNorARequestNorAReload(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	blockingLookups := newBlockingLookup(lookups)
	cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
	cfg.LookupFunc = blockingLookups.lookup
	b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	defer blockingLookups.releaseLookups()
	blockingLookups.blocking.Store(true)
	passEnded := make(chan struct{})
	go func() {
		defer close(passEnded)
		lookUpResolvedEntries(b)
	}()
	<-blockingLookups.firstBlocked

	completesWhileTheLookupBlocks(t, "a Probe round", func() { probeAllBackends(b) })
	completesWhileTheLookupBlocks(t, "a request", func() {
		ctx := mocks.RequestFrom("10.1.0.1")
		b.Serve()(ctx)
		assert.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	})
	completesWhileTheLookupBlocks(t, "a Reload", func() {
		b.ApplyReload(&config.ReloadPlan{NextConfig: cfg, KeptEntries: []config.KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}}})
	})

	lookups.answer("app", "10.0.0.2")
	blockingLookups.releaseLookups()
	<-passEnded
	assert.Equal(t, []string{"10.0.0.2:8080", "other:8080"}, statAddresses(b), "the answer is applied once the Lookup returns")
}

func TestTheLoopLooksUpEveryResolveIntervalAndNeverOverlapsAnEntrysLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups := &lookupTable{}
		lookups.answer("app", "10.0.0.1")
		blockingLookups := newBlockingLookup(lookups)
		cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0)
		cfg.LookupFunc = blockingLookups.lookup
		cfg.ResolveInterval = 5 * time.Second
		b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck
		defer blockingLookups.releaseLookups()
		require.Equal(t, int64(1), blockingLookups.startedLookups.Load(), "the boot Lookup")

		lookups.answer("app", "10.0.0.2")
		time.Sleep(4 * time.Second)
		synctest.Wait()
		assert.Equal(t, int64(1), blockingLookups.startedLookups.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, int64(2), blockingLookups.startedLookups.Load(), "a pass after resolve_interval")
		assert.Equal(t, []string{"10.0.0.2:8080"}, statAddresses(b), "its answer applied")
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, int64(3), blockingLookups.startedLookups.Load(), "and again every resolve_interval")

		blockingLookups.blocking.Store(true)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		assert.Equal(t, int64(4), blockingLookups.startedLookups.Load(), "no second Lookup of the entry while one blocks")
	})
}

// synctest.Test fails when the loop's goroutine outlives the stop.
func TestStoppingTheLookupLoopWaitsForThePassInFlightAndNoPassRunsAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups := &lookupTable{}
		lookups.answer("app", "10.0.0.1")
		blockingLookups := newBlockingLookup(lookups)
		cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0)
		cfg.LookupFunc = blockingLookups.lookup
		cfg.ResolveInterval = 5 * time.Second
		b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck
		defer blockingLookups.releaseLookups()
		blockingLookups.blocking.Store(true)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Equal(t, int64(2), blockingLookups.startedLookups.Load(), "a pass in flight")

		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			b.StopLookupLoop()
		}()
		synctest.Wait()
		select {
		case <-stopped:
			t.Fatal("the stop returned before the pass in flight ended")
		default:
		}
		lookups.answer("app", "10.0.0.2")
		blockingLookups.releaseLookups()
		<-stopped
		assert.Equal(t, []string{"10.0.0.1:8080"}, statAddresses(b), "the pass in flight applies nothing once the stop began")

		time.Sleep(time.Minute)
		lookUpResolvedEntries(b)
		synctest.Wait()
		assert.Equal(t, int64(2), blockingLookups.startedLookups.Load(), "no pass runs after the stop, from the loop or called directly")
		assert.Equal(t, []string{"10.0.0.1:8080"}, statAddresses(b))
	})
}

func TestStoppingTheLookupLoopWaitsForADirectlyCalledPassThatIsApplying(t *testing.T) {
	lookups, probes := &lookupTable{}, newHeldProbes()
	lookups.answer("app", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.probe, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	defer probes.releaseProbes()
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	probes.holding.Store(true)
	passEnded := make(chan struct{})
	go func() {
		defer close(passEnded)
		b.LookUpResolvedEntries()
	}()
	<-probes.held

	addressesWhenTheStopReturned := make(chan []string, 1)
	go func() {
		b.StopLookupLoop()
		addressesWhenTheStopReturned <- statAddresses(b)
	}()
	select {
	case addresses := <-addressesWhenTheStopReturned:
		t.Fatalf("the stop returned while the pass was applying, the Backends then %v", addresses)
	case <-time.After(100 * time.Millisecond):
	}
	probes.releaseProbes()
	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, <-addressesWhenTheStopReturned, "the pass applied before the stop returned")
	<-passEnded
}

// Run with -race: every Balancer's Pick and PickUntried run on request goroutines while Lookup passes add and remove
// Backends.
func TestPickConcurrentWithLookupPassesChangingTheSet(t *testing.T) {
	for balancerType := range balancers {
		t.Run(balancerType, func(t *testing.T) {
			lookups := &lookupTable{}
			lookups.answer("app", "10.0.0.1", "10.0.0.2", "10.0.0.3")
			b := NewBalancer(resolvedConfig(balancerType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0), nil, mocks.CreateNewMockProxy)
			defer b.Shutdown() //nolint:errcheck
			picker := b.(*loadBalancer).balancer
			everyAddress := []string{"10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080", "10.0.0.4:8080", "other:8080"}

			done := make(chan struct{})
			go func() {
				defer close(done)
				for range 300 {
					lookups.answer("app", "10.0.0.2", "10.0.0.4")
					lookUpResolvedEntries(b)
					lookups.answer("app", "10.0.0.1", "10.0.0.2", "10.0.0.3")
					lookUpResolvedEntries(b)
				}
			}()

			ctx := mocks.RequestFrom("10.1.2.3")
			for {
				select {
				case <-done:
					return
				default:
					picked := picker.Pick(ctx)
					if !assert.NotNil(t, picked, "other:8080 is always Alive") {
						return
					}
					assert.Contains(t, everyAddress, picked.Addr)
					if retried := picker.PickUntried(ctx, []*pool.Backend{picked}); retried != nil {
						assert.Contains(t, everyAddress, retried.Addr)
						assert.NotSame(t, picked, retried)
					}
				}
			}
		})
	}
}
