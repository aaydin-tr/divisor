package monitoring

import (
	"strconv"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	addressLabel = "address"
	entryLabel   = "entry"
	indexLabel   = "index"
)

var backendLabels = []string{addressLabel, entryLabel, indexLabel}

var (
	clientConnectionsDescription = prometheus.NewDesc("divisor_client_connections",
		"Client connections open on the HTTP/1.1 listener", nil, nil)
	backendConnectionsDescription = prometheus.NewDesc("divisor_backend_connections",
		"Connections divisor holds open to the Backend", backendLabels, nil)
	backendAliveDescription = prometheus.NewDesc("divisor_backend_alive",
		"1 while the Backend is Alive, 0 while it is Down", backendLabels, nil)

	requestsDescription = prometheus.NewDesc("divisor_requests_total",
		"Requests answered, by the Backend picked and the status the client got; empty address, entry and index: no Backend was Alive",
		[]string{addressLabel, entryLabel, indexLabel, "code"}, nil)
	requestDurationDescription = prometheus.NewDesc("divisor_request_duration_seconds",
		"Time from divisor starting on a request until it had the response it sends (a Streamed response's headers), by the Backend picked",
		backendLabels, nil)
	backendFailuresDescription = prometheus.NewDesc("divisor_backend_failures_total",
		"Attempts that got no response from the Backend, by reason: connect, timeout, no_free_connection or other",
		[]string{addressLabel, entryLabel, indexLabel, "reason"}, nil)
	openWebSocketsDescription = prometheus.NewDesc("divisor_open_websockets",
		"WebSockets open to the Backend: switched by its 101 and not ended", backendLabels, nil)
)

var everyDivisorSeriesDescriptions = []*prometheus.Desc{
	clientConnectionsDescription, backendConnectionsDescription, backendAliveDescription,
	requestsDescription, requestDurationDescription, backendFailuresDescription,
	openWebSocketsDescription,
}

// metricsCollector builds every divisor series from the Metrics read each time /metrics is scraped;
// a Backend a Reload removed is simply no longer in that read.
type metricsCollector struct {
	clientConnections ClientConnectionsCounter
	statsAndMetrics   StatsAndMetricsSource
}

func (c *metricsCollector) Describe(descriptions chan<- *prometheus.Desc) {
	for _, description := range everyDivisorSeriesDescriptions {
		descriptions <- description
	}
}

func (c *metricsCollector) Collect(metrics chan<- prometheus.Metric) {
	gauge := func(description *prometheus.Desc, value float64, labelValues ...string) {
		metrics <- prometheus.MustNewConstMetric(description, prometheus.GaugeValue, value, labelValues...)
	}
	if clientConnectionCount, measured := c.clientConnections.ClientConnectionsCount(); measured {
		gauge(clientConnectionsDescription, float64(clientConnectionCount))
	}

	counter := func(description *prometheus.Desc, value uint64, labelValues ...string) {
		metrics <- prometheus.MustNewConstMetric(description, prometheus.CounterValue, float64(value), labelValues...)
	}

	scraped := c.statsAndMetrics.Metrics()
	counter(requestsDescription, scraped.NoAliveBackendRequests.Count, "", "", "", statusCodeLabel(scraped.NoAliveBackendRequests.StatusCode))
	for backendPosition := range scraped.Backends {
		backend := &scraped.Backends[backendPosition]
		address, entry, index := backend.Address, backend.Entry, strconv.Itoa(backend.Index)
		gauge(backendConnectionsDescription, float64(backend.ConnectionCount), address, entry, index)
		gauge(backendAliveDescription, aliveAsGaugeValue(backend.IsAlive), address, entry, index)
		for _, requestCount := range backend.RequestCounts {
			counter(requestsDescription, requestCount.Count, address, entry, index, statusCodeLabel(requestCount.StatusCode))
		}
		metrics <- requestDurationHistogram(backend.RequestDurations, address, entry, index)
		for reason, failureCount := range backend.Failures {
			counter(backendFailuresDescription, failureCount, address, entry, index, types.BackendFailureReason(reason).String())
		}
		gauge(openWebSocketsDescription, float64(backend.OpenWebSockets), address, entry, index)
	}
}

// newCertificateExpiryGauge reads the served certificate at every scrape, so it follows each Certificate
// reload; one that keeps failing shows as an expiry that does not move (ADR 0012).
func newCertificateExpiryGauge(servedCertificate *certificate.ServedCertificate) prometheus.GaugeFunc {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "divisor_tls_certificate_expiry_timestamp_seconds",
		Help: "When the TLS certificate divisor serves expires (its NotAfter), in Unix seconds",
	}, func() float64 { return float64(servedCertificate.NotAfter().Unix()) })
}

func statusCodeLabel(statusCode int) string {
	if statusCode == types.StatusOutsideValidRange {
		return "other"
	}
	return strconv.Itoa(statusCode)
}

func requestDurationHistogram(histogram types.RequestDurationHistogram, backendLabelValues ...string) prometheus.Metric {
	cumulativeCountByUpperBound := make(map[float64]uint64, len(histogram.Buckets))
	for _, bucket := range histogram.Buckets {
		cumulativeCountByUpperBound[bucket.UpperBoundSeconds] = bucket.CumulativeCount
	}
	return prometheus.MustNewConstHistogram(requestDurationDescription, histogram.Count, histogram.SumSeconds, cumulativeCountByUpperBound, backendLabelValues...)
}

func aliveAsGaugeValue(isAlive bool) float64 {
	if isAlive {
		return 1
	}
	return 0
}
