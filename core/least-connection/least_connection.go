package least_connection

import (
	"sync/atomic"

	"github.com/aaydin-tr/divisor/core/pool"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/valyala/fasthttp"
)

type leastConnection struct {
	pool.Rotation
	scanCursor atomic.Uint64
}

func New(*config.Config) pool.Balancer {
	return &leastConnection{}
}

func (l *leastConnection) Pick(*fasthttp.RequestCtx) *pool.Backend {
	return l.fewestPendingAmong(l.AliveBackends())
}

func (l *leastConnection) PickUntried(_ *fasthttp.RequestCtx, triedBackends []*pool.Backend) *pool.Backend {
	return l.fewestPendingAmong(l.UntriedAliveBackends(triedBackends))
}

func (l *leastConnection) fewestPendingAmong(backends []*pool.Backend) *pool.Backend {
	if len(backends) == 0 {
		return nil
	}
	// The scan starts at a rotating offset so equally loaded Backends
	// (an idle pool) take turns instead of the lowest index winning every tie.
	offset := int(l.scanCursor.Add(1) % uint64(len(backends)))
	picked := backends[offset]
	leastPending := picked.Proxy.PendingRequests()
	for i := 1; i < len(backends); i++ {
		candidate := backends[(offset+i)%len(backends)]
		if pending := candidate.Proxy.PendingRequests(); pending < leastPending {
			picked = candidate
			leastPending = pending
		}
	}
	return picked
}
