package proxy

import (
	"bytes"
	"slices"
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
	// retry is the Attempt's place among its client request's Retries, allocated on the failure path only: the
	// first Attempt shares the Middleware context's allocation, which one pointer keeps in its size class.
	retry *retryLink
}

type retryLink struct {
	// failedAttempt is the Attempt this one Retries, nil for the first: the chain lists the failed Attempts in order.
	failedAttempt *Attempt
	// deadline is a Retry's share of the client request's proxy_timeout budget; zero for the first Attempt, which
	// gets its Backend's whole proxy_timeout from when it is forwarded, as when nothing is Retried.
	deadline time.Time
	// retryBudgetSpent marks a failed Attempt whose Retry found nothing left of the budget: the client gets 504.
	retryBudgetSpent bool
}

// AttemptOutcome is how an Attempt ended; the zero value is a response from the Backend.
type AttemptOutcome struct {
	err           error
	failureReason types.BackendFailureReason
	// stream is a Streamed response's body, handed to the client once OnResponse has run.
	stream *streamedBody
}

func prepareAttempt(backend IProxyClient, request *fasthttp.Request, response *fasthttp.Response, startedAt time.Time) Attempt {
	return Attempt{
		backend:               backend,
		requestSequenceNumber: backend.PrepareAttempt(request),
		request:               request,
		response:              response,
		startedAt:             startedAt,
	}
}

// Forward sends the Attempt's request to its Backend.
func (a *Attempt) Forward() {
	var deadline time.Time
	if a.retry != nil {
		deadline = a.retry.deadline
	}
	a.outcome = a.backend.ForwardAttempt(a.request, a.response, a.startedAt, deadline)
}

// RetryAt prepares a Retry of the failed Attempt at backend within the client request's proxyTimeout budget (zero:
// none); nil means the budget is spent and the client request ends in a 504 (ADR 0011).
func (a *Attempt) RetryAt(backend IProxyClient, proxyTimeout time.Duration) *Attempt {
	var deadline time.Time
	if proxyTimeout > 0 {
		deadline = a.clientRequestStartedAt().Add(proxyTimeout)
		if !time.Now().Before(deadline) {
			if a.retry == nil {
				a.retry = &retryLink{}
			}
			a.retry.retryBudgetSpent = true
			return nil
		}
	}

	// A Host other than the failed Backend's address is a Middleware's own, which the Retry keeps.
	var hostSetByMiddleware []byte
	keepsHost := !bytes.Equal(a.request.Host(), helper.S2B(a.backend.Address()))
	if keepsHost {
		hostSetByMiddleware = slices.Clone(a.request.Host())
	}
	retry := prepareAttempt(backend, a.request, a.response, time.Now())
	if keepsHost {
		a.request.SetHostBytes(hostSetByMiddleware)
	}
	retry.retry = &retryLink{failedAttempt: a, deadline: deadline}
	return &retry
}

// The first Attempt starts with its client request.
func (a *Attempt) clientRequestStartedAt() time.Time {
	first := a
	for first.retry != nil && first.retry.failedAttempt != nil {
		first = first.retry.failedAttempt
	}
	return first.startedAt
}

// earlierFailedAttempts lists the Attempts a Retried, in Attempt order: each ended in a Connection failure.
func (a *Attempt) earlierFailedAttempts() []*Attempt {
	var failedAttempts []*Attempt
	for attempt := a; attempt.retry != nil && attempt.retry.failedAttempt != nil; attempt = attempt.retry.failedAttempt {
		failedAttempts = append(failedAttempts, attempt.retry.failedAttempt)
	}
	slices.Reverse(failedAttempts)
	return failedAttempts
}

// clientRequestFailure is why, and with what error, the client request ends when a, a failed Attempt, is its last.
func (a *Attempt) clientRequestFailure() (types.BackendFailureReason, error) {
	if a.retry != nil && a.retry.retryBudgetSpent {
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

// ForwardAttempt scores the Backend before OnResponse runs: the Score is the Backend's, whatever a Middleware does
// with its response afterwards.
func (h *ProxyClient) ForwardAttempt(req *fasthttp.Request, res *fasthttp.Response, attemptStartedAt, deadline time.Time) AttemptOutcome {
	var outcome AttemptOutcome
	if h.streaming {
		outcome.stream, outcome.err = h.forwardAllowingStream(req, res, attemptStartedAt, deadline)
	} else {
		outcome.err = h.doBeforeDeadlineOrWithinProxyTimeout(deadline, req, res)
		h.recordOutcome(outcome.err, time.Since(attemptStartedAt))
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
