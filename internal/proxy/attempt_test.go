package proxy

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/middleware"
	"github.com/aaydin-tr/divisor/pkg/config"
	middlewarePkg "github.com/aaydin-tr/divisor/pkg/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestAnAttemptReportsWhetherItEndedInAConnectionFailure(t *testing.T) {
	onBothStreamingValues(t, func(t *testing.T, streaming bool) {
		answering := newBackend(t, func(http.ResponseWriter, *http.Request) {})
		closingTheConnection := newBackend(t, func(w http.ResponseWriter, _ *http.Request) {
			connection, _, _ := w.(http.Hijacker).Hijack() //nolint:forcetypeassert
			_ = connection.Close()
		})
		hanging := newBackend(t, func(_ http.ResponseWriter, r *http.Request) { waitFor(r, t.Context().Done()) })
		dialTimingOutClient := newProxyClientTimingOutOn("127.0.0.1:1", streaming)
		dialTimingOutClient.proxy.DialTimeout = layerBackendDial(dialTimingOut, streaming)

		endedInConnectionFailureByBackend := map[string]struct {
			backend                  *testProxy
			endedInConnectionFailure bool
		}{
			"a refused dial":                    {newProxyClientTimingOutOn(refusedAddress(t), streaming), true},
			"a dial that timed out":             {dialTimingOutClient, true},
			"a response":                        {newProxyClientTimingOutOn(answering, streaming), false},
			"a connection the Backend closed":   {newProxyClientTimingOutOn(closingTheConnection, streaming), false},
			"a Backend outliving proxy_timeout": {newProxyClientTimingOutOn(hanging, streaming), false},
		}
		for name, test := range endedInConnectionFailureByBackend {
			t.Run(name, func(t *testing.T) {
				req, res := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
				defer fasthttp.ReleaseRequest(req)
				defer fasthttp.ReleaseResponse(res)
				req.SetRequestURI("http://" + test.backend.Addr + "/")
				req.Header.SetMethod(fasthttp.MethodPost)

				attempt := prepareAttempt(test.backend.ProxyClient, req, res)
				attempt.Forward()

				assert.Equal(t, test.endedInConnectionFailure, attempt.EndedInConnectionFailure())
			})
		}
	})
}

func observeApplicationLog(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, observed := observer.New(zapcore.InfoLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	return observed
}

func TestEachFailedAttemptLogsItsErrorInTheApplicationLog(t *testing.T) {
	const failedAttemptLine = "error when proxying the request: "
	answering := func(t *testing.T) IProxyClient {
		return newTestProxy(&config.Backend{Url: newBackend(t, func(http.ResponseWriter, *http.Request) {})}, nil, nil).ProxyClient
	}
	tests := []struct {
		name               string
		attempts           func(t *testing.T) (firstBackend IProxyClient, retryBackends []IProxyClient)
		proxyTimeout       time.Duration
		wantStatus         int
		wantFailedBackends int
	}{
		{"Retried, then answered", func(t *testing.T) (IProxyClient, []IProxyClient) {
			return refusedProxyClient(t), []IProxyClient{refusedProxyClient(t), answering(t)}
		}, 0, fasthttp.StatusOK, 2},
		{"every Attempt failed", func(t *testing.T) (IProxyClient, []IProxyClient) {
			return refusedProxyClient(t), []IProxyClient{refusedProxyClient(t), refusedProxyClient(t)}
		}, 0, fasthttp.StatusBadGateway, 3},
		{"no Retry", func(t *testing.T) (IProxyClient, []IProxyClient) {
			return refusedProxyClient(t), nil
		}, 0, fasthttp.StatusBadGateway, 1},
		{"the budget was spent before a Retry", func(t *testing.T) (IProxyClient, []IProxyClient) {
			return newSlowlyRefusedBackend(t, 50*time.Millisecond), []IProxyClient{answering(t)}
		}, 10 * time.Millisecond, fasthttp.StatusGatewayTimeout, 1},
	}
	answeringOnResponse := func(answer error) *middlewarePkg.Executor {
		return createTestExecutor([]middleware.Middleware{&mockMiddleware{
			onResponseFunc: func(mwCtx *middleware.Context, _ error) error {
				mwCtx.Response.SetStatusCode(fasthttp.StatusOK)
				return answer
			},
		}})
	}
	clientAnswerers := map[string]*middlewarePkg.Executor{
		"divisor answering":                         nil,
		"an OnResponse Middleware Short-circuiting": answeringOnResponse(middleware.ErrShortCircuit),
		"an OnResponse Middleware failing":          answeringOnResponse(errors.New("the Middleware failed")),
	}
	for answererName, middlewareExecutor := range clientAnswerers {
		for _, tt := range tests {
			t.Run(answererName+", "+tt.name, func(t *testing.T) {
				firstBackend, retryBackends := tt.attempts(t)
				attemptedBackends := append([]IProxyClient{firstBackend}, retryBackends...)
				observed := observeApplicationLog(t)

				ctx := accessLogRequestCtx("GET", "/")
				clientRequests := NewClientRequestHandler(ClientRequestPreparation{}, middlewareExecutor)
				_ = clientRequests.Serve(ctx, clientRequests.MakeClientIPTheRemoteAddress(ctx), firstBackend, forwardRetryingAt(tt.proxyTimeout, retryBackends...))

				if middlewareExecutor == nil {
					require.Equal(t, tt.wantStatus, ctx.Response.StatusCode())
				}
				lines := observed.FilterMessageSnippet(failedAttemptLine).All()
				require.Len(t, lines, tt.wantFailedBackends, "one line per failed Attempt")
				for attempt, line := range lines {
					assert.Equal(t, zapcore.InfoLevel, line.Level)
					assert.Contains(t, line.Message, attemptedBackends[attempt].Address(), "the Attempts' own errors, in Attempt order")
				}
			})
		}
	}
}
