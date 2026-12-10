package core

import (
	"errors"
	"net"
	"os"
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

const (
	lookupFailedMessage          = "Lookup failed, divisor keeps the entry's Backends"
	lookupSucceededAgainMessage  = "Lookup succeeded again"
	entryEmptiedMessage          = "Lookup found no address for 30 seconds, the entry has no Backends"
	noAddressFoundBeforeEmptying = 30 * time.Second
)

func noAddressFound(hostname string) func(*lookupTable) {
	return func(l *lookupTable) { l.setOutcome(hostname, types.LookupOutcome{}) }
}

func servedStatus(b types.IBalancer) int {
	ctx := mocks.RequestFrom("10.1.0.1")
	b.Serve()(ctx)
	return ctx.Response.StatusCode()
}

func TestWhileLookupsFailTheEntryKeepsItsBackendsWithTheirLivenessStatsAndIndexes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
		lookups.answer("app", "10.0.0.1", "10.0.0.2")
		b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck
		probes.SetAlive(backendsOf(b)[1], false)
		probeAllBackends(b)
		for range 3 {
			b.Serve()(mocks.RequestFrom("10.1.0.1"))
		}
		backendsBefore, statsBefore := backendsOf(b), b.Stats()

		lookups.fail("app", errors.New("i/o timeout"))
		for range 60 {
			lookUpResolvedEntries(b)
			time.Sleep(5 * time.Second)
		}

		assert.Equal(t, backendsBefore, backendsOf(b), "the same Backends after five minutes of failing Lookups")
		assert.Equal(t, statsBefore, b.Stats(), "the same Indexes, liveness and stats")
	})
}

func TestABackendKeptThroughFailingLookupsGoesDownAndRejoinsByItsProbes(t *testing.T) {
	lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
	lookups.answer("app", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	kept := backendsOf(b)[0]
	lookups.fail("app", errors.New("server misbehaving"))
	lookUpResolvedEntries(b)

	probes.SetAlive(kept, false)
	probeAllBackends(b)
	lookUpResolvedEntries(b)
	assert.False(t, b.Stats()[0].IsHostAlive, "Down by its Probe")
	assert.Equal(t, fasthttp.StatusServiceUnavailable, servedStatus(b))

	probes.SetAlive(kept, true)
	probeAllBackends(b)
	lookUpResolvedEntries(b)
	assert.True(t, b.Stats()[0].IsHostAlive, "Rejoined by its Probe")
	assert.Equal(t, fasthttp.StatusOK, servedStatus(b))
	assert.Same(t, kept, backendsOf(b)[0])
}

func TestWhileLookupsFindNoAddressTheEntryKeepsItsBackendsFor30SecondsThenHasNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		applicationLog := observeApplicationLog(t)
		lookups := &lookupTable{}
		lookups.answer("app", "10.0.0.1", "10.0.0.2")
		b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck

		noAddressFound("app")(lookups)
		lookUpResolvedEntries(b)
		time.Sleep(noAddressFoundBeforeEmptying - time.Second)
		lookUpResolvedEntries(b)
		assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b), "kept while the run is under 30 seconds")
		assert.Equal(t, fasthttp.StatusOK, servedStatus(b))

		time.Sleep(time.Second)
		lookUpResolvedEntries(b)
		assert.Empty(t, b.Stats(), "no Backends once the run has lasted 30 seconds")
		assert.Equal(t, fasthttp.StatusServiceUnavailable, servedStatus(b), "no other Backend is Alive")

		for range 10 {
			time.Sleep(5 * time.Second)
			lookUpResolvedEntries(b)
		}
		emptied := applicationLog.FilterMessage(entryEmptiedMessage).All()
		require.Len(t, emptied, 1, "one line, however long no address is found after")
		assert.Equal(t, zapcore.WarnLevel, emptied[0].Level)
		assert.Equal(t, "app:8080", emptied[0].ContextMap()["entry"])
		assert.Equal(t, []any{"10.0.0.1:8080", "10.0.0.2:8080"}, emptied[0].ContextMap()["removed"])
	})
}

func TestAnEmptiedEntryBesideAnotherLeavesTheOtherServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lookups := &lookupTable{}
		lookups.answer("app", "10.0.0.1")
		b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080", "other:8080"}, 0), nil, mocks.CreateNewMockProxy)
		defer b.Shutdown() //nolint:errcheck

		noAddressFound("app")(lookups)
		lookUpResolvedEntries(b)
		time.Sleep(noAddressFoundBeforeEmptying)
		lookUpResolvedEntries(b)

		assert.Equal(t, []string{"other:8080"}, statAddresses(b))
		assert.Equal(t, fasthttp.StatusOK, servedStatus(b))
	})
}

func TestAnyOtherOutcomeEndsTheNoAddressRun(t *testing.T) {
	for _, test := range []struct {
		name                    string
		interrupt               func(*lookupTable)
		addressesAfterInterrupt []string
	}{
		{"a failed Lookup restarts the 30 seconds", func(l *lookupTable) { l.fail("app", errors.New("i/o timeout")) }, []string{"10.0.0.1:8080"}},
		{"an answer with addresses ends the run and is applied", func(l *lookupTable) { l.answer("app", "10.0.0.2") }, []string{"10.0.0.2:8080"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lookups := &lookupTable{}
				lookups.answer("app", "10.0.0.1")
				b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
				defer b.Shutdown() //nolint:errcheck

				noAddressFound("app")(lookups)
				lookUpResolvedEntries(b)
				time.Sleep(20 * time.Second)
				test.interrupt(lookups)
				lookUpResolvedEntries(b)
				assert.Equal(t, test.addressesAfterInterrupt, statAddresses(b))

				time.Sleep(5 * time.Second)
				noAddressFound("app")(lookups)
				lookUpResolvedEntries(b)
				time.Sleep(noAddressFoundBeforeEmptying - time.Second)
				lookUpResolvedEntries(b)
				assert.Equal(t, test.addressesAfterInterrupt, statAddresses(b), "a new run started after the interruption, under 30 seconds old")

				time.Sleep(time.Second)
				lookUpResolvedEntries(b)
				assert.Empty(t, b.Stats(), "the new run has lasted 30 seconds")
			})
		})
	}
}

func TestAFailingLookupLogsOnceUntilItsErrorChangesAndOnceWhenItSucceedsAgain(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	failures := func() []string {
		var errorTexts []string
		for _, line := range applicationLog.FilterMessage(lookupFailedMessage).All() {
			assert.Equal(t, zapcore.WarnLevel, line.Level)
			assert.Equal(t, "app:8080", line.ContextMap()["entry"])
			errorTexts = append(errorTexts, line.ContextMap()["error"].(string))
		}
		return errorTexts
	}
	successesAgain := func() int { return applicationLog.FilterMessage(lookupSucceededAgainMessage).Len() }

	lookups.fail("app", errors.New("server misbehaving"))
	for range 3 {
		lookUpResolvedEntries(b)
	}
	assert.Equal(t, []string{"server misbehaving"}, failures(), "one warning across several passes")

	lookups.fail("app", errors.New("i/o timeout"))
	lookUpResolvedEntries(b)
	lookUpResolvedEntries(b)
	assert.Equal(t, []string{"server misbehaving", "i/o timeout"}, failures(), "a changed error text logs again")
	assert.Zero(t, successesAgain())

	lookups.answer("app", "10.0.0.1")
	lookUpResolvedEntries(b)
	lookUpResolvedEntries(b)
	succeeded := applicationLog.FilterMessage(lookupSucceededAgainMessage).All()
	require.Len(t, succeeded, 1, "one line for the first success after the failure")
	assert.Equal(t, zapcore.InfoLevel, succeeded[0].Level)
	assert.Equal(t, "app:8080", succeeded[0].ContextMap()["entry"])

	lookups.fail("app", errors.New("i/o timeout"))
	lookUpResolvedEntries(b)
	assert.Equal(t, []string{"server misbehaving", "i/o timeout", "i/o timeout"}, failures(), "a failure after a success starts again")
}

// failedQueryFromSourcePort is the error Go's resolver returns when its query from sourcePort fails with
// socketError: the source port is part of the error text.
func failedQueryFromSourcePort(sourcePort int, socketError error) error {
	failedRead := &net.OpError{
		Op:     "read",
		Net:    "udp",
		Source: &net.UDPAddr{IP: net.IPv4(172, 17, 0, 2), Port: sourcePort},
		Addr:   &net.UDPAddr{IP: net.IPv4(10, 0, 0, 53), Port: 53},
		Err:    socketError,
	}
	return &net.DNSError{
		Err:         failedRead.Error(),
		Name:        "app",
		Server:      "10.0.0.53:53",
		IsTimeout:   errors.Is(socketError, os.ErrDeadlineExceeded),
		IsTemporary: true,
	}
}

func TestLookupFailuresThatDifferOnlyByTheQuerysSourcePortLogOnce(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck
	connectionRefused := os.NewSyscallError("read", errors.New("connection refused"))

	firstTimeout := failedQueryFromSourcePort(41000, os.ErrDeadlineExceeded)
	lookups.fail("app", firstTimeout)
	lookUpResolvedEntries(b)
	for sourcePort := 41001; sourcePort < 41004; sourcePort++ {
		lookups.fail("app", failedQueryFromSourcePort(sourcePort, os.ErrDeadlineExceeded))
		lookUpResolvedEntries(b)
	}
	firstRefusal := failedQueryFromSourcePort(42000, connectionRefused)
	lookups.fail("app", firstRefusal)
	lookUpResolvedEntries(b)
	lookups.fail("app", failedQueryFromSourcePort(42001, connectionRefused))
	lookUpResolvedEntries(b)

	var loggedErrors []any
	for _, line := range applicationLog.FilterMessage(lookupFailedMessage).All() {
		loggedErrors = append(loggedErrors, line.ContextMap()["error"])
	}
	assert.Equal(t, []any{firstTimeout.Error(), firstRefusal.Error()}, loggedErrors, "one warning per failure, with the full error text")
}

func TestALookupThatFindsNoAddressAfterFailuresSucceedsAgain(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	lookups.fail("app", errors.New("server misbehaving"))
	lookUpResolvedEntries(b)
	noAddressFound("app")(lookups)
	lookUpResolvedEntries(b)
	lookups.fail("app", errors.New("server misbehaving"))
	lookUpResolvedEntries(b)

	assert.Equal(t, 1, applicationLog.FilterMessage(lookupSucceededAgainMessage).Len(), "the DNS answered: no address is not a failure")
	assert.Equal(t, 2, applicationLog.FilterMessage(lookupFailedMessage).Len(), "the failure after it is a new one")
}

func TestAnEntryLeftEmptyByAFailedBootLookupGetsItsBackendsFromTheFirstPassThatAnswers(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups := &lookupTable{}
	lookups.fail("app", errors.New("server misbehaving"))
	b := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	lookUpResolvedEntries(b)
	assert.Empty(t, b.Stats())
	assert.Zero(t, applicationLog.FilterMessage(lookupFailedMessage).Len(), "the boot warning already told this failure")

	lookups.answer("app", "10.0.0.2", "10.0.0.1")
	lookUpResolvedEntries(b)

	assert.Equal(t, []string{"10.0.0.1:8080", "10.0.0.2:8080"}, statAddresses(b))
	assert.Equal(t, fasthttp.StatusOK, servedStatus(b))
	assert.Equal(t, 1, applicationLog.FilterMessage(lookupSucceededAgainMessage).Len())
}
