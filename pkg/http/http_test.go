package http

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/valyala/fasthttp"
)

type statusServer struct {
	status atomic.Int32
}

func (s *statusServer) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	status := int(s.status.Load())
	if status >= 300 && status < 400 {
		res.Header().Set("Location", "/elsewhere")
	}
	res.WriteHeader(status)
}

func TestNewHttpClient(t *testing.T) {
	client := NewHttpClient(time.Minute, time.Second)
	assert.IsType(t, client, &HttpClient{})
	assert.IsType(t, client.client, &fasthttp.Client{})
}

func TestProbeDialerUsesConfiguredDNSCacheDuration(t *testing.T) {
	dialer := newProbeDialer(2 * time.Second)
	assert.Equal(t, 2*time.Second, dialer.DNSCacheDuration)
}

func TestIsHostAlive(t *testing.T) {
	client := NewHttpClient(time.Minute, 5*time.Second)
	handler := &statusServer{}
	server := httptest.NewServer(handler)
	defer server.Close()

	const anyStatus = types.AnySuccessOrRedirect
	probeRuleCases := []struct {
		answeredStatus int
		expectedStatus types.ExpectedProbeStatus
		wantAlive      bool
	}{
		{200, anyStatus, true}, {201, anyStatus, true}, {204, anyStatus, true}, {299, anyStatus, true},
		{301, anyStatus, true}, {302, anyStatus, true}, {304, anyStatus, true}, {399, anyStatus, true},
		{400, anyStatus, false}, {401, anyStatus, false}, {404, anyStatus, false},
		{500, anyStatus, false}, {503, anyStatus, false},

		{204, 204, true}, {200, 204, false}, {201, 204, false},
		{302, 302, true}, {200, 302, false}, {301, 302, false},
		{200, 200, true}, {204, 200, false}, {304, 200, false},
		{503, 503, true}, {200, 503, false}, {500, 503, false},
	}
	for _, probeCase := range probeRuleCases {
		t.Run(fmt.Sprintf("answered %d, expected %d", probeCase.answeredStatus, probeCase.expectedStatus), func(t *testing.T) {
			handler.status.Store(int32(probeCase.answeredStatus))
			assert.Equal(t, probeCase.wantAlive, client.IsHostAlive(server.URL, server.Listener.Addr().String(), probeCase.expectedStatus))
		})
	}

	t.Run("redirect is not followed", func(t *testing.T) {
		var hits int32
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}))
		defer redirecting.Close()
		assert.True(t, client.IsHostAlive(redirecting.URL, redirecting.Listener.Addr().String(), types.AnySuccessOrRedirect))
		assert.Equal(t, int32(1), atomic.LoadInt32(&hits))
	})

	t.Run("error", func(t *testing.T) {
		assert.False(t, client.IsHostAlive("", "", types.AnySuccessOrRedirect))
	})
}

func TestAProbeAsksTheURLAndSendsTheHostItIsGiven(t *testing.T) {
	type probeRequest struct{ host, path string }
	received := make(chan probeRequest, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		received <- probeRequest{host: r.Host, path: r.URL.Path}
	}))
	defer backend.Close()
	client := NewHttpClient(time.Minute, 5*time.Second)

	// A name nothing resolves: the Probe connects where the URL says, whatever Host it sends.
	assert.True(t, client.IsHostAlive(backend.URL+"/health", "app.invalid:8080", types.AnySuccessOrRedirect))

	assert.Equal(t, probeRequest{host: "app.invalid:8080", path: "/health"}, <-received)
}

func TestProbeTimeoutBoundsTheWholeProbe(t *testing.T) {
	const healthEndpointDelay = 300 * time.Millisecond
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(healthEndpointDelay)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()

	t.Run("a slow answer within the timeout is a successful Probe", func(t *testing.T) {
		client := NewHttpClient(time.Minute, 2*time.Second)
		assert.True(t, client.IsHostAlive(slow.URL, slow.Listener.Addr().String(), types.AnySuccessOrRedirect))
	})

	t.Run("an answer past the timeout is a failed Probe, returned at the timeout", func(t *testing.T) {
		client := NewHttpClient(time.Minute, 50*time.Millisecond)
		start := time.Now()
		assert.False(t, client.IsHostAlive(slow.URL, slow.Listener.Addr().String(), types.AnySuccessOrRedirect))
		assert.Less(t, time.Since(start), healthEndpointDelay)
	})
}

func TestProbeTimeoutBoundsTheDial(t *testing.T) {
	const probeTimeout = 50 * time.Millisecond
	var dialBudget atomic.Int64
	dialThatHangsUntilItsBudgetRunsOut := func(_ string, timeout time.Duration) (net.Conn, error) {
		dialBudget.Store(int64(timeout))
		time.Sleep(timeout)
		return nil, fasthttp.ErrDialTimeout
	}
	client := newProbeClient(dialThatHangsUntilItsBudgetRunsOut, probeTimeout)

	assert.False(t, client.IsHostAlive("http://backend.test:8080/health", "backend.test:8080", types.AnySuccessOrRedirect))
	assert.Positive(t, dialBudget.Load(), "the dial is bounded")
	assert.LessOrEqual(t, time.Duration(dialBudget.Load()), probeTimeout, "the dial only gets what is left of the Probe timeout")
}

func TestEveryProbeOpensANewConnection(t *testing.T) {
	var openedConnections atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			openedConnections.Add(1)
		}
	}
	backend.Start()
	defer backend.Close()
	client := NewHttpClient(time.Minute, 5*time.Second)

	for range 3 {
		assert.True(t, client.IsHostAlive(backend.URL, backend.Listener.Addr().String(), types.AnySuccessOrRedirect))
	}

	assert.Equal(t, int32(3), openedConnections.Load())
}

func TestAProbeDialEndsWhenAnAttemptDialWouldUnderALongerProbeTimeout(t *testing.T) {
	const probeTimeout = 5 * time.Second
	var dialBudget atomic.Int64
	dialThatFailsAtOnce := func(_ string, timeout time.Duration) (net.Conn, error) {
		dialBudget.Store(int64(timeout))
		return nil, fasthttp.ErrDialTimeout
	}
	client := newProbeClient(dialThatFailsAtOnce, probeTimeout)

	assert.False(t, client.IsHostAlive("http://backend.test:8080/health", "backend.test:8080", types.AnySuccessOrRedirect))
	assert.Equal(t, 3*time.Second, time.Duration(dialBudget.Load()))
}

func TestADialGetsThreeSecondsOrTheTimeLeftWhenThatIsShorter(t *testing.T) {
	dialBoundCases := []struct {
		timeLeft                  time.Duration
		wantDialTimeout           time.Duration
		wantTimeLeftBoundsTheDial bool
	}{
		{timeLeft: 0, wantDialTimeout: 3 * time.Second, wantTimeLeftBoundsTheDial: false},
		{timeLeft: time.Second, wantDialTimeout: time.Second, wantTimeLeftBoundsTheDial: true},
		{timeLeft: 3 * time.Second, wantDialTimeout: 3 * time.Second, wantTimeLeftBoundsTheDial: false},
		{timeLeft: time.Minute, wantDialTimeout: 3 * time.Second, wantTimeLeftBoundsTheDial: false},
	}
	for _, dialBoundCase := range dialBoundCases {
		t.Run(dialBoundCase.timeLeft.String()+" left", func(t *testing.T) {
			dialTimeout, timeLeftBoundsTheDial := DialTimeoutWithin(dialBoundCase.timeLeft)
			assert.Equal(t, dialBoundCase.wantDialTimeout, dialTimeout)
			assert.Equal(t, dialBoundCase.wantTimeLeftBoundsTheDial, timeLeftBoundsTheDial)
		})
	}
}

func TestDialReachingIPv6AddressesReachesAnIPv6AddressAndKeepsAHostnameOnIPv4(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	dial := DialReachingIPv6Addresses(&fasthttp.TCPDialer{})

	conn, err := dial("[::1]:"+port, time.Second)
	if err != nil {
		t.Fatalf("an IPv6 address was not reached: %v", err)
	}
	conn.Close()

	if conn, err := dial("localhost:"+port, time.Second); err == nil {
		conn.Close()
		t.Fatal("a hostname was dialed beyond IPv4: only [::1] listens on this port")
	}
}
