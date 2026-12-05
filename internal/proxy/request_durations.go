package proxy

import (
	"sync/atomic"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
)

// Fixed by ADR 0014.
var requestDurationBucketUpperBounds = [...]time.Duration{
	250 * time.Microsecond, 500 * time.Microsecond, time.Millisecond, 2500 * time.Microsecond, 5 * time.Millisecond,
	10 * time.Millisecond, 25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond,
	500 * time.Millisecond, time.Second, 2500 * time.Millisecond, 5 * time.Second, 10 * time.Second, 30 * time.Second,
	time.Minute,
}

// requestDurations is a histogram the request path feeds with two atomic adds: no lock, no map, no allocation.
// Its count is the sum of its buckets, so one read is consistent with itself.
type requestDurations struct {
	// One slot per bucket upper bound, plus the last for durations above them all; not cumulative.
	countByBucket  [len(requestDurationBucketUpperBounds) + 1]atomic.Uint64
	sumNanoseconds atomic.Uint64
}

func (d *requestDurations) observe(duration time.Duration) {
	bucket := len(requestDurationBucketUpperBounds)
	for candidate, upperBound := range requestDurationBucketUpperBounds {
		if duration <= upperBound {
			bucket = candidate
			break
		}
	}
	d.countByBucket[bucket].Add(1)
	d.sumNanoseconds.Add(uint64(max(duration, 0)))
}

func (d *requestDurations) histogram() types.RequestDurationHistogram {
	histogram := types.RequestDurationHistogram{
		Buckets:    make([]types.RequestDurationBucket, len(requestDurationBucketUpperBounds)),
		SumSeconds: time.Duration(d.sumNanoseconds.Load()).Seconds(),
	}
	for bucket, upperBound := range requestDurationBucketUpperBounds {
		histogram.Count += d.countByBucket[bucket].Load()
		histogram.Buckets[bucket] = types.RequestDurationBucket{UpperBoundSeconds: upperBound.Seconds(), CumulativeCount: histogram.Count}
	}
	histogram.Count += d.countByBucket[len(requestDurationBucketUpperBounds)].Load()
	return histogram
}
