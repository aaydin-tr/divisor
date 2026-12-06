package monitoring

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (d *scrapedDivisor) requestCountsInStats(t *testing.T) map[string]uint64 {
	t.Helper()
	res, err := http.Get("http://" + d.monitoringAddress + "/stats")
	require.NoError(t, err)
	defer res.Body.Close()
	var stats struct {
		Backends []types.ProxyStat `json:"backends"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&stats))
	requestCounts := map[string]uint64{}
	for _, backend := range stats.Backends {
		requestCounts[backend.Addr] = backend.TotalReqCount
	}
	return requestCounts
}

// A Retried request counts a failure per failed Attempt, at the failed Backend, and itself once, under the Backend
// that answered: there is no Retry counter. /stats counts every Attempt at the Backend it went to.
func TestARetriedRequestCountsEachFailedAttemptAndItselfOnce(t *testing.T) {
	const clientRequestCount = 6
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		refusing := httptest.NewServer(http.HandlerFunc(answerOK))
		refusingAddress := strings.TrimPrefix(refusing.URL, "http://")
		answeringAddress := newBackend(t, answerOK)
		divisor := startScrapedDivisorInFrontOf(t, stack, refusingAddress, answeringAddress)
		stoppedAfterStartup(t, divisor, refusing)

		for range clientRequestCount {
			require.Equal(t, 200, divisor.send(t, "/"))
		}

		samples := divisor.scrapeMetrics(t)
		attemptsAtTheRefusingBackend := divisor.requestCountsInStats(t)[refusingAddress]
		require.Positive(t, attemptsAtTheRefusingBackend, "round-robin sent some requests to the refusing Backend first")
		assert.Equal(t, float64(attemptsAtTheRefusingBackend), samples.valueOf(t, backendFailuresSeries(refusingAddress, 0, "connect")),
			"one failure per failed Attempt")
		assertOnlyFailureReason(t, samples, refusingAddress, 0, "connect")
		assertNoBackendFailure(t, samples, answeringAddress, 1)

		assert.ElementsMatch(t, []string{requestsSeries(answeringAddress, 1, "200"), noAliveBackendRequestsSeries}, samples.requestsSeriesNames(),
			"each client request counted once, under the Backend that answered it")
		assert.Equal(t, float64(clientRequestCount), samples.valueOf(t, requestsSeries(answeringAddress, 1, "200")))
		assert.Equal(t, uint64(clientRequestCount), divisor.requestCountsInStats(t)[answeringAddress])
		for series := range samples {
			assert.NotContains(t, strings.ToLower(series), "retr", "no Retry counter")
		}
	})
}

// A client request whose every Attempt failed counts once, under the Backend that failed last.
func TestARequestWhoseEveryAttemptFailedCountsUnderTheLastFailedBackend(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		firstRefusing, lastRefusing := httptest.NewServer(http.HandlerFunc(answerOK)), httptest.NewServer(http.HandlerFunc(answerOK))
		firstAddress, lastAddress := strings.TrimPrefix(firstRefusing.URL, "http://"), strings.TrimPrefix(lastRefusing.URL, "http://")
		divisor := startScrapedDivisorInFrontOf(t, stack, firstAddress, lastAddress)
		stoppedAfterStartup(t, divisor, firstRefusing)
		lastRefusing.Close()

		require.Equal(t, 502, divisor.send(t, "/"))

		samples := divisor.scrapeMetrics(t)
		// round-robin's first request takes Backend 1 first, then its Retry takes Backend 0.
		assert.ElementsMatch(t, []string{requestsSeries(firstAddress, 0, "502"), noAliveBackendRequestsSeries}, samples.requestsSeriesNames())
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(firstAddress, 0, "502")))
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(firstAddress, 0, "connect")))
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(lastAddress, 1, "connect")))
		assert.Equal(t, map[string]uint64{firstAddress: 1, lastAddress: 1}, divisor.requestCountsInStats(t), "/stats counts each Attempt")
	})
}
