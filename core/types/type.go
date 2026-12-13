package types

import (
	"net/netip"
	"time"

	"github.com/valyala/fasthttp"
)

// HealthCheckerStopTimeout caps how long Shutdown waits for a health-check
// round already in flight, so a hung probe cannot eat the graceful-shutdown
// budget or deadlock a balancer whose checker never started.
const HealthCheckerStopTimeout = 5 * time.Second

// IsHostAlive runs one Probe: it asks url, connecting where url says, and sends host as Host (ADR 0015).
type IsHostAlive func(url, host string, expectedStatus ExpectedProbeStatus) bool

// Lookup looks a Resolved entry's hostname up in DNS (ADR 0015).
type Lookup func(hostname string) LookupOutcome

// LookupOutcome is a Lookup's answer: Addresses when Err is nil, no address found when both are empty, or failed.
type LookupOutcome struct {
	Addresses []netip.Addr
	Err       error
}

// ExpectedProbeStatus is a Backend's health_check_status: the one status that
// makes its Probe succeed, or AnySuccessOrRedirect when it is unset.
type ExpectedProbeStatus int

const AnySuccessOrRedirect ExpectedProbeStatus = 0

// IsSatisfiedBy is the Probe rule (CONTEXT.md, Probe).
func (e ExpectedProbeStatus) IsSatisfiedBy(answeredStatus int) bool {
	if e == AnySuccessOrRedirect {
		return answeredStatus >= fasthttp.StatusOK && answeredStatus < fasthttp.StatusBadRequest
	}
	return answeredStatus == int(e)
}

type HashFunc func([]byte) uint32

// AppliedReload is how an applied Reload changed the Backends: a Resolved entry's by its resolved addresses.
type AppliedReload struct {
	AddedBackendAddresses   []string
	RemovedBackendAddresses []string
	KeptBackendCount        int
}

type IBalancer interface {
	Serve() func(ctx *fasthttp.RequestCtx)
	Stats() []ProxyStat
	Shutdown() error
}

type ProxyStat struct {
	Addr string `json:"addr"`
	// Entry is the Backend entry's url the Backend came from: Addr itself for an entry that is not resolved.
	Entry         string    `json:"entry"`
	TotalReqCount uint64    `json:"total_req_count"`
	AvgResTime    float64   `json:"avg_res_time"`
	LastUseTime   time.Time `json:"last_use_time"`
	ConnsCount    int       `json:"conns_count"`
	IsHostAlive   bool      `json:"is_host_alive"`
	BackendHash   uint32    `json:"backend_hash"`
}

// Metrics is what /metrics reads when it is scraped.
type Metrics struct {
	Backends []BackendMetrics
	// NoAliveBackendRequests counts the requests answered because no Backend was Alive.
	NoAliveBackendRequests RequestCount
}

// BackendMetrics is one Backend's numbers on /metrics: its Pool row (Index, liveness) and its proxy client's counters.
type BackendMetrics struct {
	Address string
	// Entry is the Backend entry's url the Backend came from: Address itself for an entry that is not resolved.
	Entry           string
	Index           int
	IsAlive         bool
	ConnectionCount int
	// RequestCounts has one entry per status code the Backend's clients got at least once (ADR 0014).
	RequestCounts []RequestCount
	// RequestDurations observes the same requests as RequestCounts.
	RequestDurations RequestDurationHistogram
	// Failures counts the Attempts that got no response from the Backend, per Attempt unlike RequestCounts.
	Failures BackendFailureCounts
	// OpenWebSockets is the WebSockets switched at the Backend that have not ended.
	OpenWebSockets int64
}

// BackendFailureReason is why an Attempt got no response from its Backend (ADR 0014).
type BackendFailureReason int

const (
	ConnectionFailure BackendFailureReason = iota
	// ProxyTimeoutExpired is an Attempt that outlasted proxy_timeout: exactly the 504s divisor answers.
	ProxyTimeoutExpired
	// NoFreeConnection is an Attempt that found the Backend's max_conn full for max_conn_timeout.
	NoFreeConnection
	OtherBackendFailure
	BackendFailureReasonCount
)

var backendFailureReasonNames = [BackendFailureReasonCount]string{
	ConnectionFailure:   "connect",
	ProxyTimeoutExpired: "timeout",
	NoFreeConnection:    "no_free_connection",
	OtherBackendFailure: "other",
}

// String is the reason label of divisor_backend_failures_total.
func (r BackendFailureReason) String() string {
	return backendFailureReasonNames[r]
}

// BackendFailureCounts counts failed Attempts by BackendFailureReason.
type BackendFailureCounts [BackendFailureReasonCount]uint64

// RequestDurationHistogram is how long answered requests took, from divisor starting on the request until it had
// the response it sends (a Streamed response's headers).
type RequestDurationHistogram struct {
	Buckets    []RequestDurationBucket
	Count      uint64
	SumSeconds float64
}

// RequestDurationBucket counts the requests that took at most UpperBoundSeconds (cumulative, as Prometheus reads it).
type RequestDurationBucket struct {
	UpperBoundSeconds float64
	CumulativeCount   uint64
}

// StatusOutsideValidRange stands for every status outside 100-599, which only a Middleware can set.
const StatusOutsideValidRange = 0

// RequestCount is how many answered requests got one status code, or StatusOutsideValidRange.
type RequestCount struct {
	StatusCode int
	Count      uint64
}
