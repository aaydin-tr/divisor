package core

import (
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/lookup"
	"go.uber.org/zap"
)

// noAddressRunThatEmptiesTheEntry is how long Lookups must find no address, unbroken, before a Resolved entry's
// Backends are removed (ADR 0015).
const noAddressRunThatEmptiesTheEntry = 30 * time.Second

type backendEntry struct {
	entryConfig *config.Backend
	// yieldedBackends is one Backend for an entry that is not resolved, a Resolved entry's by ascending address.
	yieldedBackends []*pool.Backend
	// failedLookup is the failure of the failing Lookups, nil while they do not fail.
	failedLookup *lookup.Failure
	// noAddressSince is when the unbroken run of Lookups that found no address began, zero outside such a run.
	noAddressSince time.Time
}

// backendEntries holds the running config's Backend entries with the Backends each yielded (ADR 0015). Calls must not
// overlap, but newEntries, which reads only newBackend, may run beside them.
type backendEntries struct {
	newBackend           func(entryConfig *config.Backend, dialedAddress string) *pool.Backend
	entriesInConfigOrder []*backendEntry
	// lookup is the last applied config's, as the Probe is.
	lookup types.Lookup
}

func newBackendEntries(entryConfigs []config.Backend, lookUp types.Lookup, newBackend func(*config.Backend, string) *pool.Backend) *backendEntries {
	entryConfigsInConfigOrder := make([]*config.Backend, len(entryConfigs))
	for position := range entryConfigs {
		entryConfigsInConfigOrder[position] = &entryConfigs[position]
	}
	entries := &backendEntries{newBackend: newBackend, lookup: lookUp}
	bootEntries, lookupOutcomes := entries.newEntries(entryConfigsInConfigOrder, lookUp)
	for position, entry := range bootEntries {
		entry.logAStartWithNoBackends(lookupOutcomes[position])
	}
	entries.entriesInConfigOrder = bootEntries
	return entries
}

func (e *backendEntries) newEntries(entryConfigs []*config.Backend, lookUp types.Lookup) ([]*backendEntry, []types.LookupOutcome) {
	lookupOutcomes := lookUpResolvedEntriesConcurrently(entryConfigs, lookUp)
	entries := make([]*backendEntry, len(entryConfigs))
	for position, entryConfig := range entryConfigs {
		entries[position] = e.newEntry(entryConfig, lookupOutcomes[position])
	}
	return entries, lookupOutcomes
}

func lookUpResolvedEntriesConcurrently(entryConfigs []*config.Backend, lookUp types.Lookup) []types.LookupOutcome {
	lookupOutcomes := make([]types.LookupOutcome, len(entryConfigs))
	var lookups sync.WaitGroup
	for position, entryConfig := range entryConfigs {
		if !entryConfig.Resolve {
			continue
		}
		lookups.Go(func() {
			hostname, _ := entryConfig.HostAndPort()
			lookupOutcomes[position] = lookUp(hostname)
		})
	}
	lookups.Wait()
	return lookupOutcomes
}

func (e *backendEntries) newEntry(entryConfig *config.Backend, lookupOutcome types.LookupOutcome) *backendEntry {
	entry := &backendEntry{entryConfig: entryConfig}
	if !entryConfig.Resolve {
		entry.yieldedBackends = []*pool.Backend{e.newBackend(entryConfig, entryConfig.Url)}
		return entry
	}
	if lookupOutcome.Err != nil {
		entry.failedLookup = new(lookup.FailureOf(lookupOutcome.Err))
	}
	for _, address := range ascendingAddressesOnce(lookupOutcome.Addresses) {
		entry.yieldedBackends = append(entry.yieldedBackends, e.newBackend(entryConfig, dialedAddressOf(entryConfig, address)))
	}
	return entry
}

func (entry *backendEntry) logAStartWithNoBackends(lookupOutcome types.LookupOutcome) {
	switch {
	case len(entry.yieldedBackends) > 0:
	case lookupOutcome.Err != nil:
		zap.S().Warnw("Lookup failed, the entry starts with no Backends", "entry", entry.entryConfig.Url, "error", lookupOutcome.Err.Error())
	default:
		zap.S().Warnw("Lookup found no address, the entry starts with no Backends", "entry", entry.entryConfig.Url)
	}
}

// keepTheReplacedEntrysAddresses starts a changed Resolved entry whose Lookup found nothing at the addresses of the
// entry it replaces, which that Lookup's outcome would have kept (ADR 0015).
func (e *backendEntries) keepTheReplacedEntrysAddresses(entry, replacedEntry *backendEntry, lookupOutcome types.LookupOutcome) {
	for _, replacedBackend := range replacedEntry.yieldedBackends {
		entry.yieldedBackends = append(entry.yieldedBackends, e.newBackend(entry.entryConfig, replacedBackend.Addr))
	}
	if lookupOutcome.Err != nil {
		zap.S().Warnw("Lookup failed, the entry keeps the addresses of the entry it replaces", "entry", entry.entryConfig.Url, "error", lookupOutcome.Err.Error())
		return
	}
	entry.noAddressSince = replacedEntry.noAddressSince
	if entry.noAddressSince.IsZero() {
		entry.noAddressSince = time.Now()
	}
	zap.S().Warnw("Lookup found no address, the entry keeps the addresses of the entry it replaces", "entry", entry.entryConfig.Url)
}

func dialedAddressOf(entryConfig *config.Backend, address netip.Addr) string {
	_, port := entryConfig.HostAndPort()
	return net.JoinHostPort(address.String(), port)
}

func entryConfigsOf(entries []*backendEntry) []*config.Backend {
	entryConfigs := make([]*config.Backend, len(entries))
	for position, entry := range entries {
		entryConfigs[position] = entry.entryConfig
	}
	return entryConfigs
}

// applyLookupOutcomes applies each Resolved entry's Lookup outcome, unless a Reload removed the entry since it was
// looked up, and says whether the Backend list changed.
func (e *backendEntries) applyLookupOutcomes(lookedUpEntries []*backendEntry, lookupOutcomes []types.LookupOutcome) (backendListChanged bool) {
	for position, entry := range lookedUpEntries {
		if !entry.entryConfig.Resolve || !slices.Contains(e.entriesInConfigOrder, entry) {
			continue
		}
		if e.applyLookupOutcome(entry, lookupOutcomes[position]) {
			backendListChanged = true
		}
	}
	return backendListChanged
}

func (e *backendEntries) applyLookupOutcome(entry *backendEntry, lookupOutcome types.LookupOutcome) (backendsChanged bool) {
	if lookupOutcome.Err != nil {
		entry.noAddressSince = time.Time{}
		entry.logLookupFailedOncePerFailure(lookupOutcome.Err)
		return false
	}
	entry.logLookupSucceededAgainAfterAFailure()
	if len(lookupOutcome.Addresses) == 0 {
		return entry.emptyOnceNoAddressFoundForTheWholeRun(time.Now())
	}
	entry.noAddressSince = time.Time{}
	return e.makeTheAnsweredAddressesTheBackends(entry, lookupOutcome.Addresses)
}

func (entry *backendEntry) logLookupFailedOncePerFailure(lookupError error) {
	failure := lookup.FailureOf(lookupError)
	if entry.failedLookup != nil && *entry.failedLookup == failure {
		return
	}
	entry.failedLookup = &failure
	zap.S().Warnw("Lookup failed, divisor keeps the entry's Backends", "entry", entry.entryConfig.Url, "error", lookupError.Error())
}

func (entry *backendEntry) logLookupSucceededAgainAfterAFailure() {
	if entry.failedLookup == nil {
		return
	}
	entry.failedLookup = nil
	zap.S().Infow("Lookup succeeded again", "entry", entry.entryConfig.Url)
}

func (entry *backendEntry) emptyOnceNoAddressFoundForTheWholeRun(now time.Time) (backendsChanged bool) {
	if entry.noAddressSince.IsZero() {
		entry.noAddressSince = now
	}
	if now.Sub(entry.noAddressSince) < noAddressRunThatEmptiesTheEntry || len(entry.yieldedBackends) == 0 {
		return false
	}

	removedAddresses := addressesOf(entry.yieldedBackends)
	entry.yieldedBackends = nil
	zap.S().Warnw("Lookup found no address for 30 seconds, the entry has no Backends", "entry", entry.entryConfig.Url, "removed", removedAddresses)
	return true
}

// makeTheAnsweredAddressesTheBackends keeps the Backend of an address already there and gives a new one a new Backend.
func (e *backendEntries) makeTheAnsweredAddressesTheBackends(entry *backendEntry, addresses []netip.Addr) (backendsChanged bool) {
	runningBackendsByAddress := make(map[string]*pool.Backend, len(entry.yieldedBackends))
	for _, backend := range entry.yieldedBackends {
		runningBackendsByAddress[backend.Addr] = backend
	}
	answeredAddresses := ascendingAddressesOnce(addresses)
	nextBackends := make([]*pool.Backend, 0, len(answeredAddresses))
	addedAddresses := []string{}
	for _, address := range answeredAddresses {
		dialedAddress := dialedAddressOf(entry.entryConfig, address)
		backend, kept := runningBackendsByAddress[dialedAddress]
		if !kept {
			backend = e.newBackend(entry.entryConfig, dialedAddress)
			addedAddresses = append(addedAddresses, dialedAddress)
		}
		nextBackends = append(nextBackends, backend)
	}
	removedAddresses := addressesOfBackendsMissingFrom(entry.yieldedBackends, nextBackends)
	if len(addedAddresses) == 0 && len(removedAddresses) == 0 {
		return false
	}

	entry.yieldedBackends = nextBackends
	zap.S().Infow("Lookup applied", "entry", entry.entryConfig.Url, "added", addedAddresses, "removed", removedAddresses)
	return true
}

// ascendingAddressesOnce compares addresses as addresses, not as text: 10.0.0.9 comes before 10.0.0.10.
func ascendingAddressesOnce(addresses []netip.Addr) []netip.Addr {
	sortedAddresses := slices.Clone(addresses)
	slices.SortFunc(sortedAddresses, netip.Addr.Compare)
	return slices.Compact(sortedAddresses)
}

// bootBackendList numbers the Backends 0..n-1 in list order: their Indexes at boot.
func (e *backendEntries) bootBackendList() []*pool.Backend {
	backends := e.backendList()
	for position, backend := range backends {
		backend.Index = position
	}
	return backends
}

// backendList is every entry's Backends, the entries in config order.
func (e *backendEntries) backendList() []*pool.Backend {
	backends := make([]*pool.Backend, 0, len(e.entriesInConfigOrder))
	for _, entry := range e.entriesInConfigOrder {
		backends = append(backends, entry.yieldedBackends...)
	}
	return backends
}

// addedEntries are a Reload's added entries, an added Resolved entry looked up as at boot.
type addedEntries struct {
	entries        []*backendEntry
	lookupOutcomes []types.LookupOutcome
}

func (e *backendEntries) newAddedEntries(plan *config.ReloadPlan) addedEntries {
	entries, lookupOutcomes := e.newEntries(configsAt(plan.NextConfig.Backends, plan.AddedEntryNextPositions), plan.NextConfig.LookupFunc)
	return addedEntries{entries: entries, lookupOutcomes: lookupOutcomes}
}

// removedResolvedEntriesByURL reads the entries as they stand when the Reload applies: a Lookup pass may have changed
// them while the added entries were looked up.
func (e *backendEntries) removedResolvedEntriesByURL(plan *config.ReloadPlan) map[string]*backendEntry {
	entriesByURL := map[string]*backendEntry{}
	for _, position := range plan.RemovedEntryRunningPositions {
		if entry := e.entriesInConfigOrder[position]; entry.entryConfig.Resolve && entriesByURL[entry.entryConfig.Url] == nil {
			entriesByURL[entry.entryConfig.Url] = entry
		}
	}
	return entriesByURL
}

// applyReload makes the plan's next entries the running ones, a kept entry with the Backends it already yielded and no
// Lookup, and returns the next Backend list.
func (e *backendEntries) applyReload(plan *config.ReloadPlan, added addedEntries) ([]*pool.Backend, types.AppliedReload) {
	replacedEntriesByURL := e.removedResolvedEntriesByURL(plan)
	for i, entry := range added.entries {
		if replacedEntry := replacedEntriesByURL[entry.entryConfig.Url]; len(entry.yieldedBackends) == 0 && replacedEntry != nil && len(replacedEntry.yieldedBackends) > 0 {
			e.keepTheReplacedEntrysAddresses(entry, replacedEntry, added.lookupOutcomes[i])
			continue
		}
		entry.logAStartWithNoBackends(added.lookupOutcomes[i])
	}
	runningBackends := e.backendList()
	e.lookup = plan.NextConfig.LookupFunc
	nextEntries := make([]*backendEntry, len(plan.NextConfig.Backends))
	for _, kept := range plan.KeptEntries {
		nextEntries[kept.NextPosition] = e.entriesInConfigOrder[kept.RunningPosition]
	}
	for i, nextPosition := range plan.AddedEntryNextPositions {
		nextEntries[nextPosition] = added.entries[i]
	}
	e.entriesInConfigOrder = nextEntries
	nextBackends := e.backendList()
	addedBackendAddresses := addressesOfBackendsMissingFrom(nextBackends, runningBackends)
	return nextBackends, types.AppliedReload{
		AddedBackendAddresses:   addedBackendAddresses,
		RemovedBackendAddresses: addressesOfBackendsMissingFrom(runningBackends, nextBackends),
		KeptBackendCount:        len(nextBackends) - len(addedBackendAddresses),
	}
}

func addressesOf(backends []*pool.Backend) []string {
	addresses := make([]string, len(backends))
	for i, backend := range backends {
		addresses[i] = backend.Addr
	}
	return addresses
}

func addressesOfBackendsMissingFrom(backends, otherBackends []*pool.Backend) []string {
	addresses := []string{}
	for _, backend := range backends {
		if !slices.Contains(otherBackends, backend) {
			addresses = append(addresses, backend.Addr)
		}
	}
	return addresses
}

func configsAt(entryConfigs []config.Backend, positions []int) []*config.Backend {
	configs := make([]*config.Backend, len(positions))
	for i, position := range positions {
		configs[i] = &entryConfigs[position]
	}
	return configs
}
