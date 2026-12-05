package monitoring

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var everyBackendFailureReason = []string{"connect", "timeout", "no_free_connection", "other"}

func backendFailuresSeries(address string, index int, reason string) string {
	return backendSeries("divisor_backend_failures_total", address, index, seriesLabel{"reason", reason})
}

func assertNoBackendFailure(t *testing.T, samples metricSamples, address string, index int) {
	t.Helper()
	for _, reason := range everyBackendFailureReason {
		assert.Equal(t, float64(0), samples.valueOf(t, backendFailuresSeries(address, index, reason)), reason)
	}
}

func TestEveryBackendsFourFailureReasonsArePresentAtZeroAndFollowReloads(t *testing.T) {
	firstBackend, secondBackend := newBackend(t, answerOK), newBackend(t, answerOK)
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, firstBackend, secondBackend)

	samples := divisor.scrapeMetrics(t)
	assertNoBackendFailure(t, samples, firstBackend, 0)
	assertNoBackendFailure(t, samples, secondBackend, 1)

	addedBackend := newBackend(t, answerOK)
	divisor.reload(t, firstBackend, addedBackend)

	samples = divisor.scrapeMetrics(t)
	assertNoBackendFailure(t, samples, firstBackend, 0)
	assertNoBackendFailure(t, samples, addedBackend, 2)
	for _, reason := range everyBackendFailureReason {
		assert.NotContains(t, samples, backendFailuresSeries(secondBackend, 1, reason), "a Backend a Reload removed")
	}
}

// stoppedAfterStartup is a Backend that passed divisor's startup Probe and then stopped, so divisor's dial is
// refused while the Pool still holds it Alive (the next Probe round is seconds away).
func stoppedAfterStartup(t *testing.T, divisor *scrapedDivisor, backend *httptest.Server) {
	t.Helper()
	backend.Close()
	require.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, backendSeries("divisor_backend_alive", strings.TrimPrefix(backend.URL, "http://"), 0)))
}

func TestARefusedBackendCountsAConnectFailureAndTheClientGets502(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backend := httptest.NewServer(http.HandlerFunc(answerOK))
		backendAddress := strings.TrimPrefix(backend.URL, "http://")
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)
		stoppedAfterStartup(t, divisor, backend)

		require.Equal(t, 502, divisor.send(t, "/"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "connect")))
		assertOnlyFailureReason(t, samples, backendAddress, 0, "connect")
	})
}

// assertOnlyFailureReason asserts that no reason but countedReason was counted.
func assertOnlyFailureReason(t *testing.T, samples metricSamples, address string, index int, countedReason string) {
	t.Helper()
	for _, reason := range everyBackendFailureReason {
		if reason != countedReason {
			assert.Equal(t, float64(0), samples.valueOf(t, backendFailuresSeries(address, index, reason)), reason)
		}
	}
}

func TestABackendHangingPastTheProxyTimeoutCountsATimeoutExactlyWhenTheClientGets504(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, proxyTimeout: 300 * time.Millisecond})

		require.Equal(t, 504, divisor.send(t, "/hang"))
		require.Equal(t, 502, divisor.send(t, "/close-without-answering"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, samples.valueOf(t, requestsSeries(backendAddress, 0, "504")), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "timeout")))
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "timeout")))
	})
}

func TestABackendClosingWithoutAnsweringCountsAnOtherFailure(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

		require.Equal(t, 502, divisor.send(t, "/close-without-answering"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "other")))
		assertOnlyFailureReason(t, samples, backendAddress, 0, "other")
	})
}

func TestABackendsOwn5xxAnswerIsNoFailure(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisorInFrontOf(t, stack, backendAddress)

		require.Equal(t, 500, divisor.send(t, "/status/500"))
		require.Equal(t, 502, divisor.send(t, "/status/502"))
		require.Equal(t, 504, divisor.send(t, "/status/504"))

		assertNoBackendFailure(t, divisor.scrapeMetrics(t), backendAddress, 0)
	})
}

func TestAFailureCountsEvenWhenOnResponseAnswersTheClientWithA200(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backend := httptest.NewServer(http.HandlerFunc(answerOK))
		backendAddress := strings.TrimPrefix(backend.URL, "http://")
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, middlewareCode: answeringMiddlewareCode})
		stoppedAfterStartup(t, divisor, backend)

		require.Equal(t, 200, divisor.send(t, "/fall-back-on-response"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "200")))
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "connect")))
	})
}

func TestAStreamedResponseCutAfterItsHeadersIsNoFailure(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/stream" {
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, streaming: true})

		res, err := divisor.client.Get(divisor.proxyURL + "/stream")
		require.NoError(t, err)
		require.Equal(t, 200, res.StatusCode)
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		require.Error(t, err, "the client sees the stream cut")
		require.Equal(t, "data: first\n\n", string(body))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "200")))
		assertNoBackendFailure(t, samples, backendAddress, 0)
	})
}

func TestABackendWhoseConnectionLimitStaysFullCountsANoFreeConnectionFailure(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		holdingTheOnlyConnection, releaseTheConnection := make(chan struct{}), make(chan struct{})
		backendAddress := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hold" {
				close(holdingTheOnlyConnection)
				<-releaseTheConnection
			}
		})
		t.Cleanup(func() { closeOnce(releaseTheConnection) })
		divisor := startScrapedDivisor(t, stack, divisorSetup{
			backendAddresses:              []string{backendAddress},
			backendMaxConnections:         1,
			backendMaxConnectionWaitLimit: 50 * time.Millisecond,
		})

		heldRequestStatus := make(chan int, 1)
		go func() {
			res, err := divisor.client.Get(divisor.proxyURL + "/hold")
			if err != nil {
				heldRequestStatus <- 0
				return
			}
			_ = res.Body.Close()
			heldRequestStatus <- res.StatusCode
		}()
		<-holdingTheOnlyConnection

		require.Equal(t, 502, divisor.send(t, "/"))
		closeOnce(releaseTheConnection)
		require.Equal(t, 200, <-heldRequestStatus)

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, backendFailuresSeries(backendAddress, 0, "no_free_connection")))
		assertOnlyFailureReason(t, samples, backendAddress, 0, "no_free_connection")
	})
}

func closeOnce(channel chan struct{}) {
	select {
	case <-channel:
	default:
		close(channel)
	}
}
