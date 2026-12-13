package proxy

import (
	"bytes"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/valyala/fasthttp"
)

// Attempt is one try of a client request at one Backend (CONTEXT.md). The serving path that owns the Balancer
// forwards it; the client request answers with its last Attempt.
type Attempt struct {
	backend               IProxyClient
	requestSequenceNumber uint64
	request               *fasthttp.Request
	response              *fasthttp.Response
	startedAt             time.Time
	outcome               AttemptOutcome
	// retryLink is the Attempt's place among its client request's Retries, allocated on the failure path only: the
	// first Attempt shares the Middleware context's allocation, which one pointer keeps in its size class.
	retryLink *retryLink
}

type retryLink struct {
	// failedAttempt is the Attempt this one Retries, nil for the first: the chain lists the failed Attempts in order.
	failedAttempt *Attempt
	// deadline is a Retry's share of the proxy_timeout budget, which starts when the first Attempt is forwarded; zero
	// for the first Attempt, which gets its Backend's whole proxy_timeout, as when nothing is Retried.
	deadline time.Time
	// retryBudgetSpent marks a failed Attempt whose Retry found nothing left of the budget: the client gets 504.
	retryBudgetSpent bool
}

// AttemptOutcome is how an Attempt ended; with a nil err, a response from the Backend. failureReason means something
// only beside an err: its zero value is ConnectionFailure.
type AttemptOutcome struct {
	err           error
	failureReason types.BackendFailureReason
	// stream is a Streamed response's body, handed to the client once OnResponse has run.
	stream *streamedBody
}

func prepareAttempt(backend IProxyClient, request *fasthttp.Request, response *fasthttp.Response) Attempt {
	return Attempt{
		backend:               backend,
		requestSequenceNumber: backend.PrepareAttempt(request),
		request:               request,
		response:              response,
	}
}

// Forward sends the Attempt's request to its Backend; the Attempt, its Score and the budget start here.
func (a *Attempt) Forward() {
	a.startedAt = time.Now()
	var deadline time.Time
	if a.retryLink != nil {
		deadline = a.retryLink.deadline
	}
	a.outcome = a.backend.ForwardAttempt(a.request, a.response, a.startedAt, deadline)
}

// RetryAt prepares a Retry of the failed Attempt at backend within the client request's proxyTimeout budget (zero:
// none); nil means the budget is spent and the client request ends in a 504 (ADR 0011).
func (a *Attempt) RetryAt(backend IProxyClient, proxyTimeout time.Duration) *Attempt {
	var deadline time.Time
	if proxyTimeout > 0 {
		deadline = a.firstAttemptForwardedAt().Add(proxyTimeout)
		if !time.Now().Before(deadline) {
			if a.retryLink == nil {
				a.retryLink = &retryLink{}
			}
			a.retryLink.retryBudgetSpent = true
			return nil
		}
	}

	return &Attempt{
		backend:               backend,
		requestSequenceNumber: backend.PrepareRetry(a.request, a.backend.HostPerAttempt(), a.requestSequenceNumber),
		request:               a.request,
		response:              a.response,
		retryLink:             &retryLink{failedAttempt: a, deadline: deadline},
	}
}

func (a *Attempt) firstAttemptForwardedAt() time.Time {
	first := a
	for first.retriedAttempt() != nil {
		first = first.retriedAttempt()
	}
	return first.startedAt
}

// retriedAttempt is the failed Attempt this one Retries, nil for the first.
func (a *Attempt) retriedAttempt() *Attempt {
	if a.retryLink == nil {
		return nil
	}
	return a.retryLink.failedAttempt
}

// earlierFailedAttempts lists the Attempts a Retried, in Attempt order: each ended in a Connection failure.
func (a *Attempt) earlierFailedAttempts() []*Attempt {
	var failedAttempts []*Attempt
	for failedAttempt := a.retriedAttempt(); failedAttempt != nil; failedAttempt = failedAttempt.retriedAttempt() {
		failedAttempts = append(failedAttempts, failedAttempt)
	}
	slices.Reverse(failedAttempts)
	return failedAttempts
}

// clientRequestFailure is why, and with what error, the client request ends when a, a failed Attempt, is its last.
func (a *Attempt) clientRequestFailure() (types.BackendFailureReason, error) {
	if a.retryLink != nil && a.retryLink.retryBudgetSpent {
		return types.ProxyTimeoutExpired, fasthttp.ErrTimeout
	}
	return a.outcome.failureReason, a.failureError()
}

// failureError is the error a failed Attempt ended with.
func (a *Attempt) failureError() error {
	if a.outcome.failureReason == types.ProxyTimeoutExpired {
		// OnResponse sees a mid-body read deadline as fasthttp reports one expiring on the headers.
		return fasthttp.ErrTimeout
	}
	return a.outcome.err
}

// EndedInConnectionFailure reports that no connection to the Backend could be opened, so no byte of the request
// reached it: the Retry's condition (ADR 0011).
func (a *Attempt) EndedInConnectionFailure() bool {
	// The zero failureReason is ConnectionFailure: only a failed Attempt has one.
	return a.outcome.err != nil && a.outcome.failureReason == types.ConnectionFailure
}

// hostIsPerAttempt: without UseHostHeader fasthttp writes the URI's host, which each Attempt sets to its Backend's Host.
func hostIsPerAttempt(req *fasthttp.Request) bool {
	return !req.UseHostHeader
}

func (h *ProxyClient) PrepareAttempt(req *fasthttp.Request) uint64 {
	requestSequenceNumber := atomic.AddUint64(h.totalRequestCount, 1)
	if hostIsPerAttempt(req) {
		req.SetHost(h.hostPerAttempt)
	}
	for _, header := range h.incrementalHeaders {
		req.Header.Set(header, strconv.FormatUint(requestSequenceNumber, 10))
	}
	return requestSequenceNumber
}

func (h *ProxyClient) PrepareRetry(req *fasthttp.Request, failedBackendHostPerAttempt string, failedRequestSequenceNumber uint64) uint64 {
	requestSequenceNumber := atomic.AddUint64(h.totalRequestCount, 1)
	if hostIsPerAttempt(req) && bytes.Equal(req.Host(), helper.S2B(failedBackendHostPerAttempt)) {
		req.SetHost(h.hostPerAttempt)
	}
	failedRequestSequence := strconv.FormatUint(failedRequestSequenceNumber, 10)
	for _, header := range h.incrementalHeaders {
		if bytes.Equal(req.Header.Peek(header), helper.S2B(failedRequestSequence)) {
			req.Header.Set(header, strconv.FormatUint(requestSequenceNumber, 10))
		}
	}
	return requestSequenceNumber
}

// ForwardAttempt scores the Backend before OnResponse runs: the Score is the Backend's, whatever a Middleware does
// with its response afterwards.
func (h *ProxyClient) ForwardAttempt(req *fasthttp.Request, res *fasthttp.Response, attemptStartedAt, deadline time.Time) AttemptOutcome {
	var outcome AttemptOutcome
	switch handshake := webSocketHandshakeOf(req); {
	case handshake != nil:
		outcome.err = h.forwardWebSocketHandshake(handshake, req, res, attemptStartedAt, deadline)
	case h.streaming:
		outcome.stream, outcome.err = h.forwardAllowingStream(req, res, attemptStartedAt, deadline)
	default:
		outcome.err = h.forwardWholeResponse(req, res, attemptStartedAt, deadline)
	}
	if outcome.err != nil {
		outcome.failureReason = classifyBackendFailure(outcome.err, takeReachedAConnectionNote(req))
		h.failedAttemptCounts.count(outcome.failureReason)
		if mayLeaveDeadPooledConnections(outcome.err, outcome.failureReason) {
			// Connections in use are left alone: requests in flight on them are never cut (ADR 0011).
			h.proxy.CloseIdleConnections()
		}
		// fasthttp resets res only before an attempt: a failed one leaves the Backend's status and headers.
		res.Reset()
	}
	return outcome
}

func (h *ProxyClient) forwardWholeResponse(req *fasthttp.Request, res *fasthttp.Response, attemptStartedAt, deadline time.Time) error {
	err := h.doBeforeDeadlineOrWithinProxyTimeout(deadline, req, res)
	h.recordOutcome(err, time.Since(attemptStartedAt))
	return err
}
