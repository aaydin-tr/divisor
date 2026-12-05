package monitoring

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var backendGaugeNames = []string{"divisor_backend_alive", "divisor_backend_connections"}

const clientConnectionsSeries = "divisor_client_connections"

var removedSeriesNames = []string{
	"backend_total_request_count", "backend_average_response_time",
	"process_memory_mb", "process_memory_percent", "process_cpu_percent",
	"total_goroutine", "total_cpu_percent", "total_memory_percent",
	"backend_alive", "backend_connection_count", "open_conn_count",
}

func startScrapedDivisorInFrontOf(t *testing.T, stack listenerStack, backendAddresses ...string) *scrapedDivisor {
	t.Helper()
	return startScrapedDivisor(t, stack, divisorSetup{backendAddresses: backendAddresses})
}

func TestAScrapeRightAfterARequestAlreadyIncludesIt(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerOK)
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)
		assert.NotContains(t, divisor.scrapeMetrics(t), requestsSeries(backendAddress, 0, "200"))

		require.Equal(t, 200, divisor.send(t, "/"))

		assert.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, requestsSeries(backendAddress, 0, "200")))
	})
}

func TestTwoScrapesWithoutTrafficBetweenThemReadTheSameValues(t *testing.T) {
	backendAddress := newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, backendAddress)
	require.Equal(t, 200, divisor.send(t, "/"))

	first, second := divisor.scrapeMetrics(t), divisor.scrapeMetrics(t)

	for _, series := range []string{
		requestsSeries(backendAddress, 0, "200"),
		requestDurationCountSeries(backendAddress, 0),
		backendSeries("divisor_backend_alive", backendAddress, 0),
		backendSeries("divisor_backend_connections", backendAddress, 0),
	} {
		assert.Equal(t, first.valueOf(t, series), second.valueOf(t, series), series)
	}
}

func TestTheGaugesThatStayCarryTheirDivisorNames(t *testing.T) {
	backendAddress := newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, backendAddress)

	samples := divisor.scrapeMetrics(t)

	assert.Equal(t, float64(1), samples.valueOf(t, backendSeries("divisor_backend_alive", backendAddress, 0)))
	samples.valueOf(t, backendSeries("divisor_backend_connections", backendAddress, 0))
	samples.valueOf(t, clientConnectionsSeries)
}

func TestNoRemovedSeriesIsServed(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		divisor := startScrapedDivisorInFrontOf(t, stack, newBackend(t, answerOK))
		require.Equal(t, 200, divisor.send(t, "/"))

		samples := divisor.scrapeMetrics(t)

		for _, name := range removedSeriesNames {
			assert.False(t, samples.hasSeriesNamed(name), "/metrics still serves %s", name)
		}
	})
}

func TestClientConnectionsCountsAnOpenClientConnectionOnTheHTTP1Listener(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, newBackend(t, answerOK))
	require.Equal(t, float64(0), divisor.scrapeMetrics(t).valueOf(t, clientConnectionsSeries))

	require.Equal(t, 200, divisor.send(t, "/"))

	assert.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, clientConnectionsSeries), "the client keeps its connection alive")
}

func TestClientConnectionsIsAbsentOnTheHTTP2Listener(t *testing.T) {
	for _, stack := range []listenerStack{netHttpHTTP2Stack, netHttpHTTP1Stack} {
		t.Run(stack.name, func(t *testing.T) {
			divisor := startScrapedDivisorInFrontOf(t, stack, newBackend(t, answerOK))
			require.Equal(t, 200, divisor.send(t, "/"))

			assert.False(t, divisor.scrapeMetrics(t).hasSeriesNamed(clientConnectionsSeries), "not measured there, so not a 0")
		})
	}
}

func TestBackendConnectionsCountsAnOpenBackendConnection(t *testing.T) {
	backendAddress := newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, backendAddress)
	connections := backendSeries("divisor_backend_connections", backendAddress, 0)
	require.Equal(t, float64(0), divisor.scrapeMetrics(t).valueOf(t, connections))

	require.Equal(t, 200, divisor.send(t, "/"))

	assert.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, connections), "divisor keeps its Backend connection alive")
}

func TestBackendAliveFlipsWithAProbeRound(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(answerOK))
	t.Cleanup(backend.Close)
	backendAddress := strings.TrimPrefix(backend.URL, "http://")
	divisor := startScrapedDivisor(t, fasthttpStack, divisorSetup{backendAddresses: []string{backendAddress}, healthCheckerTime: 50 * time.Millisecond})
	alive := backendSeries("divisor_backend_alive", backendAddress, 0)
	require.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, alive))

	backend.Close()

	assert.Eventually(t, func() bool { return divisor.scrapeMetrics(t).valueOf(t, alive) == 0 }, 5*time.Second, 20*time.Millisecond)
}

func TestTheStandardGoProcessAndPromhttpSeriesAreStillServed(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, newBackend(t, answerOK))

	samples := divisor.scrapeMetrics(t)

	assert.Positive(t, samples.valueOf(t, "go_goroutines"))
	assert.True(t, samples.hasSeriesNamed("promhttp_metric_handler_requests_total"))
	if runtime.GOOS == "linux" {
		assert.True(t, samples.hasSeriesNamed("process_resident_memory_bytes"))
	}
}

func TestBackendsSharingAnAddressReportOneSeriesEach(t *testing.T) {
	sharedAddress := newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, sharedAddress, sharedAddress)

	require.Equal(t, 200, divisor.send(t, "/"))
	require.Equal(t, 200, divisor.send(t, "/"))

	samples := divisor.scrapeMetrics(t)
	for _, name := range backendGaugeNames {
		samples.valueOf(t, backendSeries(name, sharedAddress, 0))
		samples.valueOf(t, backendSeries(name, sharedAddress, 1))
	}
	assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(sharedAddress, 0, "200")), "round-robin sends one of two requests to each")
	assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(sharedAddress, 1, "200")), "round-robin sends one of two requests to each")
}

func TestAReloadDropsARemovedBackendsSeriesAndAddsAnAddedOnes(t *testing.T) {
	keptAddress, removedAddress, addedAddress := newBackend(t, answerOK), newBackend(t, answerOK), newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, keptAddress, removedAddress)
	require.Equal(t, 200, divisor.send(t, "/"))
	require.Equal(t, 200, divisor.send(t, "/"))
	divisor.scrapeMetrics(t).valueOf(t, requestsSeries(removedAddress, 1, "200"))

	divisor.reload(t, keptAddress, addedAddress)

	samples := divisor.scrapeMetrics(t)
	assert.NotContains(t, samples, requestsSeries(removedAddress, 1, "200"), "a Backend a Reload removed")
	assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(keptAddress, 0, "200")))
	for _, name := range backendGaugeNames {
		assert.NotContains(t, samples, backendSeries(name, removedAddress, 1), "a Backend a Reload removed")
		samples.valueOf(t, backendSeries(name, keptAddress, 0))
		samples.valueOf(t, backendSeries(name, addedAddress, 2))
	}
	assert.Equal(t, float64(0), samples.valueOf(t, requestDurationCountSeries(addedAddress, 2)))
}

func TestTwoMonitoringServersInOneProcessEachServeTheirOwnBackends(t *testing.T) {
	firstAddress, secondAddress := newBackend(t, answerOK), newBackend(t, answerOK)
	first := startScrapedDivisorInFrontOf(t, fasthttpStack, firstAddress)
	second := startScrapedDivisorInFrontOf(t, fasthttpStack, secondAddress)

	firstSamples, secondSamples := first.scrapeMetrics(t), second.scrapeMetrics(t)

	firstSamples.valueOf(t, backendSeries("divisor_backend_alive", firstAddress, 0))
	assert.NotContains(t, firstSamples, backendSeries("divisor_backend_alive", secondAddress, 0))
	secondSamples.valueOf(t, backendSeries("divisor_backend_alive", secondAddress, 0))
	assert.NotContains(t, secondSamples, backendSeries("divisor_backend_alive", firstAddress, 0))
}
