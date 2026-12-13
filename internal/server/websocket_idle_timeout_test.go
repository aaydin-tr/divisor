package server

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const shortWebSocketIdleTimeout = 300 * time.Millisecond

func withWebSocketIdleTimeout(idleTimeout time.Duration) func(*config.Config) {
	return func(cfg *config.Config) { cfg.Server.WebSocketIdleTimeout = idleTimeout }
}

func TestASilentWebSocketIsClosedOnBothSidesAtTheIdleTimeout(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, withWebSocketIdleTimeout(shortWebSocketIdleTimeout), backend.address())
		client, backendSide := divisor.openWebSocket(t, backend)
		switchedAt := time.Now()

		client.requireClosedByDivisor(t)
		backendSide.requireClosedByDivisor(t)
		// The idle clock starts at the switch, a moment before the client reads its 101.
		assert.GreaterOrEqual(t, time.Since(switchedAt), shortWebSocketIdleTimeout*3/4)
		closedLine := divisor.requireOneWebSocketClosedLine(t, backend.address())
		assert.Equal(t, "idle timeout", closedLine["cause"])
		assert.NotContains(t, closedLine, "error", "an idle timeout is no failure")
	})
}

// passBytesEvery sends message from sender every interval for duration, each one read in full on receiver before the
// next is sent.
func passBytesEvery(t *testing.T, sender net.Conn, receiver io.Reader, message string, interval, duration time.Duration) {
	t.Helper()
	for passedUntil := time.Now().Add(duration); time.Now().Before(passedUntil); time.Sleep(interval) {
		_, err := sender.Write([]byte(message))
		require.NoError(t, err)
		require.Equal(t, message, readExactly(t, receiver, len(message)))
	}
}

func discardEverythingFrom(reader io.Reader) {
	go func() { _, _ = io.Copy(io.Discard, reader) }()
}

func TestBytesInOneDirectionAloneKeepAWebSocketOpenPastSeveralIdleTimeouts(t *testing.T) {
	for _, direction := range []string{"client to Backend", "Backend to client"} {
		t.Run(direction, func(t *testing.T) {
			onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, withWebSocketIdleTimeout(shortWebSocketIdleTimeout), backend.address())
				client, backendSide := divisor.openWebSocket(t, backend)

				if direction == "client to Backend" {
					passBytesEvery(t, client.conn, backendSide.reader, "ping", shortWebSocketIdleTimeout/4, 4*shortWebSocketIdleTimeout)
				} else {
					passBytesEvery(t, backendSide.conn, client.reader, "ping", shortWebSocketIdleTimeout/4, 4*shortWebSocketIdleTimeout)
				}

				requireCarriesBytesBothWays(t, client, backendSide)
				assert.Empty(t, divisor.applicationLog.FilterMessage("WebSocket closed").All())
			})
		})
	}
}

func TestAWriteBlockedForTheIdleTimeoutEndsTheWebSocketWhileTheOtherDirectionStillCarriesBytes(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, withWebSocketIdleTimeout(shortWebSocketIdleTimeout), backend.address())
		client, backendSide := divisor.openWebSocket(t, backend)
		discardEverythingFrom(backendSide.reader)

		floodStopped := make(chan error, 1)
		go func() {
			flood := []byte(strings.Repeat("flood ", 8*1024))
			for {
				if _, err := backendSide.conn.Write(flood); err != nil {
					floodStopped <- err
					return
				}
			}
		}()
		pingsStopped := make(chan struct{})
		go func() {
			defer close(pingsStopped)
			for {
				if _, err := client.conn.Write([]byte("ping")); err != nil {
					return
				}
				time.Sleep(shortWebSocketIdleTimeout / 4)
			}
		}()

		// The client reads nothing, so divisor's writes to it block once the buffers between them are full.
		floodErr := receiveWithin(t, floodStopped, "the Backend's flood to end with its connection")
		backendConnectionClosedAt := time.Now()
		var netErr net.Error
		assert.False(t, errors.As(floodErr, &netErr) && netErr.Timeout(), "divisor kept the Backend connection open: %v", floodErr)
		closedLine := divisor.requireOneWebSocketClosedLine(t, backend.address())
		assert.Equal(t, "idle timeout", closedLine["cause"])
		assert.Less(t, time.Since(backendConnectionClosedAt), time.Second, "closing the client connection waited on the client that stopped reading")
		receiveWithin(t, pingsStopped, "the client's pings to fail on its closed connection")
	})
}

// The server's timeouts are for requests: once switched, only the WebSocket idle timeout applies.
func TestTheServersReadWriteAndIdleTimeoutsNeverEndAWebSocket(t *testing.T) {
	const serverTimeout = 50 * time.Millisecond
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) {
			cfg.Server.ReadTimeout = serverTimeout
			cfg.Server.WriteTimeout = serverTimeout
			cfg.Server.IdleTimeout = serverTimeout
			cfg.Server.WebSocketIdleTimeout = time.Minute
		}, backend.address())
		client, backendSide := divisor.openWebSocket(t, backend)

		time.Sleep(6 * serverTimeout)
		requireCarriesBytesBothWays(t, client, backendSide)

		passBytesEvery(t, backendSide.conn, client.reader, "data", serverTimeout/2, 5*serverTimeout)
		passBytesEvery(t, client.conn, backendSide.reader, "data", serverTimeout/2, 5*serverTimeout)
		requireCarriesBytesBothWays(t, client, backendSide)
		assert.Empty(t, divisor.applicationLog.FilterMessage("WebSocket closed").All())
	})
}
