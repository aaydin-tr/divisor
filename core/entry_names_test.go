package core

import (
	"io"
	"net"
	"testing"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// resolvedEntryAt is a Resolved entry named hostname on address's port, which lookups answer with address's IP.
func resolvedEntryAt(t *testing.T, lookups *lookupTable, hostname, address string) string {
	t.Helper()
	ip, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	lookups.answer(hostname, ip)
	return net.JoinHostPort(hostname, port)
}

// backendEntryOf is a line's backend_entry, "" when the line has none.
func backendEntryOf(t *testing.T, line observer.LoggedEntry) string {
	t.Helper()
	backendEntry, written := line.ContextMap()["backend_entry"]
	if !written {
		return ""
	}
	require.NotEmpty(t, backendEntry, "backend_entry is written only with a value")
	return backendEntry.(string)
}

func TestAnAccessLogLineNamesTheEntryOnlyForABackendOfAResolvedEntry(t *testing.T) {
	answering, lookups := newRecordingBackend(t), &lookupTable{}
	resolvedEntry := resolvedEntryAt(t, lookups, "app.test", answering.address())
	balancer := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{answering.address(), resolvedEntry}, 1), nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	accessLog := observeAccessLog(t)

	for range 2 {
		balancer.Serve()(mocks.RequestFrom("10.0.0.7"))
	}

	lines := accessLog.All()
	require.Len(t, lines, 2, "round-robin sends one request to each entry's Backend")
	var backendEntries []string
	for _, line := range lines {
		assert.Equal(t, answering.address(), line.ContextMap()["backend"], "backend is the address either way")
		backendEntries = append(backendEntries, backendEntryOf(t, line))
	}
	assert.ElementsMatch(t, []string{"", resolvedEntry}, backendEntries)
}

func TestARetriedRequestsAccessLogLineListsAddressesAndNamesTheAnsweringBackendsEntry(t *testing.T) {
	tests := []struct {
		name                   string
		resolvedPositions      []int
		answeringEntryResolved bool
	}{
		{"the refused Backend from a Resolved entry", []int{0}, false},
		{"the answering Backend from a Resolved entry", []int{1}, true},
		{"both from Resolved entries", []int{0, 1}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refused, answering, lookups := refusedAddress(t), newRecordingBackend(t), &lookupTable{}
			entryURLs := []string{refused, answering.address()}
			for _, position := range tt.resolvedPositions {
				entryURLs[position] = resolvedEntryAt(t, lookups, []string{"refused.test", "answering.test"}[position], entryURLs[position])
			}
			balancer := NewBalancer(resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, entryURLs, tt.resolvedPositions...), nil, proxy.NewProxyClient)
			defer balancer.Shutdown() //nolint:errcheck
			accessLog := observeAccessLog(t)

			retriedOnce(t, balancer, "")

			lines := accessLog.All()
			retriedLine := lines[len(lines)-1]
			assert.Equal(t, answering.address(), retriedLine.ContextMap()["backend"])
			assert.Equal(t, []any{refused}, retriedLine.ContextMap()["failed_backends"], "failed_backends are addresses")
			wantBackendEntry := ""
			if tt.answeringEntryResolved {
				wantBackendEntry = entryURLs[1]
			}
			assert.Equal(t, wantBackendEntry, backendEntryOf(t, retriedLine), "the last Attempt's Backend's entry")
		})
	}
}

func TestThePoolsLivenessAndRemovalLinesNameTheEntryOfAResolvedBackend(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups, probes := &lookupTable{}, &mocks.ProbeTable{}
	lookups.answer("app", "10.0.0.1")
	b := NewBalancer(resolvedConfig(config.RoundRobinType, probes.Probe, lookups, []string{"app:8080", "plain:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	for _, backend := range backendsOf(b) {
		probes.SetAlive(backend, false)
	}
	probeAllBackends(b)
	for _, backend := range backendsOf(b) {
		probes.SetAlive(backend, true)
	}
	probeAllBackends(b)
	lookups.answer("app", "10.0.0.2")
	lookUpResolvedEntries(b)

	var messages []string
	for _, line := range applicationLog.All() {
		messages = append(messages, line.Message)
	}
	assert.Subset(t, messages, []string{
		"Backend is Alive and in rotation, Addr: 10.0.0.1:8080, Entry: app:8080",
		"Backend is Alive and in rotation, Addr: plain:8080",
		"Backend is Down, leaving rotation, Addr: 10.0.0.1:8080, Entry: app:8080",
		"Backend is Down, leaving rotation, Addr: plain:8080",
		"Backend is Alive again, Rejoining rotation, Addr: 10.0.0.1:8080, Entry: app:8080",
		"Backend is Alive again, Rejoining rotation, Addr: plain:8080",
		"Backend is Alive and in rotation, Addr: 10.0.0.2:8080, Entry: app:8080",
		"Backend removed from the Pool, Addr: 10.0.0.1:8080, Entry: app:8080",
	})
}

func TestAPoolLineNamesTheEntryOfAResolvedBackendThatStartsDown(t *testing.T) {
	applicationLog := observeApplicationLog(t)
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	neverAlive := func(string, string, types.ExpectedProbeStatus) bool { return false }
	b := NewBalancer(resolvedConfig(config.RoundRobinType, neverAlive, lookups, []string{"app:8080"}, 0), nil, mocks.CreateNewMockProxy)
	defer b.Shutdown() //nolint:errcheck

	assert.Len(t, applicationLog.FilterMessage("Backend is Down, it will join the rotation once a Probe succeeds, Addr: 10.0.0.1:8080, Entry: app:8080").All(), 1)
}

// allocationsPerAccessLoggedRequest serves requests to the config's only Backend with the Access log on, written
// as divisor writes it.
func allocationsPerAccessLoggedRequest(t *testing.T, cfg *config.Config) float64 {
	t.Helper()
	encoderConfig := zap.NewProductionEncoderConfig()
	t.Cleanup(logger.ReplaceAccessLogger(zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(encoderConfig), zapcore.AddSync(io.Discard), zapcore.InfoLevel))))
	balancer := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer balancer.Shutdown() //nolint:errcheck
	serve := balancer.Serve()
	ctx := mocks.RequestFrom("10.0.0.7")
	return testing.AllocsPerRun(200, func() {
		ctx.Request.Header.Del("X-Forwarded-For")
		serve(ctx)
	})
}

func TestBackendEntryCostsTheAccessLogNoAllocation(t *testing.T) {
	lookups := &lookupTable{}
	lookups.answer("app", "10.0.0.1")
	ordinaryEntry := allocationsPerAccessLoggedRequest(t, balancerConfig(config.RoundRobinType, alwaysAlive, "10.0.0.1:8080"))
	resolvedEntry := allocationsPerAccessLoggedRequest(t, resolvedConfig(config.RoundRobinType, alwaysAlive, lookups, []string{"app:8080"}, 0))

	assert.Equal(t, ordinaryEntry, resolvedEntry, "a resolved Backend's line, backend_entry and all, allocates as an ordinary one's")
}
