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

func failingDial(dialErr error) fasthttp.DialFunc {
	return func(string) (net.Conn, error) { return nil, dialErr }
}

func dialTimingOut(addr string) (net.Conn, error) {
	return (&fasthttp.TCPDialer{DisableDNSResolution: true}).DialTimeout(addr, -time.Second)
}

func TestClassifyBackendFailure(t *testing.T) {
	_, refusedByThePinnedDialer := markConnectionFailures(newBackendDialer(0).Dial)(refusedAddress(t))
	require.Error(t, refusedByThePinnedDialer)
	_, dialTimeout := markConnectionFailures(dialTimingOut)("127.0.0.1:1")
	require.ErrorIs(t, dialTimeout, fasthttp.ErrDialTimeout)
	_, dnsTimeout := markConnectionFailures(failingDial(&net.DNSError{Err: "i/o timeout", Name: "backend.internal", IsTimeout: true}))("backend.internal:80")

	reasonByAttemptError := map[string]struct {
		attemptErr error
		reason     types.BackendFailureReason
	}{
		"the pinned dialer's refused dial":            {refusedByThePinnedDialer, types.ConnectionFailure},
		"a dial that timed out":                       {dialTimeout, types.ConnectionFailure},
		"a DNS timeout from the dial":                 {dnsTimeout, types.ConnectionFailure},
		"a dial error the pinned dialer did not mark": {&net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, types.OtherBackendFailure},
		"fasthttp's timeout":                          {fasthttp.ErrTimeout, types.ProxyTimeoutExpired},
		"a mid-body read deadline":                    {&net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, types.ProxyTimeoutExpired},
		"no free connection":                          {fasthttp.ErrNoFreeConns, types.NoFreeConnection},
		"a closed connection":                         {fasthttp.ErrConnectionClosed, types.OtherBackendFailure},
		"a reset connection":                          {&net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, types.OtherBackendFailure},
		"an arbitrary error":                          {io.ErrUnexpectedEOF, types.OtherBackendFailure},
	}
	for name, test := range reasonByAttemptError {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.reason, classifyBackendFailure(test.attemptErr))
		})
	}
}

func TestADialThatTimesOutCountsAConnectFailureAndTheClientGets502(t *testing.T) {
	onBothStreamingValues(t, func(t *testing.T, streaming bool) {
		onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *ProxyClient) frontend) {
			proxyClient := newProxyClientTimingOutOn("127.0.0.1:1", streaming)
			proxyClient.proxy.Dial = layerBackendDial(dialTimingOut, streaming)
			proxyFrontend := startFrontend(t, proxyClient)

			res, err := within(t, waitLimit, func() (*http.Response, error) { return proxyFrontend.client.Get(proxyFrontend.url) })
			require.NoError(t, err)
			_ = res.Body.Close()

			assert.Equal(t, http.StatusBadGateway, res.StatusCode)
			assert.Equal(t, types.BackendFailureCounts{types.ConnectionFailure: 1}, proxyClient.Metrics().Failures)
		})
	})
}
