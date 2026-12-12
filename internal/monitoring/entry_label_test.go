package monitoring

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// answeredLookup is the Lookup a test controls: the addresses each hostname resolves to now.
type answeredLookup struct {
	mu                  sync.Mutex
	addressesByHostname map[string][]netip.Addr
}

func (l *answeredLookup) answer(hostname string, addresses ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.addressesByHostname == nil {
		l.addressesByHostname = map[string][]netip.Addr{}
	}
	parsedAddresses := make([]netip.Addr, len(addresses))
	for i, address := range addresses {
		parsedAddresses[i] = netip.MustParseAddr(address)
	}
	l.addressesByHostname[hostname] = parsedAddresses
}

func (l *answeredLookup) lookup(hostname string) types.LookupOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return types.LookupOutcome{Addresses: l.addressesByHostname[hostname]}
}

// entryAtPortOf is a Resolved entry named hostname on the port of a local Backend address.
func entryAtPortOf(t *testing.T, hostname, backendAddress string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(backendAddress)
	require.NoError(t, err)
	return net.JoinHostPort(hostname, port)
}

func addressOnPortOf(t *testing.T, ip, backendAddress string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(backendAddress)
	require.NoError(t, err)
	return net.JoinHostPort(ip, port)
}

// requestsSummedByEntry is divisor_requests_total summed over every series of one entry, as `sum by (entry)` reads it.
func (s metricSamples) requestsSummedByEntry(entry string) float64 {
	entryLabel := fmt.Sprintf("entry=%q", entry)
	var sum float64
	for _, series := range s.requestsSeriesNames() {
		if strings.Contains(series, entryLabel) {
			sum += s[series]
		}
	}
	return sum
}

func (s metricSamples) seriesWithAddress(address string) []string {
	addressLabel := fmt.Sprintf("address=%q", address)
	var series []string
	for name := range s {
		if strings.Contains(name, addressLabel) {
			series = append(series, name)
		}
	}
	return series
}

func (d *scrapedDivisor) statsRows(t *testing.T) []types.ProxyStat {
	t.Helper()
	res, err := http.Get("http://" + d.monitoringAddress + "/stats")
	require.NoError(t, err)
	defer res.Body.Close()
	var stats struct {
		Backends []types.ProxyStat `json:"backends"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&stats))
	return stats.Backends
}

type scrapedBackend struct{ address, entry string }

func TestEveryBackendSeriesNamesItsEntry(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerOK)
		resolvedEntry := entryAtPortOf(t, "app.test", backendAddress)
		lookups := &answeredLookup{}
		lookups.answer("app.test", "127.0.0.1")
		divisor := startScrapedDivisor(t, stack, divisorSetup{
			backendAddresses:  []string{backendAddress},
			resolvedEntryURLs: []string{resolvedEntry},
			lookup:            lookups.lookup,
		})

		require.Equal(t, 200, divisor.send(t, "/"))
		require.Equal(t, 200, divisor.send(t, "/"))

		samples := divisor.scrapeMetrics(t)
		backends := []scrapedBackend{
			{backendAddress, backendAddress},
			{addressOnPortOf(t, "127.0.0.1", backendAddress), resolvedEntry},
		}
		for index, backend := range backends {
			assert.Equal(t, float64(1), samples.valueOf(t, resolvedBackendSeries("divisor_requests_total", backend.address, backend.entry, index, seriesLabel{"code", "200"})))
			assert.Equal(t, float64(1), samples.valueOf(t, resolvedBackendSeries("divisor_request_duration_seconds_count", backend.address, backend.entry, index)))
			for _, reason := range everyBackendFailureReason {
				assert.Equal(t, float64(0), samples.valueOf(t, resolvedBackendSeries("divisor_backend_failures_total", backend.address, backend.entry, index, seriesLabel{"reason", reason})))
			}
			assert.Equal(t, float64(1), samples.valueOf(t, resolvedBackendSeries("divisor_backend_alive", backend.address, backend.entry, index)))
			samples.valueOf(t, resolvedBackendSeries("divisor_backend_connections", backend.address, backend.entry, index))
		}
	})
}

func TestTwoResolvedEntriesSeriesAreToldApartByEntryAlone(t *testing.T) {
	backendAddress := newBackend(t, answerOK)
	firstEntry, secondEntry := entryAtPortOf(t, "first.test", backendAddress), entryAtPortOf(t, "second.test", backendAddress)
	lookups := &answeredLookup{}
	lookups.answer("first.test", "127.0.0.1")
	lookups.answer("second.test", "127.0.0.1")
	divisor := startScrapedDivisor(t, fasthttpStack, divisorSetup{resolvedEntryURLs: []string{firstEntry, secondEntry}, lookup: lookups.lookup})

	for range 4 {
		require.Equal(t, 200, divisor.send(t, "/"))
	}

	samples := divisor.scrapeMetrics(t)
	assert.Equal(t, float64(2), samples.requestsSummedByEntry(firstEntry), "round-robin sends half the requests to each")
	assert.Equal(t, float64(2), samples.requestsSummedByEntry(secondEntry), "round-robin sends half the requests to each")
	sharedAddress := addressOnPortOf(t, "127.0.0.1", backendAddress)
	for index, entry := range []string{firstEntry, secondEntry} {
		samples.valueOf(t, resolvedBackendSeries("divisor_backend_alive", sharedAddress, entry, index))
	}
}

func TestALookupDropsARemovedAddressSeriesAndANewAddressStartsAtZero(t *testing.T) {
	backendAddress := newBackend(t, answerOK)
	entry := entryAtPortOf(t, "app.test", backendAddress)
	firstAddress, secondAddress := addressOnPortOf(t, "127.0.0.1", backendAddress), addressOnPortOf(t, "127.0.0.2", backendAddress)
	lookups := &answeredLookup{}
	lookups.answer("app.test", "127.0.0.1")
	divisor := startScrapedDivisor(t, fasthttpStack, divisorSetup{resolvedEntryURLs: []string{entry}, lookup: lookups.lookup})
	require.Equal(t, 200, divisor.send(t, "/"))
	divisor.scrapeMetrics(t).valueOf(t, resolvedBackendSeries("divisor_requests_total", firstAddress, entry, 0, seriesLabel{"code", "200"}))

	lookups.answer("app.test", "127.0.0.2")
	divisor.balancer.LookUpResolvedEntries()

	samples := divisor.scrapeMetrics(t)
	assert.Empty(t, samples.seriesWithAddress(firstAddress), "an address the Lookup removed")
	assertStartsAtZero(t, samples, secondAddress, entry, 1)

	lookups.answer("app.test", "127.0.0.1")
	divisor.balancer.LookUpResolvedEntries()

	samples = divisor.scrapeMetrics(t)
	assert.Empty(t, samples.seriesWithAddress(secondAddress), "an address the Lookup removed")
	assertStartsAtZero(t, samples, firstAddress, entry, 2)
	assert.NotContains(t, samples, resolvedBackendSeries("divisor_requests_total", firstAddress, entry, 0, seriesLabel{"code", "200"}),
		"an address that returns is a new Backend, with none of the old one's counts")
}

func assertStartsAtZero(t *testing.T, samples metricSamples, address, entry string, index int) {
	t.Helper()
	for _, reason := range everyBackendFailureReason {
		assert.Equal(t, float64(0), samples.valueOf(t, resolvedBackendSeries("divisor_backend_failures_total", address, entry, index, seriesLabel{"reason", reason})), reason)
	}
	assert.Equal(t, float64(0), samples.valueOf(t, resolvedBackendSeries("divisor_request_duration_seconds_count", address, entry, index)))
	assert.Equal(t, float64(0), samples.valueOf(t, resolvedBackendSeries("divisor_request_duration_seconds_sum", address, entry, index)))
}

func TestStatsRowsNameTheirEntry(t *testing.T) {
	backendAddress := newBackend(t, answerOK)
	resolvedEntry := entryAtPortOf(t, "app.test", backendAddress)
	lookups := &answeredLookup{}
	lookups.answer("app.test", "127.0.0.1")
	divisor := startScrapedDivisor(t, fasthttpStack, divisorSetup{
		backendAddresses:  []string{backendAddress},
		resolvedEntryURLs: []string{resolvedEntry},
		lookup:            lookups.lookup,
	})

	rows := divisor.statsRows(t)

	require.Len(t, rows, 2)
	assert.Equal(t, scrapedBackend{backendAddress, backendAddress}, scrapedBackend{rows[0].Addr, rows[0].Entry}, "an entry that is not resolved is its address")
	assert.Equal(t, scrapedBackend{addressOnPortOf(t, "127.0.0.1", backendAddress), resolvedEntry}, scrapedBackend{rows[1].Addr, rows[1].Entry})
}
