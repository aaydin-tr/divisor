package http

import (
	"net"
	"net/netip"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/valyala/fasthttp"
)

type HttpClient struct {
	client       *fasthttp.Client
	probeTimeout time.Duration
}

// NewHttpClient's probeTimeout bounds each whole Probe (dial, write and read)
// with one deadline.
func NewHttpClient(dnsCacheDuration, probeTimeout time.Duration) *HttpClient {
	return newProbeClient(DialReachingIPv6Addresses(newProbeDialer(dnsCacheDuration)), probeTimeout)
}

func newProbeClient(dialBackend fasthttp.DialFuncWithTimeout, probeTimeout time.Duration) *HttpClient {
	return &HttpClient{
		client: &fasthttp.Client{
			MaxConnWaitTimeout: 30 * time.Second,
			// DialTimeout, not Dial: fasthttp hands it what is left of the
			// DoTimeout deadline, so dialing counts against probeTimeout.
			DialTimeout: boundDialByProbeTimeLeft(dialBackend),
		},
		probeTimeout: probeTimeout,
	}
}

func boundDialByProbeTimeLeft(dialBackend fasthttp.DialFuncWithTimeout) fasthttp.DialFuncWithTimeout {
	return func(address string, probeTimeLeft time.Duration) (net.Conn, error) {
		dialTimeout, _ := DialTimeoutWithin(probeTimeLeft)
		return dialBackend(address, dialTimeout)
	}
}

// DialTimeoutWithin is the dial bound of an Attempt (ADR 0003) and of a Probe: fasthttp's DefaultDialTimeout, or the
// time left when that is shorter. fasthttp hands a dial zero time left for a request with no timeout or one that
// waited for a free connection (on its own timer).
func DialTimeoutWithin(timeLeft time.Duration) (dialTimeout time.Duration, timeLeftBoundsTheDial bool) {
	if timeLeft > 0 && timeLeft < fasthttp.DefaultDialTimeout {
		return timeLeft, true
	}
	return fasthttp.DefaultDialTimeout, false
}

func newProbeDialer(dnsCacheDuration time.Duration) *fasthttp.TCPDialer {
	return &fasthttp.TCPDialer{
		Concurrency:      4096,
		DNSCacheDuration: dnsCacheDuration,
	}
}

// IsHostAlive runs one Probe, on a new connection: it connects where url says and sends host as Host. A redirect
// answer is judged as is, not followed.
func (h *HttpClient) IsHostAlive(url, host string, expectedStatus types.ExpectedProbeStatus) bool {
	req := fasthttp.AcquireRequest()
	req.SetRequestURI(url)
	// Without UseHostHeader fasthttp writes the URL's host as Host.
	req.Header.SetHost(host)
	req.UseHostHeader = true
	req.Header.SetMethod(fasthttp.MethodGet)
	req.SetConnectionClose()
	resp := fasthttp.AcquireResponse()
	err := h.client.DoTimeout(req, resp, h.probeTimeout)

	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	if err != nil {
		return false
	}
	return expectedStatus.IsSatisfiedBy(resp.StatusCode())
}

// DialReachingIPv6Addresses dials an IPv6 address with fasthttp's dual-stack dial: its plain dial keeps only the IPv4
// addresses a host resolves to, so it can never reach one. A hostname keeps the plain, IPv4-only dial.
func DialReachingIPv6Addresses(dialer *fasthttp.TCPDialer) fasthttp.DialFuncWithTimeout {
	return func(address string, timeout time.Duration) (net.Conn, error) {
		if isAnIPv6Address(address) {
			return dialer.DialDualStackTimeout(address, timeout)
		}
		return dialer.DialTimeout(address, timeout)
	}
}

func isAnIPv6Address(address string) bool {
	host, _, splitError := net.SplitHostPort(address)
	if splitError != nil {
		return false
	}
	ip, parseError := netip.ParseAddr(host)
	return parseError == nil && ip.Is6()
}
