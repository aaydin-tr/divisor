package pool

import (
	"sync/atomic"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
)

// Backend is one address a Backend entry yielded: the entry's url, or one of a
// Resolved entry's addresses. Its identity is Index (its Backend list position
// at boot, a never-used one when a Reload adds it), so the same address yielded
// twice is two Backends.
type Backend struct {
	Proxy               proxy.IProxyClient
	Addr                string
	ProbeURL            string
	ProbeHost           string
	ExpectedProbeStatus types.ExpectedProbeStatus
	Index               int
	// AddressOccurrence counts the earlier Backends in the Backend list sharing
	// its address (RingBalancer placement); only the Pool's writer touches it.
	AddressOccurrence int
	Weight            uint
	isAlive           atomic.Bool
}

func (b *Backend) IsAlive() bool {
	return b.isAlive.Load()
}
