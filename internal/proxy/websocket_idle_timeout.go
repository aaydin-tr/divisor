package proxy

import (
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const webSocketEndIdleTimeout webSocketEndCause = "idle timeout"

// noWriteInFlight marks a direction of a WebSocket with no write blocked in it.
const noWriteInFlight = -1

// webSocketIdleWatch ends a WebSocket that forwarded no byte for its idle timeout, or whose write to a peer that
// stopped reading was blocked that long (ADR 0017). Its times are durations since the watch started.
type webSocketIdleWatch struct {
	idleTimeout     time.Duration
	startedAt       time.Time
	lastForwardedAt atomic.Int64
	writesToClient  watchedWrites
	writesToBackend watchedWrites

	timerMu sync.Mutex
	timer   *time.Timer
	stopped bool
}

// watchedWrites is when the write in flight in one direction started.
type watchedWrites struct {
	inFlightSince atomic.Int64
}

// start arms the watch; endIdle runs once, from the watch's own goroutine, when the idle rule ends the WebSocket.
// A zero idle timeout, a proxy client built without a config, watches nothing.
func (watch *webSocketIdleWatch) start(idleTimeout time.Duration, endIdle func()) {
	watch.writesToClient.inFlightSince.Store(noWriteInFlight)
	watch.writesToBackend.inFlightSince.Store(noWriteInFlight)
	if idleTimeout <= 0 {
		return
	}
	watch.idleTimeout, watch.startedAt = idleTimeout, time.Now()
	watch.timerMu.Lock()
	defer watch.timerMu.Unlock()
	watch.timer = time.AfterFunc(idleTimeout, func() { watch.checkIdle(endIdle) })
}

func (watch *webSocketIdleWatch) stop() {
	watch.timerMu.Lock()
	defer watch.timerMu.Unlock()
	watch.stopped = true
	if watch.timer != nil {
		watch.timer.Stop()
	}
}

func (watch *webSocketIdleWatch) elapsed() int64 {
	return int64(time.Since(watch.startedAt))
}

func (watch *webSocketIdleWatch) checkIdle(endIdle func()) {
	idleSince := watch.lastForwardedAt.Load()
	// A write in flight began after the last byte forwarded: the WebSocket is idle only once it has blocked that long.
	if earliestWriteInFlightSince, isAWriteInFlight := watch.earliestWriteInFlightSince(); isAWriteInFlight {
		idleSince = earliestWriteInFlightSince
	}
	untilExpiry := idleSince + int64(watch.idleTimeout) - watch.elapsed()
	if untilExpiry <= 0 {
		endIdle()
		return
	}
	watch.timerMu.Lock()
	defer watch.timerMu.Unlock()
	if !watch.stopped {
		watch.timer.Reset(time.Duration(untilExpiry))
	}
}

func (watch *webSocketIdleWatch) earliestWriteInFlightSince() (int64, bool) {
	earliest, isAWriteInFlight := int64(0), false
	for _, writeInFlightSince := range []int64{watch.writesToClient.inFlightSince.Load(), watch.writesToBackend.inFlightSince.Load()} {
		if writeInFlightSince != noWriteInFlight && (!isAWriteInFlight || writeInFlightSince < earliest) {
			earliest, isAWriteInFlight = writeInFlightSince, true
		}
	}
	return earliest, isAWriteInFlight
}

// watchedWritesToClient is clientConn with every write told to the watch: when it starts, and the bytes it forwarded.
func (watch *webSocketIdleWatch) watchedWritesToClient(clientConn io.Writer) io.Writer {
	return idleWatchedWriter{to: clientConn, watch: watch, writes: &watch.writesToClient}
}

// watchedWritesToBackend is backendConn with every write told to the watch, as watchedWritesToClient.
func (watch *webSocketIdleWatch) watchedWritesToBackend(backendConn io.Writer) io.Writer {
	return idleWatchedWriter{to: backendConn, watch: watch, writes: &watch.writesToBackend}
}

type idleWatchedWriter struct {
	to     io.Writer
	watch  *webSocketIdleWatch
	writes *watchedWrites
}

func (w idleWatchedWriter) Write(bytesToForward []byte) (int, error) {
	w.writes.inFlightSince.Store(w.watch.elapsed())
	writtenCount, err := w.to.Write(bytesToForward)
	// Forwarded before no longer in flight: the watch never sees a write that just ended as neither.
	if writtenCount > 0 {
		w.watch.lastForwardedAt.Store(w.watch.elapsed())
	}
	w.writes.inFlightSince.Store(noWriteInFlight)
	return writtenCount, err
}
