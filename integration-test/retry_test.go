package integration

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// maxFailedRequestsAfterAKill bounds the requests that took one of the killed Backend's dead pooled connections and
// get 502: a POST at once, a GET once fasthttp's Repeats of it failed too. 80 runs measured 1 to 10 (features.md
// F1a); twice that is the bound.
const maxFailedRequestsAfterAKill = 20

const (
	killUnderLoadClientCount   = 16
	killUnderLoadBurstInterval = 25 * time.Millisecond
)

// getAndPostInTurn alternates GET and POST over every request of the load, so each burst mixes both.
func getAndPostInTurn(pathAndQuery string) requestShape {
	var shapedRequestCount atomic.Uint64
	return func(requestID string, _ int) shapedRequest {
		if shapedRequestCount.Add(1)%2 == 0 {
			return shapedRequest{pathAndQuery: pathAndQuery}
		}
		return shapedRequest{method: http.MethodPost, pathAndQuery: pathAndQuery, body: []byte("order " + requestID)}
	}
}

// startLoadOnEveryBackend starts the mixed load and waits until every Backend served some of it, so divisor holds
// pooled connections to each.
func startLoadOnEveryBackend(t *testing.T, s *Scenario, pathAndQuery string) *burstLoad {
	t.Helper()
	load := startBurstLoad(t, s, killUnderLoadClientCount, killUnderLoadBurstInterval, getAndPostInTurn(pathAndQuery))
	eventually(t, 10*time.Second, "the load reaches every Backend", func() error {
		if servedBy := countByBackend(load.outcomesSoFar()); len(servedBy) < len(s.Backends) {
			return fmt.Errorf("load served by %v", servedBy)
		}
		return nil
	})
	return load
}

// A Backend killed under mixed GET and POST load costs few requests an error: until the Probe marks it Down, a
// request that cannot connect to it is Retried on another Backend. Only a request that already took one of its dead
// pooled connections fails, as a 502, since it may have reached the Backend, and no request is served twice.
func TestRetryHidesAKilledBackendUnderLoad(t *testing.T) {
	t.Parallel()
	for _, stack := range listenerStacks {
		t.Run(stack.name, func(t *testing.T) {
			t.Parallel()
			s := startScenario(t, ScenarioSpec{
				Name:              "retry-kill-" + stack.name,
				Type:              "round-robin",
				HTTP2:             stack.http2,
				HealthCheckerTime: time.Second,
				ExposeMonitoring:  true,
				Backends:          []BackendSpec{{ID: "a"}, {ID: "b"}, {ID: "c"}},
			})
			load := startLoadOnEveryBackend(t, s, "/kill-under-load")

			s.KillBackend(t, "c")
			killedAt := time.Now()
			eventuallyBackendAlive(t, s, "c", false, 20*time.Second)
			time.Sleep(time.Second) // the load runs on past the Probe round that marked c Down
			outcomes := load.stop()
			logLoadSummary(t, outcomes)

			var failed, unexpected []requestOutcome
			failedByMethod := map[string]int{}
			for _, o := range outcomes {
				switch {
				case o.echoedOK() && o.backend == "c" && o.sentAt.After(killedAt):
					unexpected = append(unexpected, o)
				case o.echoedOK():
				case o.status == http.StatusBadGateway && o.backend == "":
					failed = append(failed, o)
					failedByMethod[o.method]++
				default:
					unexpected = append(unexpected, o)
				}
			}
			t.Logf("failed after the kill: %d GETs and %d POSTs of %d requests (the slowest failure %s); %d answers took over a second, the slowest %s",
				failedByMethod[http.MethodGet], failedByMethod[http.MethodPost], len(outcomes), slowestLatency(failed),
				countSlowerThan(outcomes, time.Second), slowestLatency(outcomes))
			if len(unexpected) > 0 {
				t.Errorf("%d of %d requests failed other than as a 502, or were answered by the killed Backend; first ones: %s",
					len(unexpected), len(outcomes), describeFirstOutcomes(unexpected))
			}
			if len(failed) > maxFailedRequestsAfterAKill {
				t.Errorf("%d requests failed after the kill (by method: %v), want at most %d; first ones: %s",
					len(failed), failedByMethod, maxFailedRequestsAfterAKill, describeFirstOutcomes(failed))
			}
			requireNoRequestServedTwice(t, s, outcomes, "c")
		})
	}
}

func slowestLatency(outcomes []requestOutcome) time.Duration {
	var slowest time.Duration
	for _, o := range outcomes {
		slowest = max(slowest, o.latency)
	}
	return slowest
}

func countSlowerThan(outcomes []requestOutcome, latency time.Duration) int {
	slower := 0
	for _, o := range outcomes {
		if o.latency > latency {
			slower++
		}
	}
	return slower
}

// requireNoRequestServedTwice reads every surviving Echo backend's counters: an answered request reached Backends
// exactly once, a failed one never reached a survivor. The killed Backend's counters died with it, so its answers
// count for it.
func requireNoRequestServedTwice(t *testing.T, s *Scenario, outcomes []requestOutcome, killedBackendID string) {
	t.Helper()
	timesServed := map[string]uint64{}
	for _, backend := range s.Backends {
		if backend.ID == killedBackendID {
			continue
		}
		for requestID, count := range backend.AllCounters(t) {
			timesServed[requestID] += count
		}
	}
	var servedTwice, failedButServed []string
	for _, o := range outcomes {
		served := timesServed[o.requestID]
		if o.backend == killedBackendID {
			served++
		}
		switch {
		case o.echoedOK() && served != 1:
			servedTwice = append(servedTwice, fmt.Sprintf("%s (%s answered by %s) served %d times", o.requestID, o.method, o.backend, served))
		case !o.echoedOK() && served != 0:
			failedButServed = append(failedButServed, fmt.Sprintf("%s (%s, status %d) served %d times", o.requestID, o.method, o.status, served))
		}
	}
	if len(servedTwice) > 0 {
		t.Errorf("%d answered requests were not served exactly once; first ones: %v", len(servedTwice), servedTwice[:min(5, len(servedTwice))])
	}
	if len(failedButServed) > 0 {
		t.Errorf("%d failed requests reached a surviving Backend; first ones: %v", len(failedButServed), failedButServed[:min(5, len(failedButServed))])
	}
}

// With server.disable_retry each request has one Attempt: the killed Backend's share of the load, a third under
// round-robin over three, gets 502 for as long as it stays in the rotation, GETs and POSTs alike.
func TestWithRetryDisabledAKilledBackendsShareGets502(t *testing.T) {
	t.Parallel()
	for _, stack := range listenerStacks {
		t.Run(stack.name, func(t *testing.T) {
			t.Parallel()
			s := startScenario(t, ScenarioSpec{
				Name:         "retry-off-kill-" + stack.name,
				Type:         "round-robin",
				HTTP2:        stack.http2,
				DisableRetry: true,
				Backends:     []BackendSpec{{ID: "a"}, {ID: "b"}, {ID: "c"}},
			})
			load := startLoadOnEveryBackend(t, s, "/kill-without-retry")

			// health_checker_time is the harness's 10m, so c stays in the rotation.
			s.KillBackend(t, "c")
			killedAt := time.Now()
			time.Sleep(5 * time.Second)
			outcomes := load.stop()
			logLoadSummary(t, outcomes)

			afterTheKill := sentAfter(outcomes, killedAt)
			badGatewayByMethod := map[string]int{}
			var unexpected []requestOutcome
			for _, o := range afterTheKill {
				switch {
				case o.echoedOK() && o.backend != "c":
				case o.status == http.StatusBadGateway && o.backend == "":
					badGatewayByMethod[o.method]++
				default:
					unexpected = append(unexpected, o)
				}
			}
			if len(unexpected) > 0 {
				t.Errorf("%d of %d requests sent after the kill were neither a survivor's 200 nor a 502; first ones: %s",
					len(unexpected), len(afterTheKill), describeFirstOutcomes(unexpected))
			}
			badGatewayShare := float64(badGatewayByMethod[http.MethodGet]+badGatewayByMethod[http.MethodPost]) / float64(len(afterTheKill))
			t.Logf("502s after the kill: %.0f%% of %d requests (by method: %v)", badGatewayShare*100, len(afterTheKill), badGatewayByMethod)
			if badGatewayShare < 0.25 || badGatewayShare > 0.42 {
				t.Errorf("%.0f%% of the %d requests sent after the kill got 502 (by method: %v), want about a third: the killed Backend's share",
					badGatewayShare*100, len(afterTheKill), badGatewayByMethod)
			}
			if badGatewayByMethod[http.MethodGet] == 0 || badGatewayByMethod[http.MethodPost] == 0 {
				t.Errorf("502s by method after the kill: %v, want GETs and POSTs alike", badGatewayByMethod)
			}
		})
	}
}
