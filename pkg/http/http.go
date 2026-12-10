package http

import (
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/pkg/helper"
	"github.com/valyala/fasthttp"
)

type HttpClient struct {
	client       *fasthttp.Client
	probeTimeout time.Duration
}

// NewHttpClient's probeTimeout bounds each whole Probe (dial, write and read)
// with one deadline.
func NewHttpClient(dnsCacheDuration, probeTimeout time.Duration) *HttpClient {
	return newProbeClient(helper.DialReachingIPv6Addresses(newProbeDialer(dnsCacheDuration)), probeTimeout)
}

func newProbeClient(dialBackend fasthttp.DialFuncWithTimeout, probeTimeout time.Duration) *HttpClient {
	return &HttpClient{
		client: &fasthttp.Client{
			MaxIdleConnDuration: 5 * time.Second,
			MaxConnWaitTimeout:  30 * time.Second,
			// DialTimeout, not Dial: fasthttp hands it what is left of the
			// DoTimeout deadline, so dialing counts against probeTimeout.
			DialTimeout: dialBackend,
		},
		probeTimeout: probeTimeout,
	}
}

func newProbeDialer(dnsCacheDuration time.Duration) *fasthttp.TCPDialer {
	return &fasthttp.TCPDialer{
		Concurrency:      4096,
		DNSCacheDuration: dnsCacheDuration,
	}
}

// IsHostAlive runs one Probe: it connects where url says and sends host as Host. A redirect answer is judged as
// is, not followed.
func (h *HttpClient) IsHostAlive(url, host string, expectedStatus types.ExpectedProbeStatus) bool {
	req := fasthttp.AcquireRequest()
	req.SetRequestURI(url)
	// Without UseHostHeader fasthttp writes the URL's host as Host.
	req.Header.SetHost(host)
	req.UseHostHeader = true
	req.Header.SetMethod(fasthttp.MethodGet)
	resp := fasthttp.AcquireResponse()
	err := h.client.DoTimeout(req, resp, h.probeTimeout)

	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	if err != nil {
		return false
	}
	return expectedStatus.IsSatisfiedBy(resp.StatusCode())
}
