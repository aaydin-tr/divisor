package proxy

import (
	"errors"
	"net"
	"sync/atomic"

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

// classifyBackendFailure is the one test of why an Attempt failed: its ProxyTimeoutExpired is what makes divisor
// answer 504, and its ConnectionFailure is the Retry's condition.
func classifyBackendFailure(attemptErr error) types.BackendFailureReason {
	var connectionFailed *connectionFailureError
	switch {
	case errors.Is(attemptErr, fasthttp.ErrTimeout), isBackendReadDeadline(attemptErr):
		return types.ProxyTimeoutExpired
	case errors.As(attemptErr, &connectionFailed):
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

// connectionFailureError marks every error of the pinned dialer: no connection to the Backend exists yet.
type connectionFailureError struct {
	dialErr error
}

func (e *connectionFailureError) Error() string { return e.dialErr.Error() }

func (e *connectionFailureError) Unwrap() error { return e.dialErr }

func markConnectionFailures(dial fasthttp.DialFunc) fasthttp.DialFunc {
	return func(addr string) (net.Conn, error) {
		conn, err := dial(addr)
		if err != nil {
			return nil, &connectionFailureError{dialErr: err}
		}
		return conn, nil
	}
}
