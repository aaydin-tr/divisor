package proxy

import (
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/middleware"
	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/aaydin-tr/divisor/pkg/logger"
	middlewarePkg "github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/google/uuid"
	"github.com/valyala/fasthttp"
)

// ClientRequestHandler serves the part of a client request that belongs to no single Backend: its once-only
// preparation, the Middleware hooks, the answer and the Access log line. Attempts do the rest.
type ClientRequestHandler struct {
	customHeaders      map[string]string
	middlewareExecutor *middlewarePkg.Executor
}

func NewClientRequestHandler(customHeaders map[string]string, middlewareExecutor *middlewarePkg.Executor) *ClientRequestHandler {
	return &ClientRequestHandler{customHeaders: customHeaders, middlewareExecutor: middlewareExecutor}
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
	clientIP := helper.S2B(ctx.RemoteIP().String())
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

	c.prepareClientRequest(req, clientIP)
	// OnRequest runs on a prepared Attempt, so it sees that Backend as Host.
	state.firstAttempt = prepareAttempt(firstBackend, req, res, startedAt)
	lastAttempt := &state.firstAttempt
	var failedAttempts []*Attempt
	// The client request is answered here, a Streamed response at its headers: counted under the last Attempt's
	// Backend, observed, and its Access log entry completed.
	defer func() {
		lastAttempt.backend.RecordAnsweredRequest(res.StatusCode(), time.Since(startedAt))
		if accessLog != nil {
			accessLog.Backend = lastAttempt.backend.Address()
			accessLog.RequestSequence = lastAttempt.requestSequenceNumber
			accessLog.FailedBackends = backendAddresses(failedAttempts)
			completeAccessLogEntry(accessLog, res, shortCircuited, startedAt)
		}
	}()

	if c.middlewareExecutor != nil {
		if err := c.middlewareExecutor.RunOnRequest(&state.middlewareContext); err != nil {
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
func (c *ClientRequestHandler) prepareClientRequest(req *fasthttp.Request, clientIP []byte) {
	// Nominated headers go first: a client nominating Host or X-Forwarded-For
	// only deletes its own values, and divisor's are set after.
	delConnectionNominated(&req.Header)
	trailerKeys := copyTrailerKeys(req.Header.PeekTrailerKeys())
	for _, h := range hopHeaders {
		req.Header.DelBytes(h)
	}
	reannounceTrailers(req, trailerKeys)

	req.URI().SetSchemeBytes(httpB)
	moveURICredentialsToAuthorization(req)
	// Otherwise fasthttp writes application/octet-stream for a request the
	// client sent without a Content-Type.
	req.Header.SetNoDefaultContentType(true)
	appendForwardedFor(req, clientIP)
	c.setClientRequestCustomHeaders(req, clientIP)
}

// setClientRequestCustomHeaders sets every custom header but $incremental, which each Attempt sets.
func (c *ClientRequestHandler) setClientRequestCustomHeaders(req *fasthttp.Request, clientIP []byte) {
	for headerName, headerValue := range c.customHeaders {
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
