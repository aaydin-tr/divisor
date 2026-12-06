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
}

func New(*config.Config) pool.Balancer {
	return &roundRobin{}
}

func (r *roundRobin) Pick(*fasthttp.RequestCtx) *pool.Backend {
	return r.nextTurnAmong(r.AliveBackends())
}

func (r *roundRobin) PickUntried(_ *fasthttp.RequestCtx, triedBackends []*pool.Backend) *pool.Backend {
	return r.nextTurnAmong(r.UntriedAliveBackends(triedBackends))
}

func (r *roundRobin) nextTurnAmong(backends []*pool.Backend) *pool.Backend {
	if len(backends) == 0 {
		return nil
	}
	return backends[r.requestCounter.Add(1)%uint64(len(backends))]
}
