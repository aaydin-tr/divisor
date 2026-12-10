package integration

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

const sharedBackendName = "app"

// A Resolved entry follows the Echo backends Docker's DNS answers for one name: every one is a Backend of its own,
// one started later joins and one removed leaves on the next Lookups, with no Reload and no restart.
func TestResolvedEntryFollowsTheEchoBackendsBehindOneName(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:              "resolved-entry",
		Type:              "round-robin",
		ResolvedEntryName: sharedBackendName,
		ResolveInterval:   time.Second,
		HostHeader:        "backend",
		ExposeMonitoring:  true,
		Backends:          []BackendSpec{{ID: "a"}, {ID: "b"}, {ID: "c"}},
	})
	startedAt := divisorStartedAt(t, s)

	eventuallyServedByEveryBackend(t, s, "/behind-one-name", "a", "b", "c")
	requireStatsRowsAreTheResolvedAddressesOf(t, s, "a", "b", "c")

	t.Run("TheEntrysNameAndPortIsTheHostUnderHostHeaderBackend", func(t *testing.T) {
		echo := s.MustEcho(t, http.MethodGet, "/host", nil, http.Header{"Host": {publicHostname}}).Echo
		if want := sharedBackendName + ":" + containerPort; echo.Host != want {
			t.Errorf("Host at the Backend is %q, want the entry's %q, not its own address", echo.Host, want)
		}
	})

	s.addBackend(t, BackendSpec{ID: "d"})
	eventuallyServedByEveryBackend(t, s, "/started-later", "a", "b", "c", "d")
	requireStatsRowsAreTheResolvedAddressesOf(t, s, "a", "b", "c", "d")

	// Connection: close leaves divisor no pooled connection to c, so a request to c fails to connect and is Retried;
	// one on a dead pooled connection may have reached c and is a 502 (TestRetryHidesAKilledBackendUnderLoad).
	load := startBurstLoad(t, s, 4, 50*time.Millisecond, sameEchoRequest("/removed?rh=Connection:close"))
	eventually(t, 10*time.Second, "the load reaches c", func() error {
		if countByBackend(load.outcomesSoFar())["c"] == 0 {
			return fmt.Errorf("load served by %v", countByBackend(load.outcomesSoFar()))
		}
		return nil
	})
	s.KillBackend(t, "c")
	killedAt := time.Now()
	requireStatsRowsAreTheResolvedAddressesOf(t, s, "a", "b", "d")
	time.Sleep(time.Second) // the load runs on past the Lookup that removed c
	outcomes := load.stop()
	logLoadSummary(t, outcomes)

	requireEveryRequestEchoed(t, outcomes)
	afterTheKill := sentAfter(outcomes, killedAt)
	if len(afterTheKill) == 0 {
		t.Errorf("no request was sent after the kill")
	}
	if servedByKilled := countByBackend(afterTheKill)["c"]; servedByKilled > 0 {
		t.Errorf("%d requests sent after the kill were answered by the killed Echo backend", servedByKilled)
	}
	requireNoLineLogged(t, s, `"msg":"Reload`)
	assertNotRestarted(t, s, startedAt)
}

// requireStatsRowsAreTheResolvedAddressesOf waits until /stats lists exactly those Echo backends, one row each by its
// address on the Scenario network, in ascending address order.
func requireStatsRowsAreTheResolvedAddressesOf(t *testing.T, s *Scenario, backendIDs ...string) {
	t.Helper()
	ips := make([]netip.Addr, 0, len(backendIDs))
	for _, id := range backendIDs {
		ips = append(ips, s.Backend(id).ScenarioNetworkIP)
	}
	slices.SortFunc(ips, netip.Addr.Compare)
	want := make([]string, 0, len(ips))
	for _, ip := range ips {
		want = append(want, net.JoinHostPort(ip.String(), containerPort))
	}

	eventually(t, 15*time.Second, "/stats lists "+strings.Join(backendIDs, ", ")+" by address", func() error {
		rows, err := fetchBackendStats(s)
		if err != nil {
			return err
		}
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			got = append(got, row.Addr)
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("/stats rows %v, want %v", got, want)
		}
		return nil
	})
}

func requireNoLineLogged(t *testing.T, s *Scenario, fragment string) {
	t.Helper()
	_, stderr := divisorStreams(t, s.Divisor)
	for _, line := range nonBlankLines(stderr) {
		if strings.Contains(line, fragment) {
			t.Errorf("divisor logged %q: %s", fragment, line)
		}
	}
}
