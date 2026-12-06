package round_robin

import (
	"sync/atomic"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/valyala/fasthttp"
)

type roundRobin struct {
	pool.Rotation
	requestCounter atomic.Uint64
	// A Retry's own turns: sharing requestCounter would hand a refusing Backend every next Pick.
	retryCounter atomic.Uint64
}

func New(*config.Config) pool.Balancer {
	return &roundRobin{}
}

func (r *roundRobin) Pick(*fasthttp.RequestCtx) *pool.Backend {
	return nextTurnAmong(r.AliveBackends(), &r.requestCounter)
}

func (r *roundRobin) PickUntried(_ *fasthttp.RequestCtx, triedBackends []*pool.Backend) *pool.Backend {
	return nextTurnAmong(r.UntriedAliveBackends(triedBackends), &r.retryCounter)
}

func nextTurnAmong(backends []*pool.Backend, turnCounter *atomic.Uint64) *pool.Backend {
	if len(backends) == 0 {
		return nil
	}
	return backends[turnCounter.Add(1)%uint64(len(backends))]
}
