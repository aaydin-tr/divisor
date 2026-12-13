package proxy

import (
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

type slowWriter struct {
	writeTakes time.Duration
}

func (w slowWriter) Write(bytesToForward []byte) (int, error) {
	time.Sleep(w.writeTakes)
	return len(bytesToForward), nil
}

type writerBlockedUntil struct {
	peerReads <-chan struct{}
}

func (w writerBlockedUntil) Write(bytesToForward []byte) (int, error) {
	<-w.peerReads
	return len(bytesToForward), nil
}

func TestAWriteThatStartsJustBeforeTheIdleTimeoutDoesNotEndTheWebSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idleTimeout = time.Second
		var watch webSocketIdleWatch
		var endedAfter atomic.Int64
		startedAt := time.Now()
		watch.start(idleTimeout, func() { endedAfter.Store(int64(time.Since(startedAt))) })
		defer watch.stop()
		toClient := watch.watchedWritesToClient(slowWriter{writeTakes: 200 * time.Millisecond})

		time.Sleep(idleTimeout - time.Millisecond)
		_, err := toClient.Write([]byte("a frame that arrived before the idle timeout"))
		assert.NoError(t, err)
		synctest.Wait()
		assert.Zero(t, endedAfter.Load(), "the write began before the idle timeout and was not blocked that long")

		time.Sleep(2 * idleTimeout)
		synctest.Wait()
		assert.Equal(t, int64(idleTimeout-time.Millisecond+200*time.Millisecond+idleTimeout), endedAfter.Load(),
			"the idle timeout counts from the end of the last write that forwarded a byte")
	})
}

func TestAWriteBlockedForTheIdleTimeoutEndsTheWebSocketWhileTheOtherDirectionCarriesBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idleTimeout = time.Second
		var watch webSocketIdleWatch
		var endedAfter atomic.Int64
		startedAt := time.Now()
		watch.start(idleTimeout, func() { endedAfter.Store(int64(time.Since(startedAt))) })
		defer watch.stop()
		clientReads := make(chan struct{})
		blockedToClient := watch.watchedWritesToClient(writerBlockedUntil{clientReads})
		toBackend := watch.watchedWritesToBackend(io.Discard)

		go blockedToClient.Write([]byte("a frame the client never reads")) //nolint:errcheck
		for range 30 {
			time.Sleep(100 * time.Millisecond)
			_, _ = toBackend.Write([]byte("ping"))
		}
		synctest.Wait()
		assert.Equal(t, int64(idleTimeout), endedAfter.Load(), "a write blocked for the idle timeout ends it")
		close(clientReads)
	})
}
