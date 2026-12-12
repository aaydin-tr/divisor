package core

import (
	"net/http"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// fieldNamesOf are a line's fields in the order the Access log writes them.
func fieldNamesOf(line observer.LoggedEntry) []string {
	fieldNames := make([]string, len(line.Context))
	for i, field := range line.Context {
		fieldNames[i] = field.Key
	}
	return fieldNames
}

// withTrustedProxyAfterClientIP is fieldNames as a line whose TCP peer is a Trusted proxy writes them.
func withTrustedProxyAfterClientIP(fieldNames ...string) []string {
	return append([]string{fieldNames[0], "trusted_proxy"}, fieldNames[1:]...)
}

var (
	answeredRequestFieldNames = []string{"client_ip", "method", "path", "status", "backend", "request_seq", "duration_ms", "bytes_out"}
	noAliveBackendFieldNames  = []string{"client_ip", "method", "path", "status", "duration_ms", "bytes_out"}
)

// kindsOfAccessLogLine are the three places a line is written from, each with the Backends that make a GET end there.
var kindsOfAccessLogLine = []struct {
	name           string
	probe          types.IsHostAlive
	backendAddress func(t *testing.T) string
	wantStatus     int
	fieldNames     []string
}{
	{
		"an answered request", alwaysAlive,
		func(t *testing.T) string { return newRecordingBackend(t).address() },
		http.StatusOK, answeredRequestFieldNames,
	},
	{
		"a response that is Streamed under server.streaming, its line written when the stream ends", alwaysAlive,
		newEventStreamBackend,
		http.StatusOK, answeredRequestFieldNames,
	},
	{
		"the no-Alive-Backend 503", neverAlive,
		func(*testing.T) string { return "localhost:1" },
		http.StatusServiceUnavailable, noAliveBackendFieldNames,
	},
}

// onlyAccessLogLine waits for a Streamed response's line, which is written when its stream ends.
func onlyAccessLogLine(t *testing.T, accessLog *observer.ObservedLogs) observer.LoggedEntry {
	t.Helper()
	require.Eventually(t, func() bool { return accessLog.Len() > 0 }, 5*time.Second, time.Millisecond, "no Access log line")
	require.Equal(t, 1, accessLog.Len(), "one line per client request")
	return accessLog.All()[0]
}

func TestEveryKindOfAccessLogLineNamesTheTCPPeerWheneverItIsATrustedProxy(t *testing.T) {
	chains := []struct {
		name              string
		forwardedForLines []string
		wantClientIP      string
	}{
		{"whose X-Forwarded-For names a client", []string{"203.0.113.9"}, "203.0.113.9"},
		{"that sent no X-Forwarded-For", nil, loopbackClient},
		{"whose X-Forwarded-For gave nothing", []string{"203.0.113.9, unknown"}, loopbackClient},
	}
	for _, kind := range kindsOfAccessLogLine {
		for _, chain := range chains {
			t.Run(kind.name+" from a Trusted proxy "+chain.name, func(t *testing.T) {
				onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
					cfg := streamingBalancerConfig(streaming, kind.probe, kind.backendAddress(t))
					divisorFrontend, accessLog := startDivisorTrusting(t, trustingTheLoopbackClient, cfg, nil, startFrontend)

					require.Equal(t, kind.wantStatus, getWithForwardedFor(t, divisorFrontend, chain.forwardedForLines...))

					line := onlyAccessLogLine(t, accessLog)
					assert.Equal(t, chain.wantClientIP, line.ContextMap()["client_ip"])
					assert.Equal(t, loopbackClient, line.ContextMap()["trusted_proxy"], "the TCP peer's address, without a port")
					assert.Equal(t, withTrustedProxyAfterClientIP(kind.fieldNames...), fieldNamesOf(line))
				})
			})
		}
	}
}

func TestNoKindOfAccessLogLineChangesForATCPPeerThatIsNotATrustedProxy(t *testing.T) {
	for _, kind := range kindsOfAccessLogLine {
		for listName, trustedProxies := range listsUnderWhichTheLoopbackClientIsNotATrustedProxy {
			t.Run(kind.name+" when "+listName, func(t *testing.T) {
				onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
					cfg := streamingBalancerConfig(streaming, kind.probe, kind.backendAddress(t))
					divisorFrontend, accessLog := startDivisorTrusting(t, trustedProxies, cfg, nil, startFrontend)

					require.Equal(t, kind.wantStatus, getWithForwardedFor(t, divisorFrontend, "203.0.113.9"))

					line := onlyAccessLogLine(t, accessLog)
					assert.Equal(t, loopbackClient, line.ContextMap()["client_ip"])
					assert.Equal(t, kind.fieldNames, fieldNamesOf(line), "the fields it had before, and no trusted_proxy")
				})
			})
		}
	}
}

func TestARetriedRequestsOneLineNamesTheTrustedProxyOnceBesideItsFailedBackends(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		refused, answering := refusedAddress(t), newRecordingBackend(t)
		refusedThenAnswering := streamingBalancerConfig(streaming, alwaysAlive, refused, answering.address())
		divisorFrontend, accessLog := startDivisorTrusting(t, trustingTheLoopbackClient, refusedThenAnswering, nil, startFrontend)

		const requestCount = 2
		for range requestCount {
			require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, "203.0.113.9"))
		}

		require.Equal(t, requestCount, accessLog.Len(), "one line per client request")
		retriedLines := accessLog.Filter(func(line observer.LoggedEntry) bool {
			_, retried := line.ContextMap()["failed_backends"]
			return retried
		}).All()
		require.Len(t, retriedLines, 1, "round-robin sent one of the two to the refused Backend first")
		assert.Equal(t, []any{refused}, retriedLines[0].ContextMap()["failed_backends"])
		assert.Equal(t, "203.0.113.9", retriedLines[0].ContextMap()["client_ip"])
		assert.Equal(t, loopbackClient, retriedLines[0].ContextMap()["trusted_proxy"])
		assert.Equal(t,
			[]string{"client_ip", "trusted_proxy", "method", "path", "status", "backend", "request_seq", "failed_backends", "duration_ms", "bytes_out"},
			fieldNamesOf(retriedLines[0]))
	})
}

const forbiddingMiddleware = `
package mw

import "github.com/aaydin-tr/divisor/middleware"

type Forbidder struct{}

func (m *Forbidder) OnRequest(ctx *middleware.Context) error {
	ctx.Response.SetStatusCode(403)
	return middleware.ErrShortCircuit
}

func (m *Forbidder) OnResponse(ctx *middleware.Context, err error) error {
	return nil
}

func New(config map[string]any) middleware.Middleware {
	return &Forbidder{}
}
`

func TestARequestAMiddlewareShortCircuitsNamesTheTrustedProxyOnItsLine(t *testing.T) {
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		backend := newRecordingBackend(t)
		forbidder, err := middleware.NewExecutor([]config.Middleware{{Name: "forbidder", Code: forbiddingMiddleware}})
		require.NoError(t, err)
		cfg := streamingBalancerConfig(streaming, alwaysAlive, backend.address())
		divisorFrontend, accessLog := startDivisorTrusting(t, trustingTheLoopbackClient, cfg, forbidder, startFrontend)

		require.Equal(t, http.StatusForbidden, getWithForwardedFor(t, divisorFrontend, "203.0.113.9"))

		require.Empty(t, backend.servedRequests(), "the Middleware answered the request itself")
		line := onlyAccessLogLine(t, accessLog)
		assert.Equal(t, true, line.ContextMap()["short_circuit"])
		assert.Equal(t, "203.0.113.9", line.ContextMap()["client_ip"])
		assert.Equal(t, loopbackClient, line.ContextMap()["trusted_proxy"])
		assert.Equal(t, withTrustedProxyAfterClientIP(append(answeredRequestFieldNames, "short_circuit")...), fieldNamesOf(line))
	})
}

// client_ip equal to trusted_proxy is all that tells of such a chain: a load balancer's health checks send it all day.
func TestATrustedProxysChainThatGaveNothingWritesNoApplicationLogLine(t *testing.T) {
	chainsThatGiveNothing := [][]string{nil, {"unknown"}, {"203.0.113.9, "}, {""}}
	onEveryListenerStackAndStreamingValue(t, func(t *testing.T, streaming bool, startFrontend func(*testing.T, LoadBalancer) frontend) {
		applicationLog := observeApplicationLog(t)
		balancer, _ := newBalancerRecordingTheClientIP(t, streaming, trustingTheLoopbackClient)
		accessLog := observeAccessLog(t)
		divisorFrontend := startFrontend(t, balancer)
		applicationLog.TakeAll()

		for _, chain := range chainsThatGiveNothing {
			require.Equal(t, http.StatusOK, getWithForwardedFor(t, divisorFrontend, chain...))
		}

		for _, line := range accessLog.All() {
			assert.Equal(t, loopbackClient, line.ContextMap()["client_ip"])
			assert.Equal(t, loopbackClient, line.ContextMap()["trusted_proxy"])
		}
		assert.Len(t, accessLog.All(), len(chainsThatGiveNothing))
		assert.Empty(t, applicationLog.All())
	})
}

// lineDroppingCore is an Access log that is on and takes no line: divisor builds every line, and zap's encoder, whose
// sync.Pools drop objects at random under the race detector, never blurs the count of a request's allocations.
type lineDroppingCore struct{ zapcore.Core }

func (lineDroppingCore) Enabled(zapcore.Level) bool { return true }

func (lineDroppingCore) Check(_ zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return checked
}

// allocationsPerRequestUnderTheAccessLog counts what a request from 10.0.0.7 allocates, sent with forwardedFor as its
// X-Forwarded-For lines.
func allocationsPerRequestUnderTheAccessLog(t *testing.T, accessLog *zap.Logger, cfg *config.Config, forwardedFor ...string) float64 {
	t.Helper()
	restoreAccessLog := logger.ReplaceAccessLogger(accessLog)
	defer restoreAccessLog()
	balancer := NewBalancer(cfg, nil, mocks.CreateNewMockProxy)
	defer balancer.Shutdown() //nolint:errcheck
	serve := balancer.Serve()
	ctx := mocks.RequestFrom("10.0.0.7")
	return testing.AllocsPerRun(200, func() {
		ctx.Request.Header.Del("X-Forwarded-For")
		for _, line := range forwardedFor {
			ctx.Request.Header.Add("X-Forwarded-For", line)
		}
		serve(ctx)
	})
}

// allocationsTheAccessLogCostsARequest is what a request to the config's only Backend allocates with the Access log
// on, less what it allocates with the Access log off.
func allocationsTheAccessLogCostsARequest(t *testing.T, newConfig func() *config.Config) float64 {
	t.Helper()
	accessLogOn, accessLogOff := zap.New(lineDroppingCore{zapcore.NewNopCore()}), zap.NewNop()
	return allocationsPerRequestUnderTheAccessLog(t, accessLogOn, newConfig()) - allocationsPerRequestUnderTheAccessLog(t, accessLogOff, newConfig())
}

func TestNamingTheTrustedProxyCostsTheAccessLogNoAllocation(t *testing.T) {
	accessLogCostUnder := func(trustedProxies []string) float64 {
		return allocationsTheAccessLogCostsARequest(t, func() *config.Config {
			return withTrustedProxies(t, balancerConfig(config.RoundRobinType, alwaysAlive, "10.0.0.1:8080"), trustedProxies)
		})
	}
	emptyList := accessLogCostUnder(nil)

	require.Positive(t, emptyList, "the Access log is on: a line's entry and fields are allocated")
	assert.Equal(t, emptyList, accessLogCostUnder(trustingThe10Network), "a Trusted proxy's line, trusted_proxy and all, costs what a line costs under the empty list")
	assert.Equal(t, emptyList, accessLogCostUnder([]string{"192.0.2.0/24"}), "so does the line of a peer that is not a Trusted proxy")
}

func TestARequestFromATrustedProxyThatIsItselfTheClientIPAllocatesWhatOneFromAnyOtherPeerDoes(t *testing.T) {
	accessLogs := []struct {
		name   string
		logger *zap.Logger
	}{
		{"the Access log off", zap.NewNop()},
		{"the Access log on", zap.New(lineDroppingCore{zapcore.NewNopCore()})},
	}
	answers := []struct {
		name  string
		probe types.IsHostAlive
	}{
		{"answered by a Backend", alwaysAlive},
		{"answered 503 with no Alive Backend", neverAlive},
	}
	chains := []struct {
		name         string
		forwardedFor []string
	}{
		{"sending no X-Forwarded-For", nil},
		{"whose X-Forwarded-For names only itself", []string{"10.0.0.7"}},
	}
	for _, accessLog := range accessLogs {
		for _, answer := range answers {
			for _, chain := range chains {
				t.Run(chain.name+", "+answer.name+", "+accessLog.name, func(t *testing.T) {
					allocationsWhenTheListIs := func(trustedProxies []string) float64 {
						cfg := withTrustedProxies(t, balancerConfig(config.RoundRobinType, answer.probe, "10.0.0.1:8080"), trustedProxies)
						return allocationsPerRequestUnderTheAccessLog(t, accessLog.logger, cfg, chain.forwardedFor...)
					}
					fromAPeerThatIsNotTrusted := allocationsWhenTheListIs([]string{"192.0.2.0/24"})

					assert.Equal(t, fromAPeerThatIsNotTrusted, allocationsWhenTheListIs(trustingThe10Network), "from a Trusted proxy")
					assert.Equal(t, fromAPeerThatIsNotTrusted, allocationsWhenTheListIs(nil), "under the empty list")
				})
			}
		}
	}
}
