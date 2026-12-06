package proxy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func refusedAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := ln.Addr().String()
	require.NoError(t, ln.Close())
	return address
}

func failingDial(dialErr error) fasthttp.DialFuncWithTimeout {
	return func(string, time.Duration) (net.Conn, error) { return nil, dialErr }
}

func dialTimingOut(addr string, _ time.Duration) (net.Conn, error) {
	return (&fasthttp.TCPDialer{DisableDNSResolution: true}).DialTimeout(addr, -time.Second)
}

// blackHoledDial dials an address that drops every packet: like fasthttp's TCPDialer, it gives up when its timeout
// runs out.
func blackHoledDial(_ string, timeout time.Duration) (net.Conn, error) {
	time.Sleep(timeout)
	return nil, fasthttp.ErrDialTimeout
}

func TestADialIsBoundedByWhatIsLeftOfTheRequestOrItsOwnTimeout(t *testing.T) {
	dialTimeoutByRequestTimeLeft := map[string]struct{ requestTimeLeft, dialTimeout time.Duration }{
		"a request with no timeout":       {0, fasthttp.DefaultDialTimeout},
		"a request with more time left":   {10 * time.Second, fasthttp.DefaultDialTimeout},
		"a request with less time left":   {200 * time.Millisecond, 200 * time.Millisecond},
		"a request with exactly its time": {fasthttp.DefaultDialTimeout, fasthttp.DefaultDialTimeout},
	}
	for name, test := range dialTimeoutByRequestTimeLeft {
		t.Run(name, func(t *testing.T) {
			var dialTimeout time.Duration
			recordingDialTimeout := func(_ string, timeout time.Duration) (net.Conn, error) {
				dialTimeout = timeout
				return nil, fasthttp.ErrDialTimeout
			}
			_, _ = boundDialByRequestTimeLeft(recordingDialTimeout)("backend.internal:80", test.requestTimeLeft)
			assert.Equal(t, test.dialTimeout, dialTimeout)
		})
	}
}

func TestClassifyBackendFailure(t *testing.T) {
	_, refusedByThePinnedDialer := boundDialByRequestTimeLeft(newBackendDialer(0).DialTimeout)(refusedAddress(t), 0)
	require.Error(t, refusedByThePinnedDialer)
	_, dialTimeout := boundDialByRequestTimeLeft(dialTimingOut)("127.0.0.1:1", 0)
	require.ErrorIs(t, dialTimeout, fasthttp.ErrDialTimeout)
	_, dialCutShortByRequestTimeLeft := boundDialByRequestTimeLeft(blackHoledDial)("192.0.2.1:80", 20*time.Millisecond)
	_, refusedWithinTheRequestTimeLeft := boundDialByRequestTimeLeft(newBackendDialer(0).DialTimeout)(refusedAddress(t), time.Second)
	_, dnsTimeout := boundDialByRequestTimeLeft(failingDial(&net.DNSError{Err: "i/o timeout", Name: "backend.internal", IsTimeout: true}))("backend.internal:80", 0)

	reasonByAttemptError := map[string]struct {
		attemptErr                error
		attemptReachedAConnection bool
		reason                    types.BackendFailureReason
	}{
		"the pinned dialer's refused dial":                        {refusedByThePinnedDialer, false, types.ConnectionFailure},
		"a refused Repeat after a send that reached a connection": {refusedByThePinnedDialer, true, types.OtherBackendFailure},
		"a dial that timed out":                                   {dialTimeout, false, types.ConnectionFailure},
		"a dial the request's time left cut short":                {dialCutShortByRequestTimeLeft, false, types.ProxyTimeoutExpired},
		"a Repeat's dial the request's time left cut short":       {dialCutShortByRequestTimeLeft, true, types.ProxyTimeoutExpired},
		"a dial refused within the request's time":                {refusedWithinTheRequestTimeLeft, false, types.ConnectionFailure},
		"a DNS timeout from the dial":                             {dnsTimeout, false, types.ConnectionFailure},
		"a dial error the pinned dialer did not mark":             {&net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, false, types.OtherBackendFailure},
		"fasthttp's timeout":                                      {fasthttp.ErrTimeout, false, types.ProxyTimeoutExpired},
		"a mid-body read deadline":                                {&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, false, types.ProxyTimeoutExpired},
		"no free connection":                                      {fasthttp.ErrNoFreeConns, false, types.NoFreeConnection},
		"a closed connection":                                     {fasthttp.ErrConnectionClosed, true, types.OtherBackendFailure},
		"a reset connection":                                      {&net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, true, types.OtherBackendFailure},
		"an arbitrary error":                                      {io.ErrUnexpectedEOF, false, types.OtherBackendFailure},
	}
	for name, test := range reasonByAttemptError {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.reason, classifyBackendFailure(test.attemptErr, test.attemptReachedAConnection))
		})
	}
}

func TestADialThatTimesOutCountsAConnectFailureAndTheClientGets502(t *testing.T) {
	onBothStreamingValues(t, func(t *testing.T, streaming bool) {
		onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
			proxyClient := newProxyClientTimingOutOn("127.0.0.1:1", streaming)
			proxyClient.proxy.DialTimeout = layerBackendDial(dialTimingOut, streaming)
			proxyFrontend := startFrontend(t, proxyClient)

			res, err := within(t, waitLimit, func() (*http.Response, error) { return proxyFrontend.client.Get(proxyFrontend.url) })
			require.NoError(t, err)
			_ = res.Body.Close()

			assert.Equal(t, http.StatusBadGateway, res.StatusCode)
			assert.Equal(t, types.BackendFailureCounts{types.ConnectionFailure: 1}, proxyClient.Metrics().Failures)
		})
	})
}

func TestADialFailingOnDivisorsOwnExhaustedResourcesIsNeitherRetriedNorClosesIdleConnections(t *testing.T) {
	require.NotEmpty(t, localResourceExhaustionErrnos)
	for _, errno := range localResourceExhaustionErrnos {
		t.Run(errno.Error(), func(t *testing.T) {
			exhausted := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("socket", errno)}
			_, dialErr := boundDialByRequestTimeLeft(failingDial(exhausted))("backend.internal:80", time.Second)

			reason := classifyBackendFailure(dialErr, false)
			assert.Equal(t, types.OtherBackendFailure, reason)
			assert.False(t, mayLeaveDeadPooledConnections(dialErr, reason))
		})
	}
}

func TestOnlyAFailedDialOrAClosedOrResetConnectionMayLeaveDeadPooledConnections(t *testing.T) {
	_, refusedByThePinnedDialer := boundDialByRequestTimeLeft(newBackendDialer(0).DialTimeout)(refusedAddress(t), 0)
	require.Error(t, refusedByThePinnedDialer)
	_, dialCutShortByRequestTimeLeft := boundDialByRequestTimeLeft(blackHoledDial)("192.0.2.1:80", 20*time.Millisecond)

	mayLeaveDeadPooledConnectionsByAttemptError := map[string]struct {
		attemptErr                    error
		attemptReachedAConnection     bool
		mayLeaveDeadPooledConnections bool
	}{
		"a Connection failure": {refusedByThePinnedDialer, false, true},
		"a refused Repeat after a send that reached a connection": {refusedByThePinnedDialer, true, true},
		"a closed connection":                      {fasthttp.ErrConnectionClosed, true, true},
		"fasthttp's timeout":                       {fasthttp.ErrTimeout, true, false},
		"a dial the request's time left cut short": {dialCutShortByRequestTimeLeft, false, false},
		"a mid-body read deadline":                 {&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, true, false},
		"no free connection":                       {fasthttp.ErrNoFreeConns, false, false},
		"an arbitrary error":                       {io.ErrUnexpectedEOF, true, false},
	}
	for name, test := range mayLeaveDeadPooledConnectionsByAttemptError {
		t.Run(name, func(t *testing.T) {
			reason := classifyBackendFailure(test.attemptErr, test.attemptReachedAConnection)
			assert.Equal(t, test.mayLeaveDeadPooledConnections, mayLeaveDeadPooledConnections(test.attemptErr, reason))
		})
	}
}
