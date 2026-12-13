package proxy

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"

	"github.com/valyala/fasthttp"
)

// HandedOverClientConnections counts the client connections a listener stack handed to WebSockets that have not
// ended: fasthttp stops counting a connection it hands over.
type HandedOverClientConnections struct {
	count atomic.Int32
	// switchedAwaitingTheTakeover holds each switched WebSocket by its client connection until fasthttp hands it over.
	switchedAwaitingTheTakeover sync.Map
}

func (c *HandedOverClientConnections) Count() int32 {
	return c.count.Load()
}

var errClientConnectionClosedBeforeTheTakeover = errors.New("fasthttp closed the client connection before handing it over")

// EndTheWebSocketOfAConnectionClosedBeforeTheTakeover is the fasthttp server's ConnState: fasthttp drops the hijack,
// and closes the connection, when its last flush or deadline reset before the hijack fails.
func (c *HandedOverClientConnections) EndTheWebSocketOfAConnectionClosedBeforeTheTakeover(clientConn net.Conn, state fasthttp.ConnState) {
	if state != fasthttp.StateClosed {
		return
	}
	if switched, awaiting := c.switchedAwaitingTheTakeover.LoadAndDelete(clientConn); awaiting {
		switched.(*webSocket).notCarried(errClientConnectionClosedBeforeTheTakeover)
	}
}
