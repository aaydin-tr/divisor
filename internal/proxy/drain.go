package proxy

import (
	"fmt"
	"io"
	"sync"

	"github.com/valyala/fasthttp"
)

// endedByTheDrain is an event stream or a WebSocket: the drain ends it instead of waiting for it.
type endedByTheDrain interface {
	// endBecauseTheDrainBegan ends it with the cause shutdown and returns once its Access log line is written.
	endBecauseTheDrainBegan()
}

// openEventStreamsAndWebSockets is what the drain ends: every event stream and WebSocket open, until it ends.
type openEventStreamsAndWebSockets struct {
	mu         sync.Mutex
	drainBegan bool
	open       map[endedByTheDrain]struct{}
}

// opened registers eventStreamOrWebSocket or, when the drain already began, ends it at once.
func (r *openEventStreamsAndWebSockets) opened(eventStreamOrWebSocket endedByTheDrain) {
	if !r.openUnlessTheDrainBegan(eventStreamOrWebSocket) {
		eventStreamOrWebSocket.endBecauseTheDrainBegan()
	}
}

// openUnlessTheDrainBegan registers eventStreamOrWebSocket and reports whether it did: once the drain began it
// registers nothing.
func (r *openEventStreamsAndWebSockets) openUnlessTheDrainBegan(eventStreamOrWebSocket endedByTheDrain) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drainBegan {
		return false
	}
	if r.open == nil {
		r.open = make(map[endedByTheDrain]struct{})
	}
	r.open[eventStreamOrWebSocket] = struct{}{}
	return true
}

// ended is called once eventStreamOrWebSocket ended, whatever the cause.
func (r *openEventStreamsAndWebSockets) ended(eventStreamOrWebSocket endedByTheDrain) {
	r.mu.Lock()
	delete(r.open, eventStreamOrWebSocket)
	r.mu.Unlock()
}

func (r *openEventStreamsAndWebSockets) beginDrain() {
	r.mu.Lock()
	r.drainBegan = true
	openWhenTheDrainBegan := make([]endedByTheDrain, 0, len(r.open))
	for eventStreamOrWebSocket := range r.open {
		openWhenTheDrainBegan = append(openWhenTheDrainBegan, eventStreamOrWebSocket)
	}
	r.mu.Unlock()
	// Unlocked: each one's end calls ended. Together: Go's TLS gives the close_notify of each closing client
	// connection up to 5 seconds.
	var ends sync.WaitGroup
	for _, eventStreamOrWebSocket := range openWhenTheDrainBegan {
		ends.Go(eventStreamOrWebSocket.endBecauseTheDrainBegan)
	}
	ends.Wait()
}

// BeginDrain ends every open event stream and WebSocket with the cause shutdown, returning once their Access log lines
// are written; from then on an event stream is cut as it opens and a handshake's 101 becomes a 503.
func (c *ClientRequestHandler) BeginDrain() {
	c.openEventStreamsAndWebSockets.beginDrain()
}

// errCutByTheDrain ends an event stream the drain cut: the client never sees a clean end. fasthttp logs the error
// that ends a connection unless it reads like a dropped one, as this does.
var errCutByTheDrain = fmt.Errorf("the drain cut the event stream: %w", io.ErrUnexpectedEOF)

func (s *streamedBody) endBecauseTheDrainBegan() {
	s.endWith(streamEndShutdown, errCutByTheDrain) //nolint:errcheck
}

const webSocketEndShutdown webSocketEndCause = "shutdown"

const shuttingDownMessage = `{"message":"shutting down"}`

// webSocketDrainRegistration is what the drain needs of a WebSocket from its switch to its end.
type webSocketDrainRegistration struct {
	registeredIn *openEventStreamsAndWebSockets
	// endSetUp closes once the handshake's Serve has set up the WebSocket's end, its Access log line included.
	endSetUp    chan struct{}
	endReported chan struct{}
}

// switchUnlessTheDrainBegan registers a WebSocket in the same step that decides its switch, so the drain either ends
// it or finds the handshake refused: once the drain began, a 101 becomes a 503 and its Backend connection closes.
func (c *ClientRequestHandler) switchUnlessTheDrainBegan(switchingWebSocket *webSocket, res *fasthttp.Response) {
	if res.StatusCode() == fasthttp.StatusSwitchingProtocols {
		switchingWebSocket.drainRegistration = webSocketDrainRegistration{registeredIn: &c.openEventStreamsAndWebSockets,
			endSetUp: make(chan struct{}), endReported: make(chan struct{})}
		if !c.openEventStreamsAndWebSockets.openUnlessTheDrainBegan(switchingWebSocket) {
			switchingWebSocket.closeBeforeTheSwitch()
			refuseBecauseTheDrainBegan(res)
			return
		}
	}
	switchOrCloseBeforeTheSwitch(switchingWebSocket, res)
}

// refuseBecauseTheDrainBegan answers a handshake 503, which a WebSocket client takes as a reason to reconnect elsewhere.
func refuseBecauseTheDrainBegan(res *fasthttp.Response) {
	res.Reset()
	res.SetStatusCode(fasthttp.StatusServiceUnavailable)
	res.SetConnectionClose()
	res.Header.Set("Content-Type", "application/json")
	res.SetBodyString(shuttingDownMessage)
}

// completeDrainRegistration runs once a client request's Access log line is set up, last in Serve: an event stream
// registers, and a WebSocket's registration, begun at its switch, completes.
func (c *ClientRequestHandler) completeDrainRegistration(res *fasthttp.Response) {
	if stream, isStreamed := streamedBodyOf(res); isStreamed && stream.isEventStream {
		stream.endsAtTheDrain = &c.openEventStreamsAndWebSockets
		c.openEventStreamsAndWebSockets.opened(stream)
	}
	if switchedWebSocket, isSwitch := webSocketOf(res); isSwitch && switchedWebSocket.drainRegistration.endSetUp != nil {
		close(switchedWebSocket.drainRegistration.endSetUp)
	}
}

// endBecauseTheDrainBegan reports the end itself when no listener stack has taken the WebSocket over: none will once
// it ended.
func (w *webSocket) endBecauseTheDrainBegan() {
	w.endWith(webSocketEndShutdown, nil)
	<-w.drainRegistration.endSetUp
	if !w.carriedByAListenerStack() {
		w.reportEnd()
	}
	<-w.drainRegistration.endReported
}

func (w *webSocket) carriedByAListenerStack() bool {
	w.clientConnMu.Lock()
	defer w.clientConnMu.Unlock()
	return w.clientConn != nil
}

func (w *webSocket) leaveTheDrainReportingTheEnd() {
	if w.drainRegistration.registeredIn != nil {
		w.drainRegistration.registeredIn.ended(w)
		close(w.drainRegistration.endReported)
	}
}
