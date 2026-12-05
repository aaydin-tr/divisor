package proxy

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"net"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/middleware"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/aaydin-tr/divisor/pkg/logger"
	middlewarePkg "github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/google/uuid"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

type ProxyFunc func(*config.Backend, map[string]string, *middlewarePkg.Executor) IProxyClient

type IProxyClient interface {
	ReverseProxyHandler(ctx *fasthttp.RequestCtx) error
	Stat() types.ProxyStat
	Metrics() types.BackendMetrics
	TotalRequestCount() uint64
	PendingRequests() int
	AvgResponseTime() float64
	RecentResponseTime() float64
	ResetRecentResponseTime()
	ExpireRecentResponseTime()
	ClaimTrialRequest() bool
	Close() error
}

// Hop-by-hop headers, removed in both directions. RFC 9110 §7.6.1 makes the
// Connection header the authority on which headers are hop-by-hop (see
// delConnectionNominated); this is the RFC 2616 §13.5.1 list, kept for
// backward compatibility with peers that do not nominate them.
var hopHeaders = [][]byte{
	[]byte("Connection"),
	[]byte("Proxy-Connection"), // non-standard but still sent by libcurl and rejected by e.g. google
	[]byte("Keep-Alive"),
	[]byte("Proxy-Authenticate"),
	[]byte("Proxy-Authorization"),
	[]byte("Te"),      // canonicalized version of "TE"
	[]byte("Trailer"), // not Trailers per URL above; https://www.rfc-editor.org/errata_search.php?eid=4522
	[]byte("Transfer-Encoding"),
	[]byte("Upgrade"),
}
var XForwardedFor = []byte("X-Forwarded-For")
var httpB = []byte("http")

// Weight of the newest sample in the response-time moving average. Low enough
// that one slow response cannot steer traffic away from a Backend for long,
// high enough that a Backend turning slow is noticed within a few requests.
const responseTimeSmoothing = 0.2

// A failed request is scored as at least this slow. Scored by real elapsed
// time instead, a Backend refusing connections in microseconds would rank as
// the fastest in the pool and draw every request until the next Probe round.
const failureResponseTimePenalty = 10 * time.Second

// Response times accumulate in microseconds and are reported in milliseconds.
const microsPerMilli = float64(1000)

// An expired Score's way back to measured: its Trial request is due until a
// Pick claims it, then claimed until a sample replaces the Score.
type trialRequestState int32

const (
	noTrialRequest trialRequestState = iota
	trialRequestDue
	trialRequestClaimed
)

// $time is always UTC, RFC 3339 with millisecond precision.
const timeHeaderLayout = "2006-01-02T15:04:05.000Z07:00"

const (
	badGatewayMessage          = `{"message":"bad gateway"}`
	gatewayTimeoutMessage      = `{"message":"gateway timeout"}`
	noAliveBackendsMessage     = `{"message":"no backends available"}`
	internalServerErrorMessage = `{"message":"internal server error"}`
)

type ProxyClient struct {
	proxy                *fasthttp.HostClient
	totalRequestCount    *uint64
	totalResTime         *uint64
	measuredRequestCount *uint64
	recentResTime        *uint64
	trialRequestState    atomic.Int32
	customHeaders        map[string]string
	middlewareExecutor   *middlewarePkg.Executor
	Addr                 string
	addrB                []byte
	proxyTimeout         time.Duration
	streaming            bool
	streamIdleTimeout    time.Duration
	openStreamCount      atomic.Int64

	answeredRequestCounts    statusCodeCounts
	answeredRequestDurations requestDurations
	failedAttemptCounts      backendFailureCounts
}

func (h *ProxyClient) ReverseProxyHandler(ctx *fasthttp.RequestCtx) error {
	requestSequenceNumber := atomic.AddUint64(h.totalRequestCount, 1)
	startedAt := time.Now()

	req := &ctx.Request
	res := &ctx.Response
	clientIP := helper.S2B(ctx.RemoteIP().String())
	mwCtx := middleware.NewContext(ctx)

	shortCircuited := false
	var accessLog *logger.AccessLogEntry
	if logger.AccessLogEnabled() {
		// Copied out of ctx now: a Middleware may rewrite them, and a Streamed
		// response's line may be written after fasthttp has reused ctx.
		accessLog = &logger.AccessLogEntry{
			ClientIP:        helper.B2S(clientIP),
			Method:          string(ctx.Method()),
			Path:            string(ctx.URI().PathOriginal()),
			Backend:         h.Addr,
			RequestSequence: requestSequenceNumber,
		}
	}
	// The client request is answered here, a Streamed response at its headers: counted, observed, and its Access log entry completed.
	defer func() {
		h.recordAnsweredRequest(res.StatusCode(), time.Since(startedAt))
		if accessLog != nil {
			completeAccessLogEntry(accessLog, res, shortCircuited, startedAt)
		}
	}()

	h.preReq(req, clientIP, requestSequenceNumber)

	if h.middlewareExecutor != nil {
		if err := h.middlewareExecutor.RunOnRequest(mwCtx); err != nil {
			h.handBackTrialRequest()
			h.postRes(res)
			if isShortCircuit(err) {
				shortCircuited = true
				return nil
			}
			middlewareError(res, err)
			return err
		}
	}

	// Scored before OnResponse: the Score is the Backend's, whatever a
	// Middleware does with its response afterwards.
	var stream *streamedBody
	var serverErr error
	if h.streaming {
		stream, serverErr = h.forwardAllowingStream(req, res, startedAt)
	} else {
		serverErr = h.doWithProxyTimeout(req, res)
		h.recordOutcome(serverErr, time.Since(startedAt))
	}
	var failureReason types.BackendFailureReason
	if serverErr != nil {
		failureReason = classifyBackendFailure(serverErr)
		h.failedAttemptCounts.count(failureReason)
		if failureReason == types.ProxyTimeoutExpired {
			// OnResponse sees a mid-body read deadline as fasthttp reports one expiring on the headers.
			serverErr = fasthttp.ErrTimeout
		}
		// fasthttp resets res only before an attempt: a failed one leaves the Backend's status and headers.
		res.Reset()
	}

	if h.middlewareExecutor != nil {
		if err := h.middlewareExecutor.RunOnResponse(mwCtx, serverErr); err != nil {
			if stream != nil {
				stream.endWith(streamEndReplacedByMiddleware, err) //nolint:errcheck
			}
			h.postRes(res)
			if isShortCircuit(err) {
				shortCircuited = true
				return serverErr
			}
			middlewareError(res, err)
			return err
		}
	}

	h.postRes(res)
	if serverErr != nil {
		h.serverError(res, serverErr, failureReason)
	}
	if stream != nil {
		stream.forwardTo(res)
	}
	return serverErr
}

// fasthttp treats DoTimeout(0) as already expired, not "no deadline".
func (h *ProxyClient) doWithProxyTimeout(req *fasthttp.Request, res *fasthttp.Response) error {
	if h.proxyTimeout > 0 {
		return h.proxy.DoTimeout(req, res, h.proxyTimeout)
	}
	return h.proxy.Do(req, res)
}

func (h *ProxyClient) recordOutcome(serverErr error, elapsed time.Duration) {
	if serverErr != nil {
		h.recordFailure(elapsed)
	} else {
		h.recordResponseTime(elapsed)
	}
}

// recordAnsweredRequest counts and observes one client request under this Backend with the status the client got (ADR 0014).
func (h *ProxyClient) recordAnsweredRequest(status int, duration time.Duration) {
	h.answeredRequestCounts.count(status)
	h.answeredRequestDurations.observe(duration)
}

func completeAccessLogEntry(accessLog *logger.AccessLogEntry, res *fasthttp.Response, shortCircuited bool, start time.Time) {
	accessLog.Status = res.StatusCode()
	accessLog.ShortCircuit = shortCircuited
	if forwardedStream, isStreamed := streamedBodyOf(res); isStreamed {
		forwardedStream.logAccessAtEnd(accessLog, start)
		return
	}
	accessLog.Duration = time.Since(start)
	accessLog.BytesOut = responseBytesOut(res)
	logger.LogAccess(accessLog)
}

func responseBytesOut(res *fasthttp.Response) int {
	if res.IsBodyStream() {
		return 0
	}
	return len(res.Body())
}

// isShortCircuit reports whether a Middleware answered the request itself
// (CONTEXT.md: Short-circuit); ctx.Response then goes out as it left it.
func isShortCircuit(err error) bool {
	if !errors.Is(err, middleware.ErrShortCircuit) {
		return false
	}
	zap.S().Debugf("middleware short-circuited the request: %s", err)
	return true
}

// recordResponseTime keeps two measures of a successful request: a lifetime
// total for the stats endpoint and a moving average for least-response-time.
// Microseconds: sub-millisecond Backends must not all average to zero, or
// least-response-time cannot tell them apart.
func (h *ProxyClient) recordResponseTime(elapsed time.Duration) {
	atomic.AddUint64(h.totalResTime, uint64(elapsed.Microseconds()))
	atomic.AddUint64(h.measuredRequestCount, 1)
	h.storeRecentResTime(durationMicros(elapsed))
}

// recordFailure feeds only the moving average: a failure must push the
// Backend's Score above healthy peers, not skew the lifetime average of
// successful requests. Timeouts keep their real (larger) elapsed time.
func (h *ProxyClient) recordFailure(elapsed time.Duration) {
	h.storeRecentResTime(durationMicros(max(elapsed, failureResponseTimePenalty)))
}

func durationMicros(d time.Duration) float64 {
	return float64(d) / float64(time.Microsecond)
}

func (h *ProxyClient) storeRecentResTime(micros float64) {
	if h.consumeScoreExpiry() {
		atomic.StoreUint64(h.recentResTime, math.Float64bits(micros))
		return
	}
	for {
		current := atomic.LoadUint64(h.recentResTime)
		next := micros
		if current != 0 {
			next = responseTimeSmoothing*micros + (1-responseTimeSmoothing)*math.Float64frombits(current)
		}
		if atomic.CompareAndSwapUint64(h.recentResTime, current, math.Float64bits(next)) {
			return
		}
	}
}

func (h *ProxyClient) preReq(req *fasthttp.Request, clientIP []byte, requestSequenceNumber uint64) {
	// Nominated headers go first: a client nominating Host or X-Forwarded-For
	// only deletes its own values, and divisor's are set below.
	delConnectionNominated(&req.Header)
	trailerKeys := copyTrailerKeys(req.Header.PeekTrailerKeys())
	for _, h := range hopHeaders {
		req.Header.DelBytes(h)
	}
	reannounceTrailers(req, trailerKeys)

	req.URI().SetSchemeBytes(httpB)
	req.SetHostBytes(h.addrB)
	moveURICredentialsToAuthorization(req)
	// Otherwise fasthttp writes application/octet-stream for a request the
	// client sent without a Content-Type.
	req.Header.SetNoDefaultContentType(true)
	appendForwardedFor(req, clientIP)
	h.setCustomHeaders(req, clientIP, requestSequenceNumber)
}

// Left in the URI, userinfo replaces the client's Authorization header when
// fasthttp writes the request. Precedence and decoding follow net/http.Client.
func moveURICredentialsToAuthorization(req *fasthttp.Request) {
	uri := req.URI()
	if len(uri.Username()) == 0 && len(uri.Password()) == 0 {
		return
	}
	if len(req.Header.Peek(fasthttp.HeaderAuthorization)) == 0 {
		credentials := decodeUserinfo(uri.Username()) + ":" + decodeUserinfo(uri.Password())
		req.Header.Set(fasthttp.HeaderAuthorization, "Basic "+base64.StdEncoding.EncodeToString(helper.S2B(credentials)))
	}
	uri.SetUsername("")
	uri.SetPassword("")
}

func decodeUserinfo(percentEncoded []byte) string {
	decoded, err := url.PathUnescape(helper.B2S(percentEncoded))
	if err != nil {
		return helper.B2S(percentEncoded)
	}
	return decoded
}

// appendForwardedFor adds the Client IP (CONTEXT.md) to the end of the
// X-Forwarded-For chain, as every proxy in a chain does. A client-sent chain
// is passed through, never trusted: the Backend knows the rightmost entry is
// the peer divisor actually saw.
func appendForwardedFor(req *fasthttp.Request, clientIP []byte) {
	prior := req.Header.PeekAll(helper.B2S(XForwardedFor))
	if len(prior) == 0 {
		req.Header.SetBytesKV(XForwardedFor, clientIP)
		return
	}
	chain := make([]byte, 0, len(clientIP)+len(prior)*16)
	for _, value := range prior {
		if len(bytes.TrimSpace(value)) == 0 {
			continue
		}
		chain = append(chain, value...)
		chain = append(chain, ", "...)
	}
	chain = append(chain, clientIP...)
	// Del before Set: Set replaces only the first of repeated header lines.
	req.Header.DelBytes(XForwardedFor)
	req.Header.SetBytesKV(XForwardedFor, chain)
}

func (h *ProxyClient) postRes(res *fasthttp.Response) {
	delConnectionNominated(&res.Header)
	for _, h := range hopHeaders {
		res.Header.DelBytes(h)
	}
}

type headerSet interface {
	PeekAll(key string) [][]byte
	DelBytes(key []byte)
}

var contentLengthHeader = []byte(fasthttp.HeaderContentLength)

// Tokens that name no header to delete: "close" and "keep-alive" are
// connection options (Keep-Alive the header is in hopHeaders); Content-Length
// is framing on a streamed body, and ReverseProxy keeps framing intact too.
var connectionOptions = [][]byte{[]byte("close"), []byte("keep-alive"), contentLengthHeader}

// delConnectionNominated removes the headers a Connection header nominates as
// hop-by-hop (RFC 9110 §7.6.1), the way net/http's ReverseProxy does. Header
// names are always normalized on both stacks, so DelBytes matches whatever
// case the peer used.
func delConnectionNominated(h headerSet) {
	for _, value := range h.PeekAll(fasthttp.HeaderConnection) {
		for token := range bytes.SplitSeq(value, helper.S2B(",")) {
			if token = bytes.TrimSpace(token); len(token) > 0 && !isConnectionOption(token) {
				h.DelBytes(token)
			}
		}
	}
}

func isConnectionOption(token []byte) bool {
	for _, option := range connectionOptions {
		if bytes.EqualFold(token, option) {
			return true
		}
	}
	return false
}

// middlewareError answers a Middleware failure. Whatever the response held —
// a Backend's reply, an earlier Middleware's edits — is discarded: a failed
// Middleware's response cannot be trusted, and an untouched pooled response
// would otherwise go out as an empty 200 OK. The error text stays in the
// Application log: it may name internals the client must not see.
func middlewareError(res *fasthttp.Response, err error) {
	zap.S().Errorf("Middleware returned an error, answering 500: %s", err)
	res.Reset()
	res.SetStatusCode(fasthttp.StatusInternalServerError)
	res.Header.Set("Content-Type", "application/json")
	res.SetBodyString(internalServerErrorMessage)
}

const NoAliveBackendsStatusCode = fasthttp.StatusServiceUnavailable

// NoAliveBackends answers a request that arrived while every Backend is Down:
// 503 until a Probe lets one Rejoin.
func NoAliveBackends(ctx *fasthttp.RequestCtx) {
	ctx.Response.SetStatusCode(NoAliveBackendsStatusCode)
	ctx.Response.SetConnectionClose()
	ctx.Response.Header.Set("Content-Type", "application/json")
	ctx.Response.SetBodyString(noAliveBackendsMessage)

	// No Backend was involved, so backend/request_seq are omitted and the
	// duration is zero: divisor did no upstream work on this path.
	if logger.AccessLogEnabled() {
		logger.LogAccess(&logger.AccessLogEntry{
			ClientIP: ctx.RemoteIP().String(),
			Method:   helper.B2S(ctx.Method()),
			Path:     string(ctx.URI().PathOriginal()),
			Status:   NoAliveBackendsStatusCode,
			BytesOut: len(noAliveBackendsMessage),
		})
	}
}

const bodyTooLargeMessage = `{"message":"request body too large"}`

// ErrorHandler mirrors fasthttp's default request-error handling, except an
// oversized body maps to 413 instead of the generic 400.
func ErrorHandler(ctx *fasthttp.RequestCtx, err error) {
	var smallBuffer *fasthttp.ErrSmallBuffer
	var netErr *net.OpError
	switch {
	case errors.Is(err, fasthttp.ErrBodyTooLarge):
		ctx.Response.Reset()
		ctx.Response.SetStatusCode(fasthttp.StatusRequestEntityTooLarge)
		ctx.Response.Header.Set("Content-Type", "application/json")
		ctx.Response.SetBodyString(bodyTooLargeMessage)
	case errors.As(err, &smallBuffer):
		ctx.Error("Too big request header", fasthttp.StatusRequestHeaderFieldsTooLarge)
	case errors.As(err, &netErr) && netErr.Timeout():
		ctx.Error("Request timeout", fasthttp.StatusRequestTimeout)
	default:
		ctx.Error("Error when parsing request", fasthttp.StatusBadRequest)
	}
}

// 504 means proxy_timeout expired on a hanging Backend; 502 covers everything
// else. Dial timeouts stay 502: an unreachable Backend is Down, not hanging.
// The underlying error names Backend addresses and dial details, so it is
// logged, not sent.
func (h *ProxyClient) serverError(res *fasthttp.Response, err error, failureReason types.BackendFailureReason) {
	zap.S().Infof("error when proxying the request: %s", err)
	status, message := fasthttp.StatusBadGateway, badGatewayMessage
	if failureReason == types.ProxyTimeoutExpired {
		status, message = fasthttp.StatusGatewayTimeout, gatewayTimeoutMessage
	}
	res.SetStatusCode(status)
	res.SetConnectionClose()
	res.Header.Set("Content-Type", "application/json")
	res.SetBodyString(message)
}

func (h *ProxyClient) setCustomHeaders(req *fasthttp.Request, clientIP []byte, requestSequenceNumber uint64) {
	for k, v := range h.customHeaders {
		switch v {
		case "$remote_addr":
			req.Header.SetBytesV(k, clientIP)
		case "$time":
			req.Header.Set(k, time.Now().UTC().Format(timeHeaderLayout))
		case "$incremental":
			req.Header.Set(k, strconv.FormatUint(requestSequenceNumber, 10))
		case "$uuid":
			req.Header.Set(k, uuid.New().String())
		}
	}
}

func (h *ProxyClient) Stat() types.ProxyStat {
	return types.ProxyStat{
		TotalReqCount: h.TotalRequestCount(),
		AvgResTime:    h.AvgResponseTime(),
		Addr:          h.Addr,
		LastUseTime:   h.proxy.LastUseTime(),
		ConnsCount:    h.proxy.ConnsCount(),
	}
}

// Metrics leaves Index and liveness to the Pool, which owns them.
func (h *ProxyClient) Metrics() types.BackendMetrics {
	return types.BackendMetrics{
		Address:          h.Addr,
		ConnectionCount:  h.proxy.ConnsCount(),
		RequestCounts:    h.answeredRequestCounts.answeredCodes(),
		RequestDurations: h.answeredRequestDurations.histogram(),
		Failures:         h.failedAttemptCounts.counts(),
	}
}

// TotalRequestCount counts every request routed to the Backend, a
// Middleware-answered one included.
func (h *ProxyClient) TotalRequestCount() uint64 {
	return atomic.LoadUint64(h.totalRequestCount)
}

// PendingRequests counts a Streamed response until it closes; fasthttp's own
// count ends when the headers arrive.
func (h *ProxyClient) PendingRequests() int {
	return h.proxy.PendingRequests() + int(h.openStreamCount.Load())
}

// AvgResponseTime returns the lifetime average over successful requests in
// milliseconds; totalResTime accumulates microseconds. Failed and in-flight
// requests count toward totalRequestCount but not here — dividing by them
// would drag the average down.
func (h *ProxyClient) AvgResponseTime() float64 {
	rc := atomic.LoadUint64(h.measuredRequestCount)
	if rc == 0 {
		return 0
	}

	return float64(atomic.LoadUint64(h.totalResTime)) / microsPerMilli / float64(rc)
}

// RecentResponseTime returns a moving average of the last response times in
// milliseconds, or 0 while the Backend is unmeasured. Unlike the lifetime
// average it decays, and failures are scored as slow, so a failing Backend
// loses traffic instead of keeping its last healthy Score.
func (h *ProxyClient) RecentResponseTime() float64 {
	return math.Float64frombits(atomic.LoadUint64(h.recentResTime)) / microsPerMilli
}

// ResetRecentResponseTime makes the Backend read as unmeasured again, with no
// Trial request due: its first answer sets the Score.
func (h *ProxyClient) ResetRecentResponseTime() {
	atomic.StoreUint64(h.recentResTime, 0)
	h.trialRequestState.Store(int32(noTrialRequest))
}

// ExpireRecentResponseTime lets one Pick claim a Trial request whose sample
// replaces the Score; while one is due or in flight it changes nothing.
func (h *ProxyClient) ExpireRecentResponseTime() {
	h.moveTrialRequest(noTrialRequest, trialRequestDue)
}

// ClaimTrialRequest reports true to one caller per expiry.
func (h *ProxyClient) ClaimTrialRequest() bool {
	return h.moveTrialRequest(trialRequestDue, trialRequestClaimed)
}

// handBackTrialRequest lets the next Pick claim a Trial request that an
// OnRequest Middleware answered, since the Backend never measured it.
func (h *ProxyClient) handBackTrialRequest() {
	h.moveTrialRequest(trialRequestClaimed, trialRequestDue)
}

// consumeScoreExpiry reports, once per expiry, that this sample replaces the
// Score.
func (h *ProxyClient) consumeScoreExpiry() bool {
	return h.moveTrialRequest(trialRequestClaimed, noTrialRequest) || h.moveTrialRequest(trialRequestDue, noTrialRequest)
}

// moveTrialRequest loads before it swaps: Pick asks every candidate and every
// sample asks too, and a failed CompareAndSwap still writes the cache line.
func (h *ProxyClient) moveTrialRequest(from, to trialRequestState) bool {
	return h.trialRequestState.Load() == int32(from) && h.trialRequestState.CompareAndSwap(int32(from), int32(to))
}

func (h *ProxyClient) Close() error {
	h.proxy.CloseIdleConnections()
	return nil
}

// newBackendDialer mirrors fasthttp's default dialer except that
// server.dns_cache_duration bounds how long a resolved Backend IP is reused.
func newBackendDialer(dnsCacheDuration time.Duration) *fasthttp.TCPDialer {
	return &fasthttp.TCPDialer{
		Concurrency:      1000,
		DNSCacheDuration: dnsCacheDuration,
	}
}

func layerBackendDial(dial fasthttp.DialFunc, streaming bool) fasthttp.DialFunc {
	dial = markConnectionFailures(dial)
	if streaming {
		dial = dialBackendConn(dial)
	}
	return dial
}

func NewProxyClient(backend *config.Backend, customHeaders map[string]string, middlewareExecutor *middlewarePkg.Executor) IProxyClient {
	if backend == nil {
		return nil
	}

	proxyClient := &fasthttp.HostClient{
		Addr:                      backend.Url,
		MaxConns:                  backend.MaxConnection,
		MaxConnDuration:           backend.MaxConnDuration,
		MaxIdleConnDuration:       backend.MaxIdleConnDuration,
		MaxIdemponentCallAttempts: backend.MaxIdemponentCallAttempts,
		MaxConnWaitTimeout:        backend.MaxConnWaitTimeout,
		NoDefaultUserAgentHeader:  true,
		// Without a pinned dialer, fasthttp uses proxy_timeout as the
		// per-dial bound, hanging on unreachable Backends instead of
		// failing 502 within DefaultDialTimeout (3s).
		Dial: layerBackendDial(newBackendDialer(backend.DNSCacheDuration).Dial, backend.Streaming),
	}

	return &ProxyClient{
		proxy:                proxyClient,
		Addr:                 backend.Url,
		addrB:                helper.S2B(backend.Url),
		totalRequestCount:    new(uint64),
		totalResTime:         new(uint64),
		measuredRequestCount: new(uint64),
		recentResTime:        new(uint64),
		customHeaders:        customHeaders,
		middlewareExecutor:   middlewareExecutor,
		proxyTimeout:         backend.ProxyTimeout,
		streaming:            backend.Streaming,
		streamIdleTimeout:    backend.StreamIdleTimeout,
	}
}
