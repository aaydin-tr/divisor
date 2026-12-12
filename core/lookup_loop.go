package core

import (
	"slices"
	"time"

	"github.com/aaydin-tr/divisor/pkg/helper"
)

func (l *loadBalancer) startLookupLoop(lookupInterval time.Duration) {
	l.lookupInterval.Store(int64(lookupInterval))
	go l.runLookupLoop()
}

func (l *loadBalancer) runLookupLoop() {
	defer close(l.lookupLoopDone)
	ticker := time.NewTicker(l.currentLookupInterval())
	defer ticker.Stop()

	for {
		select {
		case <-l.stopLookupLoop:
			return
		case <-l.lookupIntervalChanged:
			ticker.Reset(l.currentLookupInterval())
		case <-ticker.C:
			l.LookUpResolvedEntries()
		}
	}
}

func (l *loadBalancer) currentLookupInterval() time.Duration {
	return time.Duration(l.lookupInterval.Load())
}

// setLookupInterval restarts the Lookup timer: the next pass is one lookupInterval from now.
func (l *loadBalancer) setLookupInterval(lookupInterval time.Duration) {
	l.lookupInterval.Store(int64(lookupInterval))
	select {
	case l.lookupIntervalChanged <- struct{}{}:
	default:
	}
}

// LookUpResolvedEntries is one Lookup pass: every Resolved entry looked up concurrently with no lock held, then the
// answers applied in one Backend set change, one at a time with a Reload. A no-op once the loop is stopped.
func (l *loadBalancer) LookUpResolvedEntries() {
	l.lookupPassMu.Lock()
	defer l.lookupPassMu.Unlock()
	if helper.IsClosed(l.stopLookupLoop) {
		return
	}

	l.backendSetChangesMu.Lock()
	lookedUpEntries, lookup := slices.Clone(l.backendEntries.entriesInConfigOrder), l.backendEntries.lookup
	l.backendSetChangesMu.Unlock()

	lookupOutcomes := lookUpResolvedEntriesConcurrently(entryConfigsOf(lookedUpEntries), lookup)

	l.backendSetChangesMu.Lock()
	defer l.backendSetChangesMu.Unlock()
	if helper.IsClosed(l.stopLookupLoop) {
		return
	}
	if l.backendEntries.applyLookupOutcomes(lookedUpEntries, lookupOutcomes) {
		l.pool.ReplaceBackends(l.backendEntries.backendList())
	}
}

// StopLookupLoop stops the Lookup loop and waits for its pass in flight, and for any pass applying its answers. No
// pass applies its answers once it returns, one called outside the loop included. Safe to call more than once.
func (l *loadBalancer) StopLookupLoop() {
	l.stopLookupLoopOnce.Do(func() {
		l.backendSetChangesMu.Lock()
		defer l.backendSetChangesMu.Unlock()
		close(l.stopLookupLoop)
	})
	<-l.lookupLoopDone
}
