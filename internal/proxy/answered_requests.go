package proxy

import (
	"sync/atomic"

	"github.com/aaydin-tr/divisor/core/types"
)

const (
	lowestCountedStatusCode  = 100
	highestCountedStatusCode = 599
)

// statusCodeCounts counts answered requests by the status the client got, one slot per status code and one
// for any status outside it, so the request path counts with one atomic add: no lock, no map, no allocation.
type statusCodeCounts struct {
	byStatusCode      [highestCountedStatusCode - lowestCountedStatusCode + 1]atomic.Uint64
	outsideValidRange atomic.Uint64
}

func (c *statusCodeCounts) count(status int) {
	if status < lowestCountedStatusCode || status > highestCountedStatusCode {
		c.outsideValidRange.Add(1)
		return
	}
	c.byStatusCode[status-lowestCountedStatusCode].Add(1)
}

// answeredCodes lists only the codes answered at least once.
func (c *statusCodeCounts) answeredCodes() []types.RequestCount {
	var answered []types.RequestCount
	for slot := range c.byStatusCode {
		if count := c.byStatusCode[slot].Load(); count > 0 {
			answered = append(answered, types.RequestCount{StatusCode: slot + lowestCountedStatusCode, Count: count})
		}
	}
	if count := c.outsideValidRange.Load(); count > 0 {
		answered = append(answered, types.RequestCount{StatusCode: types.StatusOutsideValidRange, Count: count})
	}
	return answered
}
