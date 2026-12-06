package w_round_robin

import (
	"testing"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/mocks"

	"github.com/stretchr/testify/assert"
)

func TestWeightedRoundRobinSharesTrafficByWeight(t *testing.T) {
	backends := mocks.NewBackends(2)
	backends[0].Weight = 3
	backends[1].Weight = 1
	wrr := New(nil)
	for _, b := range backends {
		wrr.Join(b)
	}

	seen := map[*pool.Backend]int{}
	for i := 0; i < 40; i++ {
		seen[wrr.Pick(nil)]++
	}
	assert.Equal(t, map[*pool.Backend]int{backends[0]: 30, backends[1]: 10}, seen)
}

func TestWeightedRoundRobinLeaveRemovesEveryShare(t *testing.T) {
	backends := mocks.NewBackends(2)
	backends[0].Weight = 3
	backends[1].Weight = 2
	wrr := New(nil)
	for _, b := range backends {
		wrr.Join(b)
	}

	wrr.Leave(backends[0])
	for i := 0; i < 10; i++ {
		assert.Same(t, backends[1], wrr.Pick(nil))
	}

	wrr.Leave(backends[1])
	assert.Nil(t, wrr.Pick(nil))

	wrr.Join(backends[0])
	for i := 0; i < 10; i++ {
		assert.Same(t, backends[0], wrr.Pick(nil))
	}
}

// With weights reduced by their greatest common divisor, every run of
// sum(weight/gcd) consecutive Picks holds each Backend's exact share.
func assertEveryRunOfPicksShares(t *testing.T, wrr pool.Balancer, want map[*pool.Backend]int) {
	t.Helper()
	runLength := 0
	for _, share := range want {
		runLength += share
	}
	for run := 0; run < 20; run++ {
		seen := map[*pool.Backend]int{}
		for range runLength {
			seen[wrr.Pick(nil)]++
		}
		assert.Equal(t, want, seen, "run %d of %d Picks", run, runLength)
	}
}

func TestWeightedRoundRobinReducesWeightsByTheirGreatestCommonDivisor(t *testing.T) {
	backends := mocks.NewBackends(2)
	backends[0].Weight = 100
	backends[1].Weight = 200
	wrr := New(nil)
	for _, b := range backends {
		wrr.Join(b)
	}

	assertEveryRunOfPicksShares(t, wrr, map[*pool.Backend]int{backends[0]: 1, backends[1]: 2})
}

func TestWeightedRoundRobinKeepsSharesRightWhenTheGreatestCommonDivisorChanges(t *testing.T) {
	backends := mocks.NewBackends(3)
	backends[0].Weight = 200
	backends[1].Weight = 400
	backends[2].Weight = 100
	wrr := New(nil)
	wrr.Join(backends[0])
	wrr.Join(backends[1])
	assertEveryRunOfPicksShares(t, wrr, map[*pool.Backend]int{backends[0]: 1, backends[1]: 2})

	wrr.Join(backends[2])
	assertEveryRunOfPicksShares(t, wrr, map[*pool.Backend]int{backends[0]: 2, backends[1]: 4, backends[2]: 1})

	wrr.Leave(backends[2])
	assertEveryRunOfPicksShares(t, wrr, map[*pool.Backend]int{backends[0]: 1, backends[1]: 2})
}

func assertEveryRunOfUntriedPicksShares(t *testing.T, wrr pool.Balancer, triedBackends []*pool.Backend, want map[*pool.Backend]int) {
	t.Helper()
	runLength := 0
	for _, share := range want {
		runLength += share
	}
	for run := 0; run < 20; run++ {
		seen := map[*pool.Backend]int{}
		for range runLength {
			seen[wrr.PickUntried(nil, triedBackends)]++
		}
		assert.Equal(t, want, seen, "run %d of %d Picks", run, runLength)
	}
}

func TestWeightedRoundRobinPickUntriedSharesByTheUntriedWeights(t *testing.T) {
	backends := mocks.NewBackends(3)
	backends[0].Weight = 3
	backends[1].Weight = 2
	backends[2].Weight = 1
	wrr := New(nil)
	mocks.JoinAll(wrr, backends)

	assertEveryRunOfUntriedPicksShares(t, wrr, []*pool.Backend{backends[0]}, map[*pool.Backend]int{backends[1]: 2, backends[2]: 1})
	assertEveryRunOfUntriedPicksShares(t, wrr, []*pool.Backend{backends[1]}, map[*pool.Backend]int{backends[0]: 3, backends[2]: 1})
	assertEveryRunOfUntriedPicksShares(t, wrr, []*pool.Backend{backends[0], backends[2]}, map[*pool.Backend]int{backends[1]: 1})
}

// The tried Backend's slots must not hand their share to whichever Backend follows them.
func TestWeightedRoundRobinPickUntriedIgnoresTheTriedBackendsWeight(t *testing.T) {
	backends := mocks.NewBackends(3)
	backends[0].Weight = 10
	backends[1].Weight = 1
	backends[2].Weight = 1
	wrr := New(nil)
	mocks.JoinAll(wrr, backends)

	assertEveryRunOfUntriedPicksShares(t, wrr, []*pool.Backend{backends[0]}, map[*pool.Backend]int{backends[1]: 1, backends[2]: 1})
}

func TestWeightedRoundRobinPickUntriedFindsNothingOnceEveryAliveBackendIsTried(t *testing.T) {
	backends := mocks.NewBackends(2)
	wrr := New(nil)
	assert.Nil(t, wrr.PickUntried(nil, nil), "nothing Alive → nil")

	mocks.JoinAll(wrr, backends)
	assert.Nil(t, wrr.PickUntried(nil, backends))
	wrr.Leave(backends[1])
	assert.Nil(t, wrr.PickUntried(nil, []*pool.Backend{backends[0]}))
}

func TestWeightedRoundRobinPickUntriedTellsApartBackendsSharingAnAddress(t *testing.T) {
	tried, sameAddress := mocks.NewBackend("localhost:8080"), mocks.NewBackend("localhost:8080")
	wrr := New(nil)
	mocks.JoinAll(wrr, []*pool.Backend{tried, sameAddress})

	for i := 0; i < 4; i++ {
		assert.Same(t, sameAddress, wrr.PickUntried(nil, []*pool.Backend{tried}))
	}
}

// A refusing Backend must keep getting only its weight's share: a Retry's pick never moves Pick's turn.
func TestWeightedRoundRobinPickUntriedLeavesPicksTurnAlone(t *testing.T) {
	backends := mocks.NewBackends(2)
	wrr := New(nil)
	for _, b := range backends {
		wrr.Join(b)
	}
	refusing := backends[1]

	seen := map[*pool.Backend]int{}
	for range 40 {
		picked := wrr.Pick(nil)
		seen[picked]++
		if picked == refusing {
			assert.Equal(t, backends[0], wrr.PickUntried(nil, []*pool.Backend{picked}))
		}
	}
	assert.Equal(t, map[*pool.Backend]int{backends[0]: 20, backends[1]: 20}, seen)
}
