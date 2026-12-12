package core

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap/zapcore"
)

// heldProbes answers every Probe Alive; once holding, each Probe waits until released.
type heldProbes struct {
	holding     atomic.Bool
	held        chan struct{}
	heldOnce    sync.Once
	release     chan struct{}
	releaseOnce sync.Once
}

func newHeldProbes() *heldProbes {
	return &heldProbes{held: make(chan struct{}), release: make(chan struct{})}
}

func (p *heldProbes) probe(string, string, types.ExpectedProbeStatus) bool {
	if p.holding.Load() {
		p.heldOnce.Do(func() { close(p.held) })
		<-p.release
	}
	return true
}

// releaseProbes is deferred after Shutdown, so it runs first: a failing test does not hang on a held Probe.
func (p *heldProbes) releaseProbes() {
	p.holding.Store(false)
	p.releaseOnce.Do(func() { close(p.release) })
}

// applyReloadWhileServing applies the plan while one client sends requests one after another, some of them while the
// added Backends' Probes are held, and returns the status code of every request.
func applyReloadWhileServing(t *testing.T, b LoadBalancer, probes *heldProbes, plan *config.ReloadPlan) []int {
	t.Helper()
	var servedRequestCount atomic.Int64
	var statusCodes []int
	stopServing, servingStopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(servingStopped)
		for {
			select {
			case <-stopServing:
				return
			default:
				ctx := mocks.RequestFrom("10.1.0.1")
				b.Serve()(ctx)
				statusCodes = append(statusCodes, ctx.Response.StatusCode())
				servedRequestCount.Add(1)
			}
		}
	}()

	probes.holding.Store(true)
	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		b.ApplyReload(plan)
	}()
	<-probes.held
	servedBeforeTheHold := servedRequestCount.Load()
	require.Eventually(t, func() bool { return servedRequestCount.Load() >= servedBeforeTheHold+10 }, 5*time.Second, time.Millisecond,
		"requests are served while the added Backends are Probed")
	probes.releaseProbes()
	<-reloaded
	servedAfterTheReload := servedRequestCount.Load()
	require.Eventually(t, func() bool { return servedRequestCount.Load() >= servedAfterTheReload+10 }, 5*time.Second, time.Millisecond)
	close(stopServing)
	<-servingStopped
	return statusCodes
}

func TestAReloadLeavingAResolvedEntryAloneKeepsItsBackendsAndLooksNothingUp(t *testing.T) {
	lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	countedLookups := newBlockingLookup(lookups)
	cfg := resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"app:8080", "other:8080"}, 0)
	cfg.LookupFunc = countedLookups.lookup
	b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	probes.SetAlive(backendsOf(b)[1], false)
	probeAllBackends(b)
	for range 4 {
		b.Serve()(mocks.RequestFrom("10.1.0.1"))
	}
	resolvedBackends, resolvedBackendStats := backendsOf(b)[:2], b.Stats()[:2]
	lookups.answer("app", "10.0.0.3")
	lookupsBeforeTheReload := countedLookups.startedLookups.Load()

	nextConfig := resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"other:8080", "new:8080", "app:8080"}, 2)
	nextConfig.LookupFunc = countedLookups.lookup
	b.ApplyReload(&config.ReloadPlan{
		NextConfig:              nextConfig,
		KeptEntries:             []config.KeptEntry{{RunningPosition: 1, NextPosition: 0}, {RunningPosition: 0, NextPosition: 2}},
		AddedEntryNextPositions: []int{1},
	})

	require.Equal(t, []string{"other:8080", "new:8080", "10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b), "moved, with the Backends it had")
	assert.Equal(t, resolvedBackends, backendsOf(b)[2:], "the same Backends")
	assert.Equal(t, resolvedBackendStats, b.Stats()[2:], "the same Indexes, liveness and stats")
	assert.Equal(t, lookupsBeforeTheReload, countedLookups.startedLookups.Load(), "no Lookup")
}

func TestAReloadTurningResolveOnForTheOnlyEntryNeverLeavesAMomentWithoutAnAliveBackend(t *testing.T) {
	lookups, probes := &lookupTable{}, newHeldProbes()
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.probe, lookups, []string{"app:8080"}), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	defer probes.releaseProbes()
	listedBackend := backendsOf(b)[0]

	statusCodes := applyReloadWhileServing(t, b, probes, &config.ReloadPlan{
		NextConfig:                   resolvedConfig(config.RoundRobinType, probes.probe, lookups, []string{"app:8080"}, 0),
		AddedEntryNextPositions:      []int{0},
		RemovedEntryRunningPositions: []int{0},
	})

	assert.NotContains(t, statusCodes, fasthttp.StatusServiceUnavailable)
	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b))
	assert.True(t, mocks.MockProxyOf(listedBackend).CloseCalled, "the listed Backend left once the resolved ones Joined")
	for _, stat := range b.Stats() {
		assert.NotZero(t, stat.TotalReqCount, "%s serves", stat.Addr)
	}
}

func TestAReloadChangingAResolvedEntryReplacesItsBackendsAndIPHashKeepsTheirClientIPs(t *testing.T) {
	lookups, probes := &lookupTable{}, newHeldProbes()
	lookups.answer("app", "10.0.0.1", "10.0.0.2", "10.0.0.3")
	b := NewBalancer(resolvedConfig(config.IPHashType, probes.probe, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	defer probes.releaseProbes()
	runningBackends := backendsOf(b)
	clientIPs := make([]string, 1000)
	addressesBeforeTheReload := make([]string, len(clientIPs))
	for i := range clientIPs {
		clientIPs[i] = fmt.Sprintf("10.%d.%d.%d", i/65536, i/256%256, i%256)
		addressesBeforeTheReload[i] = pickedAddress(b, clientIPs[i])
	}
	nextConfig := resolvedConfig(config.IPHashType, probes.probe, lookups, []string{"app:8080"}, 0)
	nextConfig.Backends[0].HealthCheckPath = "/health"

	statusCodes := applyReloadWhileServing(t, b, probes, &config.ReloadPlan{
		NextConfig:                   nextConfig,
		AddedEntryNextPositions:      []int{0},
		RemovedEntryRunningPositions: []int{0},
	})

	assert.NotContains(t, statusCodes, fasthttp.StatusServiceUnavailable, "the new Backends Joined before the old Left")
	require.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080"}, statAddresses(b))
	assert.Equal(t, []uint32{3, 4, 5}, statIndexes(b), "new Backends")
	for _, replaced := range runningBackends {
		assert.True(t, mocks.MockProxyOf(replaced).CloseCalled, "%s's replaced Backend closed", replaced.Addr)
	}
	assert.Equal(t, "http://10.0.0.1:8080/health", backendsOf(b)[0].ProbeURL, "Probed with the changed health_check_path")
	for i, clientIP := range clientIPs {
		assert.Equal(t, addressesBeforeTheReload[i], pickedAddress(b, clientIP), "Client IP %s", clientIP)
	}
}

func TestAReloadChangingAResolvedEntryWhoseLookupFailsKeepsTheReplacedEntrysAddresses(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	b := NewBalancer(resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	lookups.fail("app", errors.New("server misbehaving"))
	applicationLog := observeApplicationLog(t)
	nextConfig := resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
	nextConfig.Backends[0].Weight = 3

	b.ApplyReload(&config.ReloadPlan{
		NextConfig:                   nextConfig,
		KeptEntries:                  []config.KeptEntry{{RunningPosition: 1, NextPosition: 1}},
		AddedEntryNextPositions:      []int{0},
		RemovedEntryRunningPositions: []int{0},
	})

	require.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080", "other:8080"}, statAddresses(b), "the replaced entry's addresses, while DNS fails")
	assert.Equal(t, []uint32{3, 4, 2}, statIndexes(b), "new Backends, under the changed entry")
	assert.Equal(t, uint(3), backendsOf(b)[0].Weight, "the changed weight")
	warnings := applicationLog.FilterMessage("Lookup failed, the entry keeps the addresses of the entry it replaces").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, "app:8080", warnings[0].ContextMap()["entry"])

	b.LookUpResolvedEntries()
	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080", "other:8080"}, statAddresses(b), "later failing Lookups keep them")
	assert.Empty(t, applicationLog.FilterMessage("Lookup failed, divisor keeps the entry's Backends").All(), "the same failure, already logged")
	lookups.answer("app", "10.0.0.3")
	b.LookUpResolvedEntries()
	assert.Equal(t, []string{"10.0.0.3:8080", "other:8080"}, statAddresses(b), "the first answer takes over")
}

func TestAReloadChangingAResolvedEntryWhoseLookupFindsNoAddressKeepsTheReplacedEntrysAddresses(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	b := NewBalancer(resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	lookups.answer("app")
	applicationLog := observeApplicationLog(t)
	nextConfig := resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0)
	nextConfig.Backends[0].Weight = 3

	b.ApplyReload(&config.ReloadPlan{NextConfig: nextConfig, AddedEntryNextPositions: []int{0}, RemovedEntryRunningPositions: []int{0}})

	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b), "kept until 30 seconds without an address")
	warnings := applicationLog.FilterMessage("Lookup found no address, the entry keeps the addresses of the entry it replaces").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, "app:8080", warnings[0].ContextMap()["entry"])
	b.LookUpResolvedEntries()
	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b), "a pass that still finds none keeps them")
}

func TestAReloadWhoseLookupFailsKeepsTheAddressesALookupPassGaveTheReplacedEntryMeanwhile(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	b := NewBalancer(resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	reloadLookups := &lookupTable{}
	reloadLookups.fail("app", errors.New("server misbehaving"))
	blockedReloadLookup := newBlockingLookup(reloadLookups)
	blockedReloadLookup.blocking.Store(true)
	defer blockedReloadLookup.releaseLookups()
	nextConfig := resolvedConfig(config.WeightedRoundRobinType, alwaysAlive, reloadLookups, []string{"app:8080"}, 0)
	nextConfig.LookupFunc = blockedReloadLookup.lookup
	nextConfig.Backends[0].Weight = 3

	reloadApplied := make(chan struct{})
	go func() {
		defer close(reloadApplied)
		b.ApplyReload(&config.ReloadPlan{NextConfig: nextConfig, AddedEntryNextPositions: []int{0}, RemovedEntryRunningPositions: []int{0}})
	}()
	<-blockedReloadLookup.firstBlocked
	lookups.answer("app", "10.0.0.9")
	b.LookUpResolvedEntries()
	blockedReloadLookup.releaseLookups()
	<-reloadApplied

	assert.Equal(t, []string{"10.0.0.9:8080"}, statAddresses(b), "the addresses the replaced entry held when the Reload applied")
}

func TestAReloadAddingAResolvedEntryWhoseLookupFailsIsAppliedAndALaterPassFillsIt(t *testing.T) {
	lookups := &lookupTable{}
	lookups.fail("app", errors.New("server misbehaving"))
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"other:8080"}), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	applicationLog := observeApplicationLog(t)

	applied := b.ApplyReload(&config.ReloadPlan{
		NextConfig:              resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"other:8080", "app:8080"}, 1),
		KeptEntries:             []config.KeptEntry{{RunningPosition: 0, NextPosition: 0}},
		AddedEntryNextPositions: []int{1},
	})

	assert.Equal(t, []string{"other:8080"}, statAddresses(b), "applied, the entry empty")
	assert.Empty(t, applied.AddedBackendAddresses)
	warnings := applicationLog.FilterMessage("Lookup failed, the entry starts with no Backends").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, zapcore.WarnLevel, warnings[0].Level)
	assert.Equal(t, "app:8080", warnings[0].ContextMap()["entry"])

	lookups.answer("app", "10.0.0.1")
	lookUpResolvedEntries(b)
	assert.Equal(t, []string{"other:8080", "10.0.0.1:8080"}, statAddresses(b), "a later pass fills it")
}

func TestAReloadRemovingAResolvedEntryRemovesAllItsBackendsAndNoLaterPassLooksItUp(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	countedLookups := newBlockingLookup(lookups)
	cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
	cfg.LookupFunc = countedLookups.lookup
	b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	resolvedBackends := backendsOf(b)[:2]
	nextConfig := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"other:8080"})
	nextConfig.LookupFunc = countedLookups.lookup

	applied := b.ApplyReload(&config.ReloadPlan{
		NextConfig:                   nextConfig,
		KeptEntries:                  []config.KeptEntry{{RunningPosition: 1, NextPosition: 0}},
		RemovedEntryRunningPositions: []int{0},
	})

	assert.Equal(t, []string{"other:8080"}, statAddresses(b))
	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, applied.RemovedBackendAddresses)
	for _, removed := range resolvedBackends {
		assert.True(t, mocks.MockProxyOf(removed).CloseCalled, "%s closed", removed.Addr)
	}
	lookupsAfterTheReload := countedLookups.startedLookups.Load()
	lookups.answer("app", "10.0.0.3")
	lookUpResolvedEntries(b)
	assert.Equal(t, lookupsAfterTheReload, countedLookups.startedLookups.Load(), "no Lookup of the removed entry")
	assert.Equal(t, []string{"other:8080"}, statAddresses(b))
}

func TestAReloadWhoseAddedEntrysLookupBlocksHoldsUpNeitherALookupPassNorTheLookupLoopsStop(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	lookups.answer("api", "10.0.1.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	blockingLookups := newBlockingLookup(lookups)
	defer blockingLookups.releaseLookups()
	nextConfig := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "api:9000"}, 0, 1)
	nextConfig.LookupFunc = blockingLookups.lookup
	blockingLookups.blocking.Store(true)
	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		b.ApplyReload(&config.ReloadPlan{
			NextConfig:              nextConfig,
			KeptEntries:             []config.KeptEntry{{RunningPosition: 0, NextPosition: 0}},
			AddedEntryNextPositions: []int{1},
		})
	}()
	<-blockingLookups.firstBlocked

	lookups.answer("app", "10.0.0.2")
	completesWhileTheLookupBlocks(t, "a Lookup pass", func() { b.LookUpResolvedEntries() })
	assert.Equal(t, []string{"10.0.0.2:8080"}, statAddresses(b), "the pass's answer is applied")
	completesWhileTheLookupBlocks(t, "the Lookup loop's stop", b.StopLookupLoop)

	blockingLookups.releaseLookups()
	<-reloaded
	assert.Equal(t, []string{"10.0.0.2:8080", "10.0.1.1:9000"}, statAddresses(b), "the Reload is applied once its Lookup returns")
}

func TestApplyReloadReportsTheBackendAddressesItAddedAndRemoved(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1", "10.0.0.2")
	lookups.answer("api", "10.0.1.2", "10.0.1.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080", "gone:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	applied := b.ApplyReload(&config.ReloadPlan{
		NextConfig:                   resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"other:8080", "api:9000", "new:8080"}, 1),
		KeptEntries:                  []config.KeptEntry{{RunningPosition: 1, NextPosition: 0}},
		AddedEntryNextPositions:      []int{1, 2},
		RemovedEntryRunningPositions: []int{0, 2},
	})

	assert.Equal(t, types.AppliedReload{
		AddedBackendAddresses:   []string{"10.0.1.1:9000", "10.0.1.2:9000", "new:8080"},
		RemovedBackendAddresses: []string{"10.0.0.1:8080", "10.0.0.2:8080", "gone:8080"},
		KeptBackendCount:        1,
	}, applied)
}

func TestAReloadChangingOnlyResolveIntervalRestartsTheLookupTimerAndChangesNoBackend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups := &lookupTable{}
		lookups.answer("app", "10.0.0.1")
		countedLookups := newBlockingLookup(lookups)
		cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
		cfg.LookupFunc = countedLookups.lookup
		cfg.ResolveInterval = 10 * time.Second
		b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck
		backendsBeforeTheReload := backendsOf(b)
		time.Sleep(time.Second)

		nextConfig := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
		nextConfig.LookupFunc = countedLookups.lookup
		nextConfig.ResolveInterval = 2 * time.Second
		applied := b.ApplyReload(&config.ReloadPlan{
			NextConfig:             nextConfig,
			KeptEntries:            []config.KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			ResolveIntervalChanged: true,
		})

		assert.Equal(t, backendsBeforeTheReload, backendsOf(b), "no Backend changed")
		assert.Empty(t, applied.AddedBackendAddresses)
		assert.Empty(t, applied.RemovedBackendAddresses)
		require.Equal(t, int64(1), countedLookups.startedLookups.Load(), "the boot Lookup, none by the Reload")
		time.Sleep(2*time.Second - time.Nanosecond)
		synctest.Wait()
		assert.Equal(t, int64(1), countedLookups.startedLookups.Load())
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		assert.Equal(t, int64(2), countedLookups.startedLookups.Load(), "a pass the next resolve_interval after the Reload")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Equal(t, int64(3), countedLookups.startedLookups.Load(), "and every next resolve_interval after")
	})
}

func TestReloadsLeavingResolveIntervalAloneKeepTheLookupSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups := &lookupTable{}
		lookups.answer("app", "10.0.0.1")
		countedLookups := newBlockingLookup(lookups)
		cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0)
		cfg.LookupFunc = countedLookups.lookup
		cfg.ResolveInterval = 5 * time.Second
		b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck

		keepEverything := &config.ReloadPlan{NextConfig: cfg, KeptEntries: []config.KeptEntry{{RunningPosition: 0, NextPosition: 0}}}
		for range 10 {
			b.ApplyReload(keepEverything)
			time.Sleep(time.Second)
			synctest.Wait()
		}

		assert.Equal(t, int64(3), countedLookups.startedLookups.Load(), "the boot Lookup and a pass every 5s: Reloads more frequent than resolve_interval must not starve the passes")
	})
}

func TestAReloadAndALookupPassArrivingTogetherEndAlikeInEitherOrder(t *testing.T) {
	for _, test := range []struct {
		name                 string
		nextEntryURLs        []string
		nextResolvedPosition []int
		plan                 config.ReloadPlan
		expectedAddresses    []string
	}{
		{
			name:                 "the Reload keeps the looked up entry",
			nextEntryURLs:        []string{"app:8080", "other:8080", "new:8080"},
			nextResolvedPosition: []int{0},
			plan: config.ReloadPlan{
				KeptEntries:             []config.KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
				AddedEntryNextPositions: []int{2},
			},
			expectedAddresses: []string{"10.0.0.2:8080", "other:8080", "new:8080"},
		},
		{
			name:          "the Reload removes the looked up entry",
			nextEntryURLs: []string{"other:8080", "new:8080"},
			plan: config.ReloadPlan{
				KeptEntries:                  []config.KeptEntry{{RunningPosition: 1, NextPosition: 0}},
				AddedEntryNextPositions:      []int{1},
				RemovedEntryRunningPositions: []int{0},
			},
			expectedAddresses: []string{"other:8080", "new:8080"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, order := range []struct {
				name              string
				applyBothTogether func(t *testing.T, b LoadBalancer, blockingLookups *blockingLookup, plan *config.ReloadPlan)
			}{
				{"the pass first", func(t *testing.T, b LoadBalancer, blockingLookups *blockingLookup, plan *config.ReloadPlan) {
					blockingLookups.blocking.Store(true)
					passEnded := make(chan struct{})
					go func() {
						defer close(passEnded)
						b.LookUpResolvedEntries()
					}()
					<-blockingLookups.firstBlocked
					b.ApplyReload(plan)
					blockingLookups.releaseLookups()
					<-passEnded
				}},
				{"the Reload first", func(_ *testing.T, b LoadBalancer, _ *blockingLookup, plan *config.ReloadPlan) {
					b.ApplyReload(plan)
					b.LookUpResolvedEntries()
				}},
			} {
				t.Run(order.name, func(t *testing.T) {
					lookups := &lookupTable{}
					lookups.answer("app", "10.0.0.1")
					blockingLookups := newBlockingLookup(lookups)
					cfg := resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0)
					cfg.LookupFunc = blockingLookups.lookup
					b := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
					defer b.Shutdown() //nolint:errcheck
					defer blockingLookups.releaseLookups()
					plan := test.plan
					plan.NextConfig = resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, test.nextEntryURLs, test.nextResolvedPosition...)
					plan.NextConfig.LookupFunc = blockingLookups.lookup
					lookups.answer("app", "10.0.0.2")

					order.applyBothTogether(t, b, blockingLookups, &plan)

					assert.Equal(t, test.expectedAddresses, statAddresses(b))
				})
			}
		})
	}
}
