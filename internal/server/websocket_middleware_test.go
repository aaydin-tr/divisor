package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handshakeMiddleware tells the Backend, through request headers, what OnRequest read, and the client, through
// X-On-Response, what OnResponse read; its config's on_request and on_response name what each hook then does.
const handshakeMiddleware = `
package handshake

import (
	"errors"
	"fmt"

	"github.com/aaydin-tr/divisor/middleware"
)

type HandshakeMiddleware struct {
	onRequest  string
	onResponse string
}

func New(config map[string]any) middleware.Middleware {
	onRequest, _ := config["on_request"].(string)
	onResponse, _ := config["on_response"].(string)
	return &HandshakeMiddleware{onRequest: onRequest, onResponse: onResponse}
}

func (m *HandshakeMiddleware) OnRequest(ctx *middleware.Context) error {
	ctx.Request.Header.Set("X-Upgrade-At-OnRequest", string(ctx.Request.Header.Peek("Upgrade")))
	ctx.Request.Header.Set("X-Connection-At-OnRequest", string(ctx.Request.Header.Peek("Connection")))
	switch m.onRequest {
	case "short-circuit":
		ctx.SetStatusCode(401)
		ctx.SetBodyString("who are you?")
		return middleware.ErrShortCircuit
	case "fail":
		return errors.New("OnRequest failed")
	case "delete the upgrade headers":
		ctx.Request.Header.Del("Connection")
		ctx.Request.Header.Del("Upgrade")
	case "ask for another upgrade":
		ctx.Request.Header.Set("Connection", "close")
		ctx.Request.Header.Set("Upgrade", "h2c")
	case "ask for a websocket":
		ctx.Request.Header.Set("Connection", "Upgrade")
		ctx.Request.Header.Set("Upgrade", "websocket")
	}
	return nil
}

func (m *HandshakeMiddleware) OnResponse(ctx *middleware.Context, err error) error {
	ctx.Response.Header.Add("X-On-Response", fmt.Sprintf("status=%d upgrade=%s body=%d err=%v",
		ctx.Response.StatusCode(), ctx.Response.Header.Peek("Upgrade"), len(ctx.Response.Body()), err))
	switch m.onResponse {
	case "change the 101":
		ctx.Response.Header.Set("Sec-WebSocket-Protocol", "superchat")
		ctx.Response.SetBodyString("a body the switch drops")
	case "short-circuit":
		ctx.Response.Reset()
		ctx.SetStatusCode(403)
		ctx.SetBodyString("vetoed")
		return middleware.ErrShortCircuit
	case "fail":
		return errors.New("OnResponse failed")
	case "answer 403":
		ctx.SetStatusCode(403)
		ctx.SetBodyString("no longer a switch")
	}
	return nil
}
`

// middlewareExecutorOf runs the config's Middlewares, as main does; nil without any.
func middlewareExecutorOf(t *testing.T, cfg *config.Config) *middleware.Executor {
	t.Helper()
	executor, err := middleware.NewExecutor(cfg.Middlewares)
	require.NoError(t, err)
	return executor
}

func withHandshakeMiddleware(onRequest, onResponse string) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.Middlewares = []config.Middleware{{Name: "handshake", Code: handshakeMiddleware,
			Config: map[string]any{"on_request": onRequest, "on_response": onResponse}}}
	}
}

func TestOnRequestSeesTheHandshake(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, withHandshakeMiddleware("", ""), backend.address())

		client := divisor.sendRequest(t, webSocketHandshake())
		backendSide := backend.receiveRequest(t)
		assert.Equal(t, "websocket", backendSide.request.Header.Get("X-Upgrade-At-OnRequest"))
		assert.Equal(t, "Upgrade", backendSide.request.Header.Get("X-Connection-At-OnRequest"))
		backendSide.write(t, switchingProtocolsToWebSocket)

		require.Equal(t, http.StatusSwitchingProtocols, client.readResponse(t).StatusCode)
		requireCarriesBytesBothWays(t, client, backendSide)
	})
}

func TestAnOnRequestMiddlewareCannotMakeAnOrdinaryRequestAHandshake(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, withHandshakeMiddleware("ask for a websocket", ""), backend.address())

		client := divisor.sendRequest(t, "GET /chat HTTP/1.1\r\nHost: "+webSocketHandshakeHost+"\r\n\r\n")
		backendSide := backend.receiveRequest(t)
		assert.Empty(t, backendSide.request.Header.Values("Upgrade"))
		backendSide.write(t, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nplain")

		answer := client.readResponse(t)
		assert.Equal(t, http.StatusOK, answer.StatusCode)
		assert.Equal(t, "plain", readBody(t, answer))
	})
}

func TestAnOnRequestMiddlewareRefusesAHandshakeBeforeTheBackendIsAsked(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, tc := range []struct {
			onRequest      string
			expectedStatus int
		}{
			{"short-circuit", http.StatusUnauthorized},
			{"fail", http.StatusInternalServerError},
		} {
			t.Run(tc.onRequest, func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, withHandshakeMiddleware(tc.onRequest, ""), backend.address())
				proxyClient := divisor.proxyClientOf(t, backend.address())
				proxyClient.ExpireRecentResponseTime()
				require.True(t, proxyClient.ClaimTrialRequest())

				refused := divisor.sendRequest(t, webSocketHandshake()).readResponse(t)
				assert.Equal(t, tc.expectedStatus, refused.StatusCode)
				assert.Empty(t, refused.Header.Values("X-On-Response"), "no OnResponse runs")
				if tc.onRequest == "short-circuit" {
					assert.Equal(t, "who are you?", readBody(t, refused))
				}
				backend.requireNoConnection(t)
				assert.True(t, proxyClient.ClaimTrialRequest(), "the claimed Trial request was handed back")
				assert.Equal(t, 0, proxyClient.PendingRequests())
			})
		}
	})
}

func TestTheBackendReceivesTheUpgradeHeadersWhateverOnRequestDidToThem(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, onRequest := range []string{"delete the upgrade headers", "ask for another upgrade"} {
			t.Run(onRequest, func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, withHandshakeMiddleware(onRequest, ""), backend.address())

				client := divisor.sendRequest(t, webSocketHandshake())
				backendSide := backend.receiveRequest(t)
				assert.Equal(t, []string{"Upgrade"}, backendSide.request.Header.Values("Connection"))
				assert.Equal(t, []string{"websocket"}, backendSide.request.Header.Values("Upgrade"))
				backendSide.write(t, switchingProtocolsToWebSocket)

				require.Equal(t, http.StatusSwitchingProtocols, client.readResponse(t).StatusCode)
				requireCarriesBytesBothWays(t, client, backendSide)
			})
		}
	})
}

func TestOnResponseRunsOnceOnTheBackends101AndItsHeaderChangesReachTheClient(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		backend := startRawBackend(t)
		divisor := startDivisorInFrontOf(t, stack, withHandshakeMiddleware("", "change the 101"), backend.address())

		client := divisor.sendRequest(t, webSocketHandshake())
		backendSide := backend.receiveRequest(t)
		backendSide.write(t, switchingProtocolsToWebSocket+"sent behind the 101")

		switched := client.readResponse(t)
		assert.Equal(t, http.StatusSwitchingProtocols, switched.StatusCode)
		assert.Equal(t, []string{"status=101 upgrade=websocket body=0 err=<nil>"}, switched.Header.Values("X-On-Response"))
		assert.Equal(t, "superchat", switched.Header.Get("Sec-WebSocket-Protocol"))
		assert.Equal(t, "sent behind the 101", client.readExactly(t, len("sent behind the 101")), "the body OnResponse set is dropped")
		requireCarriesBytesBothWays(t, client, backendSide)
	})
}

func TestAnOnResponseMiddlewareThatLeavesNo101PreventsTheSwitch(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, tc := range []struct {
			onResponse     string
			expectedStatus int
			expectedBody   string
		}{
			{"short-circuit", http.StatusForbidden, "vetoed"},
			{"answer 403", http.StatusForbidden, "no longer a switch"},
			{"fail", http.StatusInternalServerError, `{"message":"internal server error"}`},
		} {
			t.Run(tc.onResponse, func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, withHandshakeMiddleware("", tc.onResponse), backend.address())

				client := divisor.sendRequest(t, webSocketHandshake())
				backendSide := backend.receiveRequest(t)
				backendSide.write(t, switchingProtocolsToWebSocket)

				answer := client.readResponse(t)
				assert.Equal(t, tc.expectedStatus, answer.StatusCode)
				assert.Empty(t, answer.Header.Values("Upgrade"))
				assert.Equal(t, tc.expectedBody, readBody(t, answer))
				backendSide.requireClosedByDivisor(t)
				assert.Equal(t, 0, divisor.proxyClientOf(t, backend.address()).PendingRequests())
			})
		}
	})
}

func TestOnResponseRunsOnARefusedHandshakeAsOnAnyResponse(t *testing.T) {
	onEveryListenerStackCarryingAHandshake(t, func(t *testing.T, stack listenerStack) {
		for _, tc := range []struct {
			name               string
			backendAnswer      string
			expectedStatus     int
			expectedOnResponse string
		}{
			{"another status", "HTTP/1.1 403 Forbidden\r\nContent-Length: 7\r\n\r\nnot you", http.StatusForbidden,
				"status=403 upgrade= body=7 err=<nil>"},
			{"a switch to another protocol", "HTTP/1.1 101 Switching Protocols\r\nUpgrade: h2c\r\nConnection: Upgrade\r\n\r\n",
				http.StatusBadGateway, "status=200 upgrade= body=0 err=the Backend answered a WebSocket handshake with 101 to a protocol other than websocket"},
			{"no answer past proxy_timeout", "", http.StatusGatewayTimeout, "status=200 upgrade= body=0 err=fasthttp: timeout"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				backend := startRawBackend(t)
				divisor := startDivisorInFrontOf(t, stack, func(cfg *config.Config) {
					withHandshakeMiddleware("", "")(cfg)
					cfg.Server.ProxyTimeout = 200 * time.Millisecond
				}, backend.address())

				client := divisor.sendRequest(t, webSocketHandshake())
				backend.receiveRequest(t).write(t, tc.backendAnswer)

				answer := client.readResponse(t)
				assert.Equal(t, tc.expectedStatus, answer.StatusCode)
				assert.Equal(t, []string{tc.expectedOnResponse}, answer.Header.Values("X-On-Response"))
			})
		}
	})
}
