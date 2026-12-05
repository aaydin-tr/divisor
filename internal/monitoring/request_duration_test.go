package monitoring

import (
	"bufio"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var requestDurationBucketBounds = []string{
	"0.00025", "0.0005", "0.001", "0.0025", "0.005", "0.01", "0.025", "0.05", "0.1",
	"0.25", "0.5", "1", "2.5", "5", "10", "30", "60", "+Inf",
}

func requestDurationBucketSeries(address string, index int, upperBound string) string {
	return backendSeries("divisor_request_duration_seconds_bucket", address, index, seriesLabel{"le", upperBound})
}

func requestDurationCountSeries(address string, index int) string {
	return backendSeries("divisor_request_duration_seconds_count", address, index)
}

func requestDurationSumSeries(address string, index int) string {
	return backendSeries("divisor_request_duration_seconds_sum", address, index)
}

func assertRequestDurationHistogramIsEmpty(t *testing.T, samples metricSamples, address string, index int) {
	t.Helper()
	for _, upperBound := range requestDurationBucketBounds {
		assert.Equal(t, float64(0), samples.valueOf(t, requestDurationBucketSeries(address, index, upperBound)), "le=%s", upperBound)
	}
	assert.Equal(t, float64(0), samples.valueOf(t, requestDurationCountSeries(address, index)))
	assert.Equal(t, float64(0), samples.valueOf(t, requestDurationSumSeries(address, index)))
}

// assertObservedOnceInBucket asserts the one observation is above every bound below upperBound and within upperBound.
func assertObservedOnceInBucket(t *testing.T, samples metricSamples, address string, index int, upperBound string) {
	t.Helper()
	inBucketOrAbove := false
	for _, bound := range requestDurationBucketBounds {
		inBucketOrAbove = inBucketOrAbove || bound == upperBound
		expectedCumulativeCount := float64(0)
		if inBucketOrAbove {
			expectedCumulativeCount = 1
		}
		assert.Equal(t, expectedCumulativeCount, samples.valueOf(t, requestDurationBucketSeries(address, index, bound)), "le=%s", bound)
	}
	assert.Equal(t, float64(1), samples.valueOf(t, requestDurationCountSeries(address, index)))
}

func TestARequestIsObservedInTheBucketOfHowLongItsBackendTook(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		const backendSleep = 60 * time.Millisecond
		backendAddress := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sleep" {
				time.Sleep(backendSleep)
			}
			w.WriteHeader(http.StatusOK)
		})
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

		require.Equal(t, 200, divisor.send(t, "/sleep"))

		samples := divisor.scrapeMetrics(t)
		assertObservedOnceInBucket(t, samples, backendAddress, 0, "0.1")
		observedSeconds := samples.valueOf(t, requestDurationSumSeries(backendAddress, 0))
		assert.GreaterOrEqual(t, observedSeconds, backendSleep.Seconds())
		assert.Less(t, observedSeconds, 0.1)
	})
}

// requestsSummedOverCodes is a Backend's divisor_requests_total summed over every code it was scraped with.
func (s metricSamples) requestsSummedOverCodes(address string, index int) float64 {
	backendLabels := fmt.Sprintf("{address=%q,", address)
	indexLabel := fmt.Sprintf(",index=\"%d\"}", index)
	var sum float64
	for _, series := range s.requestsSeriesNames() {
		if strings.Contains(series, backendLabels) && strings.HasSuffix(series, indexLabel) {
			sum += s[series]
		}
	}
	return sum
}

func TestEveryCountedRequestIsObservedOnceFailuresAndMiddlewareAnswersIncluded(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{
			backendAddresses: []string{backendAddress},
			proxyTimeout:     300 * time.Millisecond,
			middlewareCode:   answeringMiddlewareCode,
		})

		require.Equal(t, 200, divisor.send(t, "/"))
		require.Equal(t, 404, divisor.send(t, "/status/404"))
		require.Equal(t, 502, divisor.send(t, "/close-without-answering"))
		require.Equal(t, 504, divisor.send(t, "/hang"))
		require.Equal(t, 429, divisor.send(t, "/short-circuit-on-request"))
		require.Equal(t, 200, divisor.send(t, "/fall-back-on-response"))
		require.Equal(t, 500, divisor.send(t, "/fail-on-request"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(7), samples.requestsSummedOverCodes(backendAddress, 0))
		assert.Equal(t, float64(7), samples.valueOf(t, requestDurationCountSeries(backendAddress, 0)))
		assert.Equal(t, float64(7), samples.valueOf(t, requestDurationBucketSeries(backendAddress, 0, "+Inf")))
	})
}

func TestARequestThatTimesOutIsObservedAtAboutTheProxyTimeout(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, proxyTimeout: 300 * time.Millisecond})

		require.Equal(t, 504, divisor.send(t, "/hang"))

		samples := divisor.scrapeMetrics(t)
		assertObservedOnceInBucket(t, samples, backendAddress, 0, "0.5")
		assert.InDelta(t, 0.3, samples.valueOf(t, requestDurationSumSeries(backendAddress, 0)), 0.1)
	})
}

func TestAStreamedResponseIsObservedAtItsHeadersWhileItsStreamIsStillOpen(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, streaming: true})

		res, err := divisor.client.Get(divisor.proxyURL + "/stream")
		require.NoError(t, err)
		defer res.Body.Close()
		firstEvent, err := bufio.NewReader(res.Body).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "data: first\n", firstEvent, "the stream is open")
		const streamHeldOpenFor = time.Second
		time.Sleep(streamHeldOpenFor)

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestDurationCountSeries(backendAddress, 0)))
		assert.Less(t, samples.valueOf(t, requestDurationSumSeries(backendAddress, 0)), streamHeldOpenFor.Seconds()/10)
	})
}

func TestTheNoAliveBackendAnswerIsNotObserved(t *testing.T) {
	downBackend := refusingAddress(t)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, downBackend)

	require.Equal(t, 503, divisor.send(t, "/"))

	assertRequestDurationHistogramIsEmpty(t, divisor.scrapeMetrics(t), downBackend, 0)
}

func TestEveryBackendsRequestDurationHistogramIsPresentAtZeroAndFollowsReloads(t *testing.T) {
	firstBackend, secondBackend := newBackend(t, answerOK), newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, firstBackend, secondBackend)

	samples := divisor.scrapeMetrics(t)
	assertRequestDurationHistogramIsEmpty(t, samples, firstBackend, 0)
	assertRequestDurationHistogramIsEmpty(t, samples, secondBackend, 1)

	addedBackend := newBackend(t, answerOK)
	divisor.reload(t, firstBackend, addedBackend)

	samples = divisor.scrapeMetrics(t)
	assertRequestDurationHistogramIsEmpty(t, samples, firstBackend, 0)
	assertRequestDurationHistogramIsEmpty(t, samples, addedBackend, 2)
	assert.NotContains(t, samples, requestDurationCountSeries(secondBackend, 1), "a Backend a Reload removed")
	assert.NotContains(t, samples, requestDurationBucketSeries(secondBackend, 1, "+Inf"), "a Backend a Reload removed")
}
