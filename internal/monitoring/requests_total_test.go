package monitoring

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const noAliveBackendRequestsSeries = `divisor_requests_total{address="",code="503",entry="",index=""}`

func requestsSeries(address string, index int, code string) string {
	return backendSeries("divisor_requests_total", address, index, seriesLabel{"code", code})
}

// requestsSeriesNames lists every divisor_requests_total series scraped.
func (s metricSamples) requestsSeriesNames() []string {
	var names []string
	for series := range s {
		if strings.HasPrefix(series, "divisor_requests_total{") {
			names = append(names, series)
		}
	}
	return names
}

// answerByPath is a Backend whose answer the request path picks; Probes hit "/" and get 200.
func answerByPath(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/status/"):
		status, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/status/"))
		w.WriteHeader(status)
	case r.URL.Path == "/close-without-answering", r.URL.Path == "/fall-back-on-response":
		closeWithoutAnswering(w)
	case r.URL.Path == "/hang":
		waitForClientToLeave(r)
	case r.URL.Path == "/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		waitForClientToLeave(r)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func closeWithoutAnswering(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func waitForClientToLeave(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}
}

func TestEveryStatusTheClientGotCountsOnceUnderThePickedBackend(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, proxyTimeout: 300 * time.Millisecond})

		require.Equal(t, 200, divisor.send(t, "/"))
		require.Equal(t, 404, divisor.send(t, "/status/404"))
		require.Equal(t, 500, divisor.send(t, "/status/500"))
		require.Equal(t, 502, divisor.send(t, "/close-without-answering"))
		require.Equal(t, 504, divisor.send(t, "/hang"))

		samples := divisor.scrapeMetrics(t)
		for _, code := range []string{"200", "404", "500", "502", "504"} {
			assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, code)), code)
		}
	})
}

const answeringMiddlewareCode = `package answering

import (
	"errors"

	"github.com/aaydin-tr/divisor/middleware"
)

type answeringMiddleware struct{}

func New(config map[string]any) middleware.Middleware { return &answeringMiddleware{} }

func (m *answeringMiddleware) OnRequest(ctx *middleware.Context) error {
	switch string(ctx.Path()) {
	case "/short-circuit-on-request":
		ctx.Response.SetStatusCode(429)
		return middleware.ErrShortCircuit
	case "/status-outside-the-valid-range":
		ctx.Response.SetStatusCode(799)
		return middleware.ErrShortCircuit
	case "/fail-on-request":
		return errors.New("middleware failed")
	}
	return nil
}

func (m *answeringMiddleware) OnResponse(ctx *middleware.Context, err error) error {
	if err != nil && string(ctx.Path()) == "/fall-back-on-response" {
		ctx.Response.SetStatusCode(200)
		return middleware.ErrShortCircuit
	}
	return nil
}`

func TestAMiddlewaresAnswerCountsUnderThePickedBackendWithTheStatusItSent(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, middlewareCode: answeringMiddlewareCode})

		require.Equal(t, 429, divisor.send(t, "/short-circuit-on-request"))
		require.Equal(t, 200, divisor.send(t, "/fall-back-on-response"))
		require.Equal(t, 500, divisor.send(t, "/fail-on-request"))
		require.Equal(t, 799, divisor.send(t, "/status-outside-the-valid-range"))

		samples := divisor.scrapeMetrics(t)
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "429")), "OnRequest Short-circuit")
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "200")), "OnResponse Short-circuit")
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "500")), "Middleware error")
		assert.Equal(t, float64(1), samples.valueOf(t, requestsSeries(backendAddress, 0, "other")), "status outside 100-599")
		assert.NotContains(t, samples, requestsSeries(backendAddress, 0, "799"))
	})
}

func TestTheNoAliveBackendAnswerCountsWithEmptyBackendLabels(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		divisor := startScrapedDivisorInFrontOf(t, stack, refusingAddress(t))
		assert.Equal(t, float64(0), divisor.scrapeMetrics(t).valueOf(t, noAliveBackendRequestsSeries), "present at 0 from startup")

		require.Equal(t, 503, divisor.send(t, "/"))

		assert.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, noAliveBackendRequestsSeries))
	})
}

func TestBeforeAnyRequestOnlyTheNoAliveBackendRequestsSeriesExists(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, newBackend(t, answerOK))

	assert.Equal(t, []string{noAliveBackendRequestsSeries}, divisor.scrapeMetrics(t).requestsSeriesNames())
}

func TestAStreamedResponseCountsWhileItsStreamIsStillOpen(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, stack listenerStack) {
		backendAddress := newBackend(t, answerByPath)
		divisor := startScrapedDivisor(t, stack, divisorSetup{backendAddresses: []string{backendAddress}, streaming: true})

		res, err := divisor.client.Get(divisor.proxyURL + "/stream")
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
		firstEvent, err := bufio.NewReader(res.Body).ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "data: first\n", firstEvent, "the stream is open")

		assert.Equal(t, float64(1), divisor.scrapeMetrics(t).valueOf(t, requestsSeries(backendAddress, 0, "200")))
	})
}

func TestRequestsTheHTTP1ListenerRejectsBeforeRoutingAreNotCounted(t *testing.T) {
	divisor := startScrapedDivisor(t, fasthttpStack, divisorSetup{backendAddresses: []string{newBackend(t, answerOK)}, maxRequestBodySize: 16})

	require.Equal(t, 400, sendMalformedRequest(t, strings.TrimPrefix(divisor.proxyURL, "http://")))
	res, err := divisor.client.Post(divisor.proxyURL+"/", "text/plain", strings.NewReader(strings.Repeat("x", 64)))
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, 413, res.StatusCode)

	samples := divisor.scrapeMetrics(t)
	assert.Equal(t, []string{noAliveBackendRequestsSeries}, samples.requestsSeriesNames())
	assert.Equal(t, float64(0), samples.valueOf(t, noAliveBackendRequestsSeries))
}

func sendMalformedRequest(t *testing.T, proxyAddress string) int {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddress)
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "NOT A REQUEST LINE\r\n\r\n")
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode
}

// refusingAddress is an address nothing listens on, so its Backend is Down from startup.
func refusingAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := ln.Addr().String()
	require.NoError(t, ln.Close())
	return address
}
