package round_robin

import (
	"testing"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/mocks"

	"github.com/stretchr/testify/assert"
)

func TestRoundRobinTakesTurns(t *testing.T) {
	backends := mocks.NewBackends(3)
	rr := New(nil)
	for _, b := range backends {
		rr.Join(b)
	}

	var picks []*pool.Backend
	for i := 0; i < 6; i++ {
		picks = append(picks, rr.Pick(nil))
	}
	assert.Equal(t, []*pool.Backend{backends[1], backends[2], backends[0], backends[1], backends[2], backends[0]}, picks)
}

func TestRoundRobinSkipsBackendsThatLeft(t *testing.T) {
	backends := mocks.NewBackends(3)
	rr := New(nil)
	for _, b := range backends {
		rr.Join(b)
	}
	rr.Leave(backends[1])

	for i := 0; i < 6; i++ {
		assert.NotSame(t, backends[1], rr.Pick(nil))
	}

	rr.Leave(backends[0])
	rr.Leave(backends[2])
	assert.Nil(t, rr.Pick(nil), "nothing Alive → nil")

	rr.Join(backends[1])
	assert.Same(t, backends[1], rr.Pick(nil))
}

func TestRoundRobinPickUntriedTakesTurnsAmongTheUntriedBackends(t *testing.T) {
	backends := mocks.NewBackends(3)
	rr := New(nil)
	mocks.JoinAll(rr, backends)
	tried := []*pool.Backend{backends[1]}

	seen := map[*pool.Backend]int{}
	for i := 0; i < 6; i++ {
		seen[rr.PickUntried(nil, tried)]++
	}
	assert.Equal(t, map[*pool.Backend]int{backends[0]: 3, backends[2]: 3}, seen)

	assert.Nil(t, rr.PickUntried(nil, backends), "every Alive Backend tried → nil")
	rr.Leave(backends[0])
	assert.Same(t, backends[2], rr.PickUntried(nil, []*pool.Backend{backends[1]}), "a tried Backend that Left changes nothing")
	rr.Leave(backends[1])
	rr.Leave(backends[2])
	assert.Nil(t, rr.PickUntried(nil, nil), "nothing Alive → nil")
}

func TestRoundRobinPickUntriedTellsApartBackendsSharingAnAddress(t *testing.T) {
	tried, sameAddress := mocks.NewBackend("localhost:8080"), mocks.NewBackend("localhost:8080")
	rr := New(nil)
	mocks.JoinAll(rr, []*pool.Backend{tried, sameAddress})

	for i := 0; i < 4; i++ {
		assert.Same(t, sameAddress, rr.PickUntried(nil, []*pool.Backend{tried}))
	}
}

// A refusing Backend must keep getting only its own turns: a Retry's pick never moves Pick's turn.
func TestRoundRobinPickUntriedLeavesPicksTurnAlone(t *testing.T) {
	backends := mocks.NewBackends(2)
	rr := New(nil)
	for _, b := range backends {
		rr.Join(b)
	}
	refusing := backends[1]

	var picks []*pool.Backend
	for range 6 {
		picked := rr.Pick(nil)
		picks = append(picks, picked)
		if picked == refusing {
			assert.Equal(t, backends[0], rr.PickUntried(nil, []*pool.Backend{picked}))
		}
	}
	assert.Equal(t, []*pool.Backend{backends[1], backends[0], backends[1], backends[0], backends[1], backends[0]}, picks)
}
