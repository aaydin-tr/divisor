package server

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	eventStreamPath = "/events"
	downloadPath    = "/download"
	floodingPath    = "/flooding-events"
)

// streamsBackend serves an event stream that stays open until divisor closes it, a download without a declared
// length that finishes once released, an event stream sent as fast as divisor takes it, and a WebSocket.
type streamsBackend struct {
	*httptest.Server
	releaseDownload chan struct{}
}

func startStreamsBackend(t *testing.T) *streamsBackend {
	t.Helper()
	backend := &streamsBackend{releaseDownload: make(chan struct{})}
	backend.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case eventStreamPath:
			w.Header().Set("Content-Type", "text/event-stream")
			writeAndFlush(w, "data: 0\n")
			<-r.Context().Done()
		case downloadPath:
			w.Header().Set("Content-Type", "application/octet-stream")
			writeAndFlush(w, "part-1\n")
			select {
			case <-backend.releaseDownload:
				writeAndFlush(w, "part-2\n")
			case <-r.Context().Done():
			}
		case floodingPath:
			w.Header().Set("Content-Type", "text/event-stream")
			event := bytes.Repeat([]byte("data: x\n"), 4<<10)
			for r.Context().Err() == nil {
				if _, err := w.Write(event); err != nil {
					return
				}
			}
		case webSocketPath:
			answerWithAWebSocketHeldOpenUntilDivisorClosesIt(w)
		}
	}))
	backend.Config.BaseContext = func(net.Listener) context.Context { return t.Context() }
	backend.Start()
	t.Cleanup(func() {
		backend.CloseClientConnections()
		backend.Close()
	})
	return backend
}

func writeAndFlush(w http.ResponseWriter, data string) {
	_, _ = io.WriteString(w, data)
	w.(http.Flusher).Flush()
}

type streamingDivisor struct {
	server   Server
	balancer core.LoadBalancer
	address  string
}

func startStreamingDivisor(t *testing.T, stack listenerStack, backendURL string) streamingDivisor {
	t.Helper()
	cfg := stack.newConfig(t)
	cfg.Backends = []config.Backend{{Url: backendURL}}
	cfg.Server.Streaming = true
	require.NoError(t, cfg.PrepareConfig())

	balancer := core.NewBalancer(cfg, nil, proxy.NewProxyClient)
	require.NotNil(t, balancer)
	t.Cleanup(func() { _ = balancer.Shutdown() })

	ln := localListener(t)
	srv, _, err := Start(cfg, balancer, ln, getCertificateFor(t, cfg))
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return streamingDivisor{server: srv, balancer: balancer, address: ln.Addr().String()}
}

// shutDown takes Graceful shutdown's steps: the drain begins, then the server stops.
func (d streamingDivisor) shutDown(timeout time.Duration) <-chan error {
	shutdownReturned := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		d.balancer.BeginDrain()
		shutdownReturned <- d.server.Shutdown(ctx)
	}()
	return shutdownReturned
}

func openStream(t *testing.T, client *http.Client, url string) *bufio.Reader {
	t.Helper()
	res, err := client.Get(url) //nolint:noctx
	require.NoError(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })
	require.Equal(t, http.StatusOK, res.StatusCode)
	return bufio.NewReader(res.Body)
}

func readLineWithin(t *testing.T, body *bufio.Reader) string {
	t.Helper()
	return receiveWithin(t, readAsync(func() (string, error) { return body.ReadString('\n') }), "a line of the stream").value
}

type readResult[T any] struct {
	value T
	err   error
}

func readAsync[T any](read func() (T, error)) <-chan readResult[T] {
	result := make(chan readResult[T], 1)
	go func() {
		value, err := read()
		result <- readResult[T]{value, err}
	}()
	return result
}

const drainedPromptly = 2 * time.Second

func TestShutdownCutsAnOpenEventStreamAndLetsADownloadFinish(t *testing.T) {
	for _, tc := range []struct {
		stack  listenerStack
		client clientProtocol
	}{
		{fasthttpStack, http1Client},
		{fasthttpOverTLSStack, http1Client},
		{netHttpStack, http1Client},
		{netHttpStack, http2Client},
	} {
		t.Run(tc.stack.name+" with "+tc.client.name, func(t *testing.T) {
			backend := startStreamsBackend(t)
			divisor := startStreamingDivisor(t, tc.stack, backend.URL)
			client := newClientSpeaking(tc.client.enable)
			t.Cleanup(client.CloseIdleConnections)

			eventStream := openStream(t, client, tc.stack.url(divisor.address)+eventStreamPath)
			assert.Equal(t, "data: 0\n", readLineWithin(t, eventStream))
			download := openStream(t, client, tc.stack.url(divisor.address)+downloadPath)
			assert.Equal(t, "part-1\n", readLineWithin(t, download))

			shutdownReturned := divisor.shutDown(30 * time.Second)
			cut := receiveWithin(t, readAsync(func() ([]byte, error) { return io.ReadAll(eventStream) }), "the event stream's end")
			require.Error(t, cut.err)
			assert.NotErrorIs(t, cut.err, io.EOF, "the client must see the event stream cut, not a clean end")

			select {
			case err := <-shutdownReturned:
				t.Fatalf("shutdown returned (%v) while the download was still open", err)
			case <-time.After(200 * time.Millisecond):
			}
			close(backend.releaseDownload)
			rest := receiveWithin(t, readAsync(func() ([]byte, error) { return io.ReadAll(download) }), "the download's end")
			require.NoError(t, rest.err)
			assert.Equal(t, "part-2\n", string(rest.value))

			select {
			case err := <-shutdownReturned:
				require.NoError(t, err)
			case <-time.After(drainedPromptly):
				t.Fatal("shutdown did not return once the download finished")
			}
		})
	}
}

// Go's TLS sends close_notify as it closes a connection and gives that write 5 seconds, which a client that stopped
// reading uses up.
const drainedPromptlyPastAClientThatStoppedReading = 10 * time.Second

// A client that stops reading blocks divisor's write to it; the drain must not wait for stream_idle_timeout.
func TestShutdownCutsTheEventStreamOfAClientThatStoppedReading(t *testing.T) {
	for _, stack := range everyListenerStack {
		t.Run(stack.name, func(t *testing.T) {
			backend := startStreamsBackend(t)
			divisor := startStreamingDivisor(t, stack, backend.URL)
			conn := dialClient(t, stack, divisor.address)
			_, err := io.WriteString(conn, "GET "+floodingPath+" HTTP/1.1\r\nHost: divisor\r\n\r\n")
			require.NoError(t, err)
			res, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, res.StatusCode)
			time.Sleep(300 * time.Millisecond) // lets the buffers between divisor and the client fill

			select {
			case err := <-divisor.shutDown(30 * time.Second):
				require.NoError(t, err)
			case <-time.After(drainedPromptlyPastAClientThatStoppedReading):
				t.Fatal("shutdown waited for a client that stopped reading")
			}
		})
	}
}
