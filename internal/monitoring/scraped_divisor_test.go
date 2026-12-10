package monitoring

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core"
	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/internal/server"
	"github.com/aaydin-tr/divisor/internal/testcert"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/stretchr/testify/require"
)

type listenerStack struct {
	name                 string
	httpVersion          string
	enableClientProtocol func(*http.Protocols)
}

var (
	fasthttpStack     = listenerStack{"fasthttp", config.Http1, func(p *http.Protocols) { p.SetHTTP1(true) }}
	netHttpHTTP2Stack = listenerStack{"net/http HTTP/2", config.Http2, func(p *http.Protocols) { p.SetHTTP2(true) }}
	netHttpHTTP1Stack = listenerStack{"net/http HTTP/1.1", config.Http2, func(p *http.Protocols) { p.SetHTTP1(true) }}

	everyListenerStack = []listenerStack{fasthttpStack, netHttpHTTP2Stack, netHttpHTTP1Stack}
)

func onEveryListenerStack(t *testing.T, test func(t *testing.T, stack listenerStack)) {
	t.Helper()
	for _, stack := range everyListenerStack {
		t.Run(stack.name, func(t *testing.T) { test(t, stack) })
	}
}

func (s listenerStack) scheme() string {
	if s.httpVersion == config.Http2 {
		return "https"
	}
	return "http"
}

// divisorSetup is what a test varies; the rest of the config is the defaults.
type divisorSetup struct {
	backendAddresses   []string
	proxyTimeout       time.Duration
	maxRequestBodySize int
	streaming          bool
	middlewareCode     string
	// Every Backend's max_conn and max_conn_timeout; zero keeps the default.
	backendMaxConnections         int
	backendMaxConnectionWaitLimit time.Duration
	healthCheckerTime             time.Duration
	// resolvedEntryURLs are Resolved entries, listed after backendAddresses and answered by lookup.
	resolvedEntryURLs []string
	lookup            types.Lookup
}

// scrapedDivisor is divisor's real request path (core.NewBalancer with the real proxy client, served on one
// listener stack) plus the Monitoring server a test scrapes.
type scrapedDivisor struct {
	stack             listenerStack
	setup             divisorSetup
	runningConfig     *config.Config
	balancer          core.LoadBalancer
	proxyURL          string
	client            *http.Client
	monitoringAddress string
	certFile, keyFile string
	// nil without TLS.
	servedCertificate *certificate.ServedCertificate
}

func startScrapedDivisor(t *testing.T, stack listenerStack, setup divisorSetup) *scrapedDivisor {
	t.Helper()
	d := &scrapedDivisor{stack: stack, setup: setup}
	if stack.httpVersion == config.Http2 {
		var err error
		d.certFile, d.keyFile, err = testcert.Write(t.TempDir())
		require.NoError(t, err)
	}
	cfg, err := config.ParseConfig([]byte(d.configYAML(setup.backendAddresses)))
	require.NoError(t, err)
	require.NoError(t, cfg.PrepareConfig())
	if setup.lookup != nil {
		cfg.LookupFunc = setup.lookup
	}
	d.runningConfig = cfg

	middlewareExecutor, err := middleware.NewExecutor(cfg.Middlewares)
	require.NoError(t, err)
	d.balancer = core.NewBalancer(cfg, middlewareExecutor, proxy.NewProxyClient)
	require.NotNil(t, d.balancer)

	ln, err := server.Listen("127.0.0.1:0")
	require.NoError(t, err)
	var getCertificate server.GetCertificateFunc
	if cfg.Server.ServesTLS() {
		d.servedCertificate, err = certificate.LoadServedCertificate(cfg.Server.CertFile, cfg.Server.KeyFile)
		require.NoError(t, err)
		getCertificate = d.servedCertificate.GetCertificate
	}
	srv, _, err := server.Start(cfg, d.balancer, ln, getCertificate)
	require.NoError(t, err)
	d.proxyURL = stack.scheme() + "://" + ln.Addr().String()

	monitoringServer, err := Start(srv, d.balancer, d.servedCertificate, cfg.GetMonitoringAddr())
	require.NoError(t, err)
	d.monitoringAddress = monitoringServer.Address()

	var protocols http.Protocols
	stack.enableClientProtocol(&protocols)
	d.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		Protocols:       &protocols,
	}}

	t.Cleanup(func() {
		d.client.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = monitoringServer.Shutdown(ctx)
		_ = d.balancer.Shutdown()
	})
	return d
}

func (d *scrapedDivisor) configYAML(backendAddresses []string) string {
	var yaml strings.Builder
	yaml.WriteString("host: 127.0.0.1\nport: \"0\"\nmonitoring:\n  host: 127.0.0.1\n  port: \"0\"\n")
	if d.setup.healthCheckerTime > 0 {
		fmt.Fprintf(&yaml, "health_checker_time: %s\n", d.setup.healthCheckerTime)
	}
	fmt.Fprintf(&yaml, "server:\n  http_version: %s\n", d.stack.httpVersion)
	if d.stack.httpVersion == config.Http2 {
		fmt.Fprintf(&yaml, "  cert_file: %q\n  key_file: %q\n", d.certFile, d.keyFile)
	}
	if d.setup.proxyTimeout > 0 {
		fmt.Fprintf(&yaml, "  proxy_timeout: %s\n", d.setup.proxyTimeout)
	}
	if d.setup.maxRequestBodySize > 0 {
		fmt.Fprintf(&yaml, "  max_request_body_size: %d\n", d.setup.maxRequestBodySize)
	}
	if d.setup.streaming {
		yaml.WriteString("  streaming: true\n")
	}
	if d.setup.middlewareCode != "" {
		yaml.WriteString("middlewares:\n  - name: test-middleware\n    code: |\n")
		for line := range strings.SplitSeq(d.setup.middlewareCode, "\n") {
			fmt.Fprintf(&yaml, "      %s\n", line)
		}
	}
	yaml.WriteString("backends:\n")
	for _, address := range backendAddresses {
		fmt.Fprintf(&yaml, "  - url: %s\n", address)
		d.writeEntryKeys(&yaml)
	}
	for _, entryURL := range d.setup.resolvedEntryURLs {
		fmt.Fprintf(&yaml, "  - url: %s\n    resolve: true\n", entryURL)
		d.writeEntryKeys(&yaml)
	}
	return yaml.String()
}

func (d *scrapedDivisor) writeEntryKeys(yaml *strings.Builder) {
	if d.setup.backendMaxConnections > 0 {
		fmt.Fprintf(yaml, "    max_conn: %d\n", d.setup.backendMaxConnections)
	}
	if d.setup.backendMaxConnectionWaitLimit > 0 {
		fmt.Fprintf(yaml, "    max_conn_timeout: %s\n", d.setup.backendMaxConnectionWaitLimit)
	}
}

// reload applies a Reload to backendAddresses the way the Reloader does.
func (d *scrapedDivisor) reload(t *testing.T, backendAddresses ...string) {
	t.Helper()
	plan, err := config.PlanReload(d.runningConfig, []byte(d.configYAML(backendAddresses)))
	require.NoError(t, err)
	d.balancer.ApplyReload(plan)
	d.runningConfig = plan.NextConfig
}

// send answers the status the client got.
func (d *scrapedDivisor) send(t *testing.T, path string) int {
	t.Helper()
	res, err := d.client.Get(d.proxyURL + path)
	require.NoError(t, err)
	defer res.Body.Close()
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	return res.StatusCode
}

// metricSamples maps each series, as promhttp writes it (labels sorted), to its value.
type metricSamples map[string]float64

func (d *scrapedDivisor) scrapeMetrics(t *testing.T) metricSamples {
	t.Helper()
	res, err := http.Get("http://" + d.monitoringAddress + "/metrics")
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return parsePrometheusText(t, body)
}

func parsePrometheusText(t *testing.T, body []byte) metricSamples {
	t.Helper()
	samples := metricSamples{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		separator := strings.LastIndexByte(line, ' ')
		require.Positive(t, separator, "malformed sample line %q", line)
		value, err := strconv.ParseFloat(line[separator+1:], 64)
		require.NoError(t, err, "malformed sample value in %q", line)
		samples[line[:separator]] = value
	}
	require.NoError(t, scanner.Err())
	return samples
}

type seriesLabel struct{ name, value string }

// backendSeries names the series of an entry that is not resolved, whose entry is its address.
func backendSeries(metricName, address string, index int, extraLabels ...seriesLabel) string {
	return resolvedBackendSeries(metricName, address, address, index, extraLabels...)
}

// resolvedBackendSeries names a Backend's series the way promhttp writes it: labels sorted by name.
func resolvedBackendSeries(metricName, address, entry string, index int, extraLabels ...seriesLabel) string {
	labels := append([]seriesLabel{{"address", address}, {"entry", entry}, {"index", strconv.Itoa(index)}}, extraLabels...)
	slices.SortFunc(labels, func(a, b seriesLabel) int { return strings.Compare(a.name, b.name) })
	formattedLabels := make([]string, len(labels))
	for position, label := range labels {
		formattedLabels[position] = fmt.Sprintf("%s=%q", label.name, label.value)
	}
	return metricName + "{" + strings.Join(formattedLabels, ",") + "}"
}

// valueOf fails the test when series was not scraped: a missing series is not a zero.
func (s metricSamples) valueOf(t *testing.T, series string) float64 {
	t.Helper()
	value, scraped := s[series]
	require.True(t, scraped, "/metrics has no %s", series)
	return value
}

// hasSeriesNamed reports whether any series of metricName was scraped, whatever its labels.
func (s metricSamples) hasSeriesNamed(metricName string) bool {
	for series := range s {
		if series == metricName || strings.HasPrefix(series, metricName+"{") {
			return true
		}
	}
	return false
}

// newBackend serves handler on a local httptest server and answers its Backend address.
func newBackend(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	return strings.TrimPrefix(backend.URL, "http://")
}

func answerOK(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
