package proxy

import (
	"bufio"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireCutWithin reads what is left of a stream's body: the client must see it cut (HTTP/1.1 closes without the
// terminating chunk, HTTP/2 resets the stream), never a clean end.
func requireCutWithin(t *testing.T, limit time.Duration, body io.Reader) {
	t.Helper()
	_, err := within(t, limit, func() ([]byte, error) { return io.ReadAll(body) })
	require.Error(t, err)
	assert.NotErrorIs(t, err, io.EOF, "the client must see the stream cut, not a clean end")
}

func TestTheDrainCutsAnOpenEventStream(t *testing.T) {
	const forwardedFrame = "data: 0\n"
	const openFor = 150 * time.Millisecond
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		accessLog := observeAccessLog(t)
		applicationLog := observeDebugLog(t)
		backendAddr, backendStreamClosed := newOpenEventStreamBackend(t)
		p := newStreamingProxyClient(backendAddr)

		body := bufio.NewReader(getWithin(t, startFrontend(t, p)).Body)
		assert.Equal(t, forwardedFrame, readFrameWithin(t, body))
		time.Sleep(openFor)

		p.clientRequests.BeginDrain()

		lines := accessLogLinesFor(accessLog, backendAddr)
		require.Len(t, lines, 1, "the drain returns once the stream's Access log line is written")
		fields := lines[0].ContextMap()
		assert.Equal(t, int64(http.StatusOK), fields["status"])
		assert.GreaterOrEqual(t, fields["duration_ms"], float64(openFor.Milliseconds()))
		assert.Equal(t, int64(len(forwardedFrame)), fields["bytes_out"])
		assert.Zero(t, p.PendingRequests())

		requireCutWithin(t, time.Second, body)
		requireClosedWithin(t, backendStreamClosed, "the Backend stream the drain cut")
		requireStreamEndLogged(t, applicationLog, backendAddr, "shutdown")
	})
}

func TestTheDrainLeavesAStreamOfAnotherTypeRunning(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		accessLog := observeAccessLog(t)
		releaseLastFrame := make(chan struct{})
		backendAddr := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			writeFrame(w, "part-1\n")
			if waitFor(r, releaseLastFrame) {
				writeFrame(w, "part-2\n")
			}
		})
		p := newStreamingProxyClient(backendAddr)

		body := bufio.NewReader(getWithin(t, startFrontend(t, p)).Body)
		assert.Equal(t, "part-1\n", readFrameWithin(t, body))

		p.clientRequests.BeginDrain()
		assert.Empty(t, accessLogLinesFor(accessLog, backendAddr), "a download is not cut")
		assert.Equal(t, 1, p.PendingRequests())

		close(releaseLastFrame)
		rest, err := within(t, waitLimit, func() ([]byte, error) { return io.ReadAll(body) })
		require.NoError(t, err)
		assert.Equal(t, "part-2\n", string(rest))
		fields := requireAccessLoggedOnce(t, accessLog, backendAddr)
		assert.Equal(t, int64(len("part-1\npart-2\n")), fields["bytes_out"])
	})
}

// An EventSource client reconnects after its stream is cut; one answered with an error status may not.
func TestAnEventStreamOpeningAfterTheDrainBeganIsCutAsItOpens(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		accessLog := observeAccessLog(t)
		applicationLog := observeDebugLog(t)
		backendAddr, backendStreamClosed := newOpenEventStreamBackend(t)
		p := newStreamingProxyClient(backendAddr)
		f := startFrontend(t, p)

		p.clientRequests.BeginDrain()
		res := getWithin(t, f)

		assert.Equal(t, http.StatusOK, res.StatusCode)
		assert.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
		requireCutWithin(t, time.Second, res.Body)
		requireClosedWithin(t, backendStreamClosed, "the Backend stream of an event stream opening during the drain")
		fields := requireAccessLoggedOnce(t, accessLog, backendAddr)
		assert.Equal(t, int64(http.StatusOK), fields["status"])
		assert.Equal(t, int64(0), fields["bytes_out"])
		requireStreamEndLogged(t, applicationLog, backendAddr, "shutdown")
		assert.Eventually(t, func() bool { return p.PendingRequests() == 0 }, waitLimit, 10*time.Millisecond)
	})
}

func TestTheDrainWithNothingOpenOrBegunTwiceIsHarmless(t *testing.T) {
	onEveryListenerStack(t, func(t *testing.T, startFrontend func(*testing.T, *testProxy) frontend) {
		accessLog := observeAccessLog(t)
		backendAddr, _ := newOpenEventStreamBackend(t)
		p := newStreamingProxyClient(backendAddr)
		f := startFrontend(t, p)

		p.clientRequests.BeginDrain()
		body := getWithin(t, f).Body
		p.clientRequests.BeginDrain()

		requireCutWithin(t, time.Second, body)
		requireAccessLoggedOnce(t, accessLog, backendAddr)
	})
}
