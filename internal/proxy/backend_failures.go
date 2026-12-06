package proxy

import (
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/valyala/fasthttp"
)

// backendFailureCounts counts failed Attempts with one atomic add on the failure path: no lock, no map.
type backendFailureCounts struct {
	byReason [types.BackendFailureReasonCount]atomic.Uint64
}

func (c *backendFailureCounts) count(reason types.BackendFailureReason) {
	c.byReason[reason].Add(1)
}

func (c *backendFailureCounts) counts() types.BackendFailureCounts {
	var counts types.BackendFailureCounts
	for reason := range c.byReason {
		counts[reason] = c.byReason[reason].Load()
	}
	return counts
}

// classifyBackendFailure is the one test of why an Attempt failed: ProxyTimeoutExpired makes divisor answer 504, and
// ConnectionFailure, the Retry's condition, is never met once the Attempt reached a connection (ADR 0011).
func classifyBackendFailure(attemptErr error, attemptReachedAConnection bool) types.BackendFailureReason {
	switch {
	case errors.Is(attemptErr, fasthttp.ErrTimeout), isBackendReadDeadline(attemptErr), isDialCutShortByRequestTimeLeft(attemptErr):
		return types.ProxyTimeoutExpired
	case isFailedDial(attemptErr) && !attemptReachedAConnection:
		return types.ConnectionFailure
	case errors.Is(attemptErr, fasthttp.ErrNoFreeConns):
		return types.NoFreeConnection
	default:
		return types.OtherBackendFailure
	}
}

// isBackendReadDeadline reports a read deadline expiring mid-body, which fasthttp does not map to ErrTimeout as it
// does on the headers. A connect or DNS lookup timing out is not one.
func isBackendReadDeadline(err error) bool {
	var backendReadError *net.OpError
	return errors.As(err, &backendReadError) && backendReadError.Op == "read" && backendReadError.Timeout()
}

// errors.AsType keeps the failure path at its allocations: errors.As's target escapes.
func isDialCutShortByRequestTimeLeft(err error) bool {
	_, cutShort := errors.AsType[*dialCutShortByRequestTimeLeftError](err)
	return cutShort
}

func isFailedDial(err error) bool {
	_, dialFailed := errors.AsType[*connectionFailureError](err)
	return dialFailed
}

// mayLeaveDeadPooledConnections reports an Attempt that found its Backend gone: a dial that failed, or a connection
// the Backend closed or reset, so its idle pooled connections may be dead too (ADR 0011).
func mayLeaveDeadPooledConnections(attemptErr error, failureReason types.BackendFailureReason) bool {
	switch failureReason {
	case types.ConnectionFailure:
		return true
	case types.OtherBackendFailure:
		return isFailedDial(attemptErr) || errors.Is(attemptErr, fasthttp.ErrConnectionClosed) || isConnectionReset(attemptErr)
	default:
		return false
	}
}

// connectionFailureError marks an error of the pinned dialer: no connection to the Backend exists yet.
type connectionFailureError struct {
	dialErr error
}

func (e *connectionFailureError) Error() string { return e.dialErr.Error() }

func (e *connectionFailureError) Unwrap() error { return e.dialErr }

// dialCutShortByRequestTimeLeftError marks a dial that failed once the request's time left, which bounded it, ran
// out: proxy_timeout is spent, so the Attempt ends as a timeout, not a Connection failure.
type dialCutShortByRequestTimeLeftError struct {
	dialErr error
}

func (e *dialCutShortByRequestTimeLeftError) Error() string { return e.dialErr.Error() }

func (e *dialCutShortByRequestTimeLeftError) Unwrap() error { return e.dialErr }

// boundDialByRequestTimeLeft ends each dial at DefaultDialTimeout or the request's time left, whichever is first, and
// marks why it failed. fasthttp passes 0 for a request with no timeout or one waiting on a free connection (own timer).
func boundDialByRequestTimeLeft(dialTCP fasthttp.DialFuncWithTimeout) fasthttp.DialFuncWithTimeout {
	return func(addr string, requestTimeLeft time.Duration) (net.Conn, error) {
		dialTimeout := fasthttp.DefaultDialTimeout
		requestTimeLeftBoundsDial := requestTimeLeft > 0 && requestTimeLeft < dialTimeout
		if requestTimeLeftBoundsDial {
			dialTimeout = requestTimeLeft
		}
		dialStartedAt := time.Now()
		conn, err := dialTCP(addr, dialTimeout)
		if err == nil {
			return conn, nil
		}
		if requestTimeLeftBoundsDial && time.Since(dialStartedAt) >= dialTimeout {
			return nil, &dialCutShortByRequestTimeLeftError{dialErr: err}
		}
		if isLocalResourceExhaustion(err) {
			return nil, err
		}
		return nil, &connectionFailureError{dialErr: err}
	}
}

func isLocalResourceExhaustion(err error) bool {
	for _, errno := range localResourceExhaustionErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// requestReachedAConnectionKey marks a request whose Attempt reached a connection: fasthttp asks RetryIfErr about a
// Repeat only after a send that took one.
type requestReachedAConnectionKey struct{}

// repeatIdempotentRequestNotingItReachedAConnection is fasthttp's own Repeat rule (its isIdempotent, the timeout
// not reset), noting on the request that its Attempt reached a connection.
func repeatIdempotentRequestNotingItReachedAConnection(req *fasthttp.Request, _ int, _ error) (resetTimeout, repeat bool) {
	req.SetUserValue(requestReachedAConnectionKey{}, true)
	return false, req.Header.IsGet() || req.Header.IsHead() || req.Header.IsPut() || req.Header.IsQuery()
}

// takeReachedAConnectionNote reports, once, that a failed Attempt reached a connection.
func takeReachedAConnectionNote(req *fasthttp.Request) bool {
	if req.UserValue(requestReachedAConnectionKey{}) == nil {
		return false
	}
	req.RemoveUserValue(requestReachedAConnectionKey{})
	return true
}
