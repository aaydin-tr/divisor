package proxy

import (
	"bytes"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/middleware"
	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/aaydin-tr/divisor/pkg/logger"
	middlewarePkg "github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/aaydin-tr/divisor/pkg/trustedproxy"
	"github.com/google/uuid"
	"github.com/valyala/fasthttp"
)

// ClientRequestHandler serves the part of a client request that belongs to no single Backend: its once-only
// preparation, the Middleware hooks, the answer and the Access log line. Attempts do the rest.
type ClientRequestHandler struct {
	preparation          ClientRequestPreparation
	forwardedProto       []byte
	customHeadersSetHost bool
	middlewareExecutor   *middlewarePkg.Executor
}

// ClientRequestPreparation is what a client request's once-only preparation takes from the config.
type ClientRequestPreparation struct {
	CustomHeaders map[string]string
	// SendBackendAddressAsHost is server.host_header: backend; otherwise the Backend receives the client's Host.
	SendBackendAddressAsHost bool
	// ServesTLS is divisor started with a certificate: X-Forwarded-Proto is https, else http, whatever the connection.
	ServesTLS bool
	// TrustedProxies is server.trusted_proxies: a request from one keeps the Forwarding headers it carries.
	TrustedProxies trustedproxy.List
}

func NewClientRequestHandler(preparation ClientRequestPreparation, middlewareExecutor *middlewarePkg.Executor) *ClientRequestHandler {
	forwardedProto := httpB
	if preparation.ServesTLS {
		forwardedProto = httpsB
	}
	return &ClientRequestHandler{
		preparation:          preparation,
		forwardedProto:       forwardedProto,
		customHeadersSetHost: customHeadersSetHost(preparation.CustomHeaders),
		middlewareExecutor:   middlewareExecutor,
	}
}

func customHeadersSetHost(customHeaders map[string]string) bool {
	for headerName := range customHeaders {
		if strings.EqualFold(headerName, fasthttp.HeaderHost) {
			return true
		}
	}
	return false
}

// ForwardAttempts forwards a client request's prepared first Attempt, and any it runs after it, and returns the last.
type ForwardAttempts func(firstAttempt *Attempt) (lastAttempt *Attempt)

// clientRequestState holds the first Attempt beside the Middleware context, which escapes anyway: one allocation.
type clientRequestState struct {
	middlewareContext middleware.Context
	firstAttempt      Attempt
}

// Serve answers ctx, starting with an Attempt at firstBackend; it returns the error the request ended with.
func (c *ClientRequestHandler) Serve(ctx *fasthttp.RequestCtx, firstBackend IProxyClient, forwardAttempts ForwardAttempts) error {
	startedAt := time.Now()
	req := &ctx.Request
	res := &ctx.Response
	peer := ctx.RemoteIP()
	clientIP := helper.S2B(peer.String())
	state := &clientRequestState{middlewareContext: middleware.Context{RequestCtx: ctx}}

	shortCircuited := false
	var accessLog *logger.AccessLogEntry
	if logger.AccessLogEnabled() {
		// Copied out of ctx now: a Middleware may rewrite them, and a Streamed
		// response's line may be written after fasthttp has reused ctx.
		accessLog = &logger.AccessLogEntry{
			ClientIP: helper.B2S(clientIP),
			Method:   string(ctx.Method()),
			Path:     string(ctx.URI().PathOriginal()),
		}
	}

	c.prepareClientRequest(req, clientIP, c.isTrustedProxy(peer))
	// OnRequest runs on a prepared Attempt: under host_header: backend, it sees that Backend as Host.
	state.firstAttempt = prepareAttempt(firstBackend, req, res)
	lastAttempt := &state.firstAttempt
	var failedAttempts []*Attempt
	// The client request is answered here, a Streamed response at its headers: counted under the last Attempt's
	// Backend, observed, and its Access log entry completed.
	defer func() {
		lastAttempt.backend.RecordAnsweredRequest(res.StatusCode(), time.Since(startedAt))
		if accessLog != nil {
			accessLog.Backend = lastAttempt.backend.Address()
			accessLog.BackendEntry = lastAttempt.backend.ResolvedEntry()
			accessLog.RequestSequence = lastAttempt.requestSequenceNumber
			accessLog.FailedBackends = backendAddresses(failedAttempts)
			completeAccessLogEntry(accessLog, res, shortCircuited, startedAt)
		}
	}()

	if c.middlewareExecutor != nil {
		if err := c.runOnRequest(&state.middlewareContext, req); err != nil {
			state.firstAttempt.backend.HandBackTrialRequest()
			removeResponseHopHeaders(res)
			if isShortCircuit(err) {
				shortCircuited = true
				return nil
			}
			middlewareError(res, err)
			return err
		}
	}

	lastAttempt = forwardAttempts(lastAttempt)
	failedAttempts = lastAttempt.earlierFailedAttempts()
	for _, failedAttempt := range failedAttempts {
		logAttemptFailure(failedAttempt.failureError())
	}
	serverErr, stream := lastAttempt.outcome.err, lastAttempt.outcome.stream
	var failureReason types.BackendFailureReason
	if serverErr != nil {
		logAttemptFailure(lastAttempt.failureError())
		failureReason, serverErr = lastAttempt.clientRequestFailure()
	}

	if c.middlewareExecutor != nil {
		if err := c.middlewareExecutor.RunOnResponse(&state.middlewareContext, serverErr); err != nil {
			if stream != nil {
				stream.endWith(streamEndReplacedByMiddleware, err) //nolint:errcheck
			}
			removeResponseHopHeaders(res)
			if isShortCircuit(err) {
				shortCircuited = true
				return serverErr
			}
			middlewareError(res, err)
			return err
		}
	}

	removeResponseHopHeaders(res)
	if serverErr != nil {
		serverError(res, failureReason)
	}
	if stream != nil {
		stream.forwardTo(res)
	}
	return serverErr
}

// The snapshot of the URI's host stays on the stack up to this length; a longer host allocates.
const hostSnapshotStackBytes = 64

func (c *ClientRequestHandler) runOnRequest(middlewareContext *middleware.Context, req *fasthttp.Request) error {
	// Under host_header: backend, Host is the Attempt's Backend address and OnRequest keeps 1.x's contract, unless a
	// custom header sets Host.
	if hostIsPerAttempt(req) && c.preparation.SendBackendAddressAsHost {
		return c.middlewareExecutor.RunOnRequest(middlewareContext)
	}
	var hostBuffer [hostSnapshotStackBytes]byte
	uriHostBeforeOnRequest := append(hostBuffer[:0], req.URI().Host()...)
	err := c.middlewareExecutor.RunOnRequest(middlewareContext)
	sendTheHostOnRequestSet(req, uriHostBeforeOnRequest)
	return err
}

// sendTheHostOnRequestSet makes the Host a Middleware set the one fasthttp writes, whichever setter it used:
// Request.SetHost sets the URI's host, Header.SetHost the Host header (fasthttp_host_test.go).
func sendTheHostOnRequestSet(req *fasthttp.Request, uriHostBeforeOnRequest []byte) {
	if uriHost := req.URI().Host(); !bytes.Equal(uriHost, uriHostBeforeOnRequest) {
		req.Header.SetHostBytes(uriHost)
	}
	req.UseHostHeader = len(req.Header.Host()) > 0
}

func backendAddresses(attempts []*Attempt) []string {
	if len(attempts) == 0 {
		return nil
	}
	addresses := make([]string, len(attempts))
	for i, attempt := range attempts {
		addresses[i] = attempt.backend.Address()
	}
	return addresses
}

// prepareClientRequest is the preparation a client request gets once, whatever its Attempts.
func (c *ClientRequestHandler) prepareClientRequest(req *fasthttp.Request, clientIP []byte, peerIsTrustedProxy bool) {
	// Nominated headers go first: a client nominating Host or X-Forwarded-For
	// only deletes its own values, and divisor's are set after.
	delConnectionNominated(&req.Header)
	trailerKeys := copyTrailerKeys(req.Header.PeekTrailerKeys())
	for _, h := range hopHeaders {
		req.Header.DelBytes(h)
	}
	reannounceTrailers(req, trailerKeys)

	// A request without a Host gets its Backend address under both host_header values (ADR 0013), unless a custom
	// header sets Host.
	req.UseHostHeader = c.customHeadersSetHost || (!c.preparation.SendBackendAddressAsHost && len(req.Header.Host()) > 0)
	req.URI().SetSchemeBytes(httpB)
	moveURICredentialsToAuthorization(req)
	// Otherwise fasthttp writes application/octet-stream for a request the
	// client sent without a Content-Type.
	req.Header.SetNoDefaultContentType(true)
	appendForwardedFor(req, clientIP)
	c.setForwardingHeaders(req, peerIsTrustedProxy)
	c.setClientRequestCustomHeaders(req, clientIP)
}

// isTrustedProxy decides trust by the TCP peer alone, never by a header.
func (c *ClientRequestHandler) isTrustedProxy(peer net.IP) bool {
	if c.preparation.TrustedProxies.IsEmpty() {
		return false
	}
	peerAddress, _ := netip.AddrFromSlice(peer)
	return c.preparation.TrustedProxies.Contains(peerAddress)
}

// setForwardingHeaders first deletes every Forwarding header a peer that is not a Trusted proxy sent. It then sets
// X-Forwarded-Proto, and X-Forwarded-Host when the request has a Host, each unless a Trusted proxy sent it with a value.
func (c *ClientRequestHandler) setForwardingHeaders(req *fasthttp.Request, peerIsTrustedProxy bool) {
	if !peerIsTrustedProxy {
		deleteForwardingHeaders(&req.Header)
	}
	setUnlessATrustedProxySentIt(&req.Header, xForwardedProto, c.forwardedProto, peerIsTrustedProxy)
	if clientHost := req.Header.Host(); len(clientHost) > 0 {
		setUnlessATrustedProxySentIt(&req.Header, xForwardedHost, clientHost, peerIsTrustedProxy)
	}
}

func setUnlessATrustedProxySentIt(header *fasthttp.RequestHeader, headerName, divisorsValue []byte, peerIsTrustedProxy bool) {
	if !peerIsTrustedProxy || !sentWithAValue(header, headerName) {
		header.SetBytesKV(headerName, divisorsValue)
	}
}

// deleteForwardingHeaders deletes the first Forwarding header it finds, as often as it counted them, so it allocates
// nothing; DelBytes copies the name before it removes the line.
func deleteForwardingHeaders(header *fasthttp.RequestHeader) {
	for deletionsLeft := forwardingHeaderCount(header); deletionsLeft > 0; deletionsLeft-- {
		forwardingHeader := firstForwardingHeader(header)
		if forwardingHeader == nil {
			return
		}
		header.DelBytes(forwardingHeader)
	}
}

func forwardingHeaderCount(header *fasthttp.RequestHeader) int {
	count := 0
	for headerName := range header.All() {
		if isAForwardingHeader(headerName) {
			count++
		}
	}
	return count
}

func firstForwardingHeader(header *fasthttp.RequestHeader) []byte {
	for headerName := range header.All() {
		if isAForwardingHeader(headerName) {
			return headerName
		}
	}
	return nil
}

// isAForwardingHeader reads '_' as '-': a CGI-style Backend reads X_Forwarded_Proto as X-Forwarded-Proto. So an
// underscore spelling of X-Forwarded-For counts too, or it could stand in for divisor's chain.
func isAForwardingHeader(headerName []byte) bool {
	if len(headerName) > len(xForwardedNamePrefix) &&
		equalFoldReadingUnderscoreAsHyphen(headerName[:len(xForwardedNamePrefix)], xForwardedNamePrefix) {
		return !bytes.EqualFold(headerName, XForwardedFor)
	}
	for _, forwardingHeader := range forwardingHeadersNotNamedXForwarded {
		if equalFoldReadingUnderscoreAsHyphen(headerName, forwardingHeader) {
			return true
		}
	}
	return false
}

func equalFoldReadingUnderscoreAsHyphen(headerName, canonicalName []byte) bool {
	if len(headerName) != len(canonicalName) {
		return false
	}
	for i, nameByte := range headerName {
		if nameByte == '_' {
			nameByte = '-'
		}
		if asciiLower(nameByte) != asciiLower(canonicalName[i]) {
			return false
		}
	}
	return true
}

func asciiLower(character byte) byte {
	if 'A' <= character && character <= 'Z' {
		return character + 'a' - 'A'
	}
	return character
}

func sentWithAValue(header *fasthttp.RequestHeader, headerName []byte) bool {
	for _, value := range header.PeekAll(helper.B2S(headerName)) {
		if len(value) > 0 {
			return true
		}
	}
	return false
}

// setClientRequestCustomHeaders sets every custom header but $incremental, which each Attempt sets.
func (c *ClientRequestHandler) setClientRequestCustomHeaders(req *fasthttp.Request, clientIP []byte) {
	for headerName, headerValue := range c.preparation.CustomHeaders {
		switch headerValue {
		case "$remote_addr":
			req.Header.SetBytesV(headerName, clientIP)
		case "$time":
			req.Header.Set(headerName, time.Now().UTC().Format(timeHeaderLayout))
		case "$uuid":
			req.Header.Set(headerName, uuid.New().String())
		}
	}
}
