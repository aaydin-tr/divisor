package proxy

import (
	"time"

	"github.com/aaydin-tr/divisor/pkg/logger"
)

// logAccessAtEnd writes the handshake's Access log line when the WebSocket ends, so the line covers its whole life and
// the bytes it carried each way. Call it before the listener stack takes the client connection over.
func (w *webSocket) logAccessAtEnd(handshakeAccessLog *logger.AccessLogEntry, handshakeStartedAt time.Time) {
	accessLog := *handshakeAccessLog
	webSocketEnded := w.onEnd
	w.onEnd = func(end webSocketEnd) {
		accessLog.Duration = time.Since(handshakeStartedAt)
		accessLog.BytesOut = int(end.bytesToClient)
		webSocketEnded(end)
		logger.LogWebSocketAccess(&accessLog, end.bytesToBackend)
	}
}
