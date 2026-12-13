# Middleware

A **Middleware** is a Go snippet, declared in the config file, that runs
before and after divisor proxies a request and may rewrite the request or the
response. Divisor interprets it with [Yaegi](https://github.com/traefik/yaegi)
at startup, so there is nothing to compile or rebuild.

Middleware runs for every request divisor forwards to a Backend, on both the
HTTP/1.1 and the HTTP/2 listener. It does not run for requests divisor answers
before a Backend is picked: the `503` when no Backend is Alive, the `413` for a
body over `server.max_request_body_size`, or a malformed request.

The chain walked through on this page is a complete, tested config:
[`examples/middleware-chain.config.yaml`](../examples/middleware-chain.config.yaml).

## Writing a Middleware

A Middleware is one Go file with:

- any package name;
- a constructor with exactly this signature:
  `func New(config map[string]any) middleware.Middleware`;
- a type implementing the two hooks of
  [`middleware.Middleware`](../middleware/middleware.go):

  ```go
  type Middleware interface {
      OnRequest(ctx *Context) error
      OnResponse(ctx *Context, err error) error
  }
  ```

It may import the Go standard library and
`github.com/aaydin-tr/divisor/middleware`, nothing else. `fasthttp` itself
cannot be imported, but you do not need it: `middleware.Context` embeds
fasthttp's [`*RequestCtx`](https://pkg.go.dev/github.com/valyala/fasthttp#RequestCtx),
so `ctx.Request`, `ctx.Response` and every `RequestCtx` method
(`ctx.SetStatusCode`, `ctx.SetBodyString`, `ctx.Path`, ...) are there.

This Middleware, from the example chain, gives every request an
`X-Request-Id` unless the client already sent one (`custom_headers`' `$uuid`
would overwrite it):

```go
package middleware

import (
    "strconv"
    "sync/atomic"

    "github.com/aaydin-tr/divisor/middleware"
)

// One instance serves every request concurrently: the counter is atomic.
type RequestID struct {
    prefix string
    issued atomic.Uint64
}

func New(config map[string]any) middleware.Middleware {
    prefix, _ := config["prefix"].(string)
    return &RequestID{prefix: prefix}
}

func (r *RequestID) OnRequest(ctx *middleware.Context) error {
    if len(ctx.Request.Header.Peek("X-Request-Id")) == 0 {
        id := r.prefix + "-" + strconv.FormatUint(r.issued.Add(1), 10)
        ctx.Request.Header.Set("X-Request-Id", id)
    }
    return nil
}

func (r *RequestID) OnResponse(ctx *middleware.Context, err error) error { return nil }
```

To get completion and type checking in your editor, keep the file in a Go
module that requires `github.com/aaydin-tr/divisor`
(`go get github.com/aaydin-tr/divisor/middleware`). Divisor itself needs no
module: the `middleware` package is built in.

To log, use the standard `log` package, which writes to stderr with divisor's
own logs. Never `fmt.Print*`: stdout carries only the
[Access log](observability.md), and a stray line there breaks whatever parses
it.

## Declaring it in the config

Each entry under `middlewares` is one Middleware; the keys are listed in
[Configuration](configuration.md#middlewares).

```yaml
middlewares:
  - name: request-id                    # used in logs and errors
    file: /etc/divisor/middleware/request_id.go
    config:                             # handed to New, free-form
      prefix: divisor
  - name: maintenance
    disabled: true                      # skipped; needs no code or file
```

- `code` holds the source inline; `file` points at a `.go` file instead. Give
  exactly one. A relative `file` is resolved against divisor's working
  directory, not the config file's, so prefer an absolute path.
- `config` reaches `New` as decoded YAML: integers are `int`, other numbers
  `float64`, lists `[]any`, maps `map[string]any`. Use the two-value type
  assertion (`v, ok := config["key"].(int)`) so a missing key does not panic.
- Every Middleware is compiled and its `New` called once, at startup. A
  compile error, a missing or mistyped `New`, or a panic in `New` stops
  divisor at startup with that error.
- A [Reload](configuration.md#reload) never touches Middlewares: an edit to
  `middlewares` is rejected (restart required), and an edit to a `file`
  takes effect at the next restart.

[`examples/middleware.config.yaml`](../examples/middleware.config.yaml) shows
more entries, including `file` Middlewares and a disabled one.

## The hooks

### `OnRequest(ctx)`

Runs once per request, before the Backend is asked. The Backend is already
picked, so no header you set changes which one, not even the one
[`ip_hash.header`](configuration.md#ip-hash-on-a-request-header) names (a
Retry after a failed connection reads it again, as you left it), and
`ctx.Request` is the request as divisor will forward it:
hop-by-hop headers removed, the address the connection came from appended to
`X-Forwarded-For`,
`X-Forwarded-Proto` and `X-Forwarded-Host` set (see
[Forwarding](configuration.md#forwarding)), `custom_headers` applied. The
request body is complete (`ctx.Request.Body()`): requests are buffered, never
streamed. Header names are normalized, so
`ctx.Request.Header.Peek("X-Api-Key")` matches whatever case the client sent.
Whatever you change is what the Backend receives, the forwarding headers
included, with two exceptions, both about `Upgrade`, the header a client asks
to switch its connection to another protocol with: on a
[WebSocket handshake](#websockets), the request a client sends to open a
WebSocket, the Backend receives
`Connection: Upgrade` and `Upgrade: websocket` whatever you did to them, and
on any other request an `Upgrade` you set is removed, so a Middleware cannot
turn a request into a handshake.

`Host` is the client's `Host`: `ctx.Request.Header.Host()` reads it as sent,
`ctx.Host()` and `ctx.Request.Host()` lowercased. The `Host` you set is the one
the Backend receives, whether you set it with `ctx.Request.SetHost` or
`ctx.Request.Header.SetHost`. The picked Backend is not in the request, so
`OnRequest` cannot read it from `Host`; no hook is told which Backend was
picked. A request that came without a `Host` (HTTP/1.0) carries the picked
Backend's address there instead.

Under `server.host_header: backend`, `Host` is the picked Backend's address,
as in 1.0 and 1.1, and that Backend may not be the one that answers: see
[Retries](#retries). Set your own `Host` there with `ctx.Request.SetHost`:
`ctx.Request.Header.SetHost` does not reach the Backend, unless
`custom_headers` sets `Host`.

For a Backend of a `resolve: true` entry, the Backend's address in `Host`, here
and in the rest of this page, is the entry's `host:port` (`app:8080`), not the
IP address divisor connects to: see
[Backends from DNS](configuration.md#backends-from-dns).

`ctx.RemoteIP()` and `ctx.RemoteAddr()` return the Client IP, in both hooks:
the address divisor takes as the client's, the one the Access log writes as
`client_ip`. It is the address the connection came from, unless that address
is a trusted proxy, a proxy in front of divisor that
`server.trusted_proxies` lists: then it is the client's address, which
divisor read from the `X-Forwarded-For` header the proxy sent (see
[The Client IP behind a trusted proxy](configuration.md#the-client-ip-behind-a-trusted-proxy)).
An allow-list or a rate limit keyed on `ctx.RemoteIP()` therefore works
behind such a proxy as it is. A Client IP read from that header has no
meaningful port: `ctx.RemoteAddr()` reports port `0` with it. The address the
connection came from is still in the request: it is the last entry of
`X-Forwarded-For` as `OnRequest` sees it, unless `custom_headers` sets
`X-Forwarded-For`, which replaces that chain with the custom header's value.

### `OnResponse(ctx, err)`

Runs once per request, after the last attempt to get a Backend's response,
whether it succeeded or not.

- `err == nil`: `ctx.Response` holds the Backend's response, whatever its
  status: a Backend's own `500` is a response, not a failure. The body is
  complete and exactly as the Backend sent it (still compressed if it set
  `Content-Encoding`; `ctx.Response.BodyUncompressed()` decodes it). A
  [Streamed response](#streamed-responses) is the exception.
- `err != nil`: divisor got no complete response: the last Backend tried
  failed (refused, reset, timed out under `server.proxy_timeout`). A request
  that a [Retry](#retries) got answered arrives with `err == nil`. Whatever
  the Backend sent before failing (status, headers, part of a body) is
  discarded before any `OnResponse` hook runs: `ctx.Response` starts empty,
  so none of the failed Backend's headers (`Set-Cookie`, `Cache-Control`,
  ...) reach the client. If every hook returns
  `nil`, divisor then answers `502 {"message":"bad gateway"}`, or
  `504 {"message":"gateway timeout"}` for a timeout: it sets the status, body
  and `Content-Type`, and keeps the other headers your Middleware added. To
  answer differently, Short-circuit, and set the status yourself: an empty
  `ctx.Response` goes out as `200`.

### What a hook returns

| A hook returns | Divisor |
| --- | --- |
| `nil` | continues the chain |
| `middleware.ErrShortCircuit` | sends `ctx.Response` as the Middleware left it; no later hook runs ([Short-circuiting](#short-circuiting)) |
| any other error | discards `ctx.Response`, logs the error, and answers `500 {"message":"internal server error"}`; no later hook runs |
| (panics) | recovers, logs the panic and its stack, and answers `500 {"message":"internal server error"}` |

The error's text goes to divisor's Application log (stderr, `error` level),
never to the client. To send the client a specific status or body, write it
to `ctx.Response` and Short-circuit.
`return nil` never stops the chain, whatever the hook wrote to `ctx.Response`.

## Order

`OnRequest` hooks run in config order. `OnResponse` hooks run in **reverse**
config order: the first Middleware sees the request first and the response
last, after every later one has had its say.

```text
config order:   fallback, api-key, request-id

OnRequest:      fallback -> api-key -> request-id -> Backend
OnResponse:     Backend -> request-id -> api-key -> fallback
```

A hook that stops the chain (Short-circuit or error) skips the hooks that
would run after it:

- from `OnRequest`: the later Middlewares' `OnRequest` **and every
  `OnResponse`**, its own included;
- from `OnResponse`: the `OnResponse` of the Middlewares before it in config
  order.

So `OnResponse` is not guaranteed to follow your `OnRequest`: never pair them
for bookkeeping (open/close counters, a lock taken in one and released in the
other). And place a Middleware by when it must run: the example chain lists
`fallback` first so that its `OnResponse` runs last, and its Short-circuit
skips no other Middleware's `OnResponse`.

## Short-circuiting

A Middleware can answer the request itself: a **Short-circuit**. Write the
response to `ctx.Response` and return `middleware.ErrShortCircuit`. Divisor
sends that response as you left it (any status, `200` included) and runs no
later hook. From `OnRequest` the Backend is never asked; from `OnResponse` the
response replaces the Backend's, or the `502`/`504` divisor would have sent.

The guard from the example chain rejects requests without the right API key,
and strips the key before the Backend sees the request:

```go
func (a *APIKey) OnRequest(ctx *middleware.Context) error {
    sent := ctx.Request.Header.Peek("X-Api-Key")
    if len(a.key) == 0 || subtle.ConstantTimeCompare(sent, a.key) != 1 {
        ctx.SetStatusCode(401)
        ctx.SetContentType("application/json")
        ctx.SetBodyString(`{"message":"missing or wrong api key"}`)
        return middleware.ErrShortCircuit
    }
    ctx.Request.Header.Del("X-Api-Key") // the Backend never sees the key
    return nil
}
```

The fallback replaces a Backend failure with a `503` and a `Retry-After`:

```go
func (f *Fallback) OnResponse(ctx *middleware.Context, err error) error {
    if err == nil {
        return nil
    }
    ctx.SetStatusCode(503)
    ctx.Response.Header.Set("Retry-After", f.retryAfter)
    ctx.SetContentType("application/json")
    ctx.SetBodyString(`{"message":"service temporarily unavailable"}`)
    return middleware.ErrShortCircuit
}
```

- When replacing a Backend's response in `OnResponse`, start from
  `ctx.Response.Reset()`: otherwise the Backend's headers go out with yours.
  After a Backend failure there is nothing of the Backend's to drop:
  `ctx.Response` starts empty, as the fallback above relies on.
- The match is `errors.Is`, so a wrapped sentinel
  (`fmt.Errorf("blocked %s: %w", ip, middleware.ErrShortCircuit)`) still
  Short-circuits.
- Hop-by-hop headers (`Connection`, `Keep-Alive`, `Transfer-Encoding`, ...)
  are removed from a Short-circuit response as from any other.
- A Short-circuited request still counts against the Backend it was going
  to: its request count and sequence number (`$incremental`) advance. From
  `OnRequest` that is the picked Backend; from `OnResponse`, the Backend of
  the last attempt. Its Access log line names that Backend and carries
  `"short_circuit": true`.

Why a sentinel and not a method on `ctx`: the return value alone then decides
what happens (`nil` continues, the sentinel sends your response, any other
error is a `500`), with no flag to check besides it.

## Retries

When divisor cannot open a connection to the picked Backend, it sends the
request to another Alive Backend: a [Retry](configuration.md#retry), at most
twice per request. Your hooks see one request, however many Backends it
tries:

- `OnRequest` and `OnResponse` each run once. `OnRequest` runs before the
  first attempt and is not run again for a Retry, so an auth check or a rate
  limiter counts the request once. `OnResponse` runs after the last attempt
  and sees an error only when that one failed too.
- `Host` is the client's on every attempt, or the one your `OnRequest` set.
- Under `server.host_header: backend`, and on a request that came without a
  `Host`, `OnRequest` sees the first picked Backend's address in `Host`,
  which may not be the Backend that answers. Divisor sets `Host` to each new
  Backend's address for a Retry, except when your `OnRequest` changed `Host`:
  a `Host` you set is what every Backend receives. Under
  `server.host_header: backend`, set it with `ctx.Request.SetHost("...")`;
  `ctx.Request.Header.SetHost` does not reach the Backend there, Retry or
  not, because divisor writes the request's own host over that header when it
  sends the request.
- A `custom_headers` header set to `$incremental` follows the same rule: for
  a Retry divisor sets it to the new Backend's sequence number, except when
  your `OnRequest` changed it.
- What else you change in `OnRequest` (headers, path, body) goes to every
  Backend the request tries, as you left it.
- A Short-circuit from `OnRequest` still means no Backend is asked.

No hook is told which Backend an attempt goes to.

## Rules every Middleware must follow

- **One instance serves every request.** `New` runs once per config entry, and
  that single instance handles all requests, to every Backend, concurrently.
  A mutable field on your struct (counter, cache, map) is shared by all of
  them: guard it with `sync/atomic` or a `sync.Mutex`. Keep per-request state
  in the request itself (a header, as `request-id` does), never on the
  struct.
- **Never keep `ctx`.** `ctx` wraps a pooled `fasthttp.RequestCtx` that divisor
  reuses for another client's request as soon as the handler returns. Do not
  store `ctx`, `ctx.Request`, `ctx.Response`, or any `[]byte` read from them
  (`Peek`, `Body()`, ...) past the hook's return, and never use them from a
  goroutine you start: a retained `ctx` reads, or writes into, someone else's
  request. Copy what you need first:

  ```go
  // Wrong: the slice points into a buffer the next request overwrites.
  m.lastAgent = ctx.Request.Header.UserAgent()
  go audit(ctx)

  // Right: copies, safe to keep and to hand to a goroutine.
  agent := string(ctx.Request.Header.UserAgent())
  path := string(ctx.Path())
  go audit(agent, path)
  ```

- **Don't block.** Nothing bounds a hook's own run time: `server.proxy_timeout`
  covers only the Backend. A hook that waits holds its client's request for as
  long as it waits, and the code is interpreted, so keep hooks short.

## Streamed responses

With `server.streaming` on, a Backend response that is an event stream
(`text/event-stream`) or declares no `Content-Length` is a
[Streamed response](configuration.md#streamed-responses): divisor forwards its
body as it arrives. `OnResponse` runs on it once the Backend's status and
headers arrive, before the first body byte is forwarded:

- `ctx.Response` holds the status and headers with an **empty body**. No
  Middleware ever sees a Streamed response's body.
- Status and header changes are forwarded with the stream; a body you set is
  dropped.
- `middleware.ErrShortCircuit` still works: the Backend stream is closed and
  the response you wrote is sent instead. `ctx.Response` still carries the
  Backend's headers (`Content-Type: text/event-stream`, ...), so start from
  `ctx.Response.Reset()`. Any other error is the usual `500`.

Every other response, one that declares a `Content-Length` and is not an
event stream, reaches `OnResponse` whole, as with streaming off, so body
rewrites keep working on it. A Middleware that must rewrite bodies needs its
Backends to declare a length, or streaming off.

## WebSockets

A WebSocket handshake is the `GET` a client sends to open a WebSocket, with
`Connection: Upgrade` and `Upgrade: websocket`. A Backend accepts it with
`101 Switching Protocols`, and from then on divisor carries the connection's
bytes both ways (see [WebSockets](configuration.md#websockets)). Your hooks
see the handshake and the Backend's answer, and nothing after:

- `OnRequest` runs on the handshake as on any request and sees
  `Connection: Upgrade` and `Upgrade: websocket`, so it can check a token or
  an `Origin` before a WebSocket opens. To refuse one, Short-circuit with your
  own status (`401`, `403`, ...): the Backend is never asked. Deleting the two
  headers does not refuse it, since the Backend receives them anyway.
- `OnResponse` runs on the Backend's answer. On a `101` it sees the status
  and headers with an empty body, as on a
  [Streamed response](#streamed-responses): header changes reach the client
  with the `101`, and a body you set is dropped. Divisor opens the WebSocket
  only if `ctx.Response` is still a `101` once every hook has returned:
  changing the status, Short-circuiting or returning an error closes the
  Backend's connection, and the client gets your response (or the `500`)
  instead.
- To Short-circuit in `OnResponse`, start from `ctx.Response.Reset()` and set
  your own status. Otherwise the `101` and its headers
  (`Sec-WebSocket-Accept`, ...) are still in `ctx.Response`, and a response
  you send as a `101` opens no WebSocket: the client gets a bare `101` with
  nothing behind it.
- A handshake the Backend answered with any other status, or that failed,
  reaches `OnResponse` like any request, `err` included.
- No hook sees a byte sent after the `101`: divisor reads no WebSocket
  message, so a Middleware cannot filter, log or rewrite them.

## Request lifecycle

1. A Backend is picked. (None Alive: `503`, no Middleware runs.)
2. Divisor prepares the request: hop-by-hop headers removed,
   `X-Forwarded-For`, `X-Forwarded-Proto`, `X-Forwarded-Host` and
   `custom_headers` set. `Host` stays the client's (the Backend's address
   under `server.host_header: backend`).
3. `OnRequest` hooks run in config order. A Short-circuit sends the
   Middleware's response; any other error answers `500`. Either way the
   Backend is never asked and no `OnResponse` runs.
4. The request is forwarded to the Backend. If divisor cannot connect to it,
   it Retries the request on another Alive Backend the request has not tried,
   at most twice and within `server.proxy_timeout`; `OnRequest` does not run
   again. The last attempt's response, or its failure, is captured (a
   Streamed response at its status and headers). On a failure, whatever the
   Backend sent is discarded.
5. `OnResponse` hooks run in reverse config order with the Backend failure as
   `err` (`nil` on success). A Short-circuit sends the Middleware's response;
   any other error answers `500`.
6. Hop-by-hop headers are removed from the response. If every `OnResponse`
   returned `nil` and the Backend failed, divisor writes its `502`/`504`.
7. The response is sent; a Streamed response's body follows as the Backend
   sends it, and after a Backend's `101` to a WebSocket handshake divisor
   carries the connection's bytes both ways, with no hook running again.

```mermaid
flowchart TD
    Start([Client request]) --> Pick{Backend Alive?}
    Pick -->|No| R503([503, no Middleware runs])
    Pick -->|Yes| OnReq{OnRequest hooks<br/>config order}

    OnReq -->|ErrShortCircuit| SendReq([Send the Middleware's response])
    OnReq -->|other error| E500a([500 middleware error])
    OnReq -->|all nil| Proxy[Forward to the Backend]

    Proxy --> Connected{Connected to<br/>the Backend?}
    Connected -->|Yes| OnRes{OnResponse hooks<br/>reverse config order}
    Connected -->|No| Untried{Retry: an untried Alive Backend,<br/>time left, under 2 Retries?}
    Untried -->|Yes| Retry[Forward to that Backend]
    Retry --> Connected
    Untried -->|No| OnRes

    OnRes -->|ErrShortCircuit| SendRes([Send the Middleware's response<br/>Backend's response or failure replaced])
    OnRes -->|other error| E500b([500 middleware error<br/>Backend's response discarded])
    OnRes -->|all nil| Failed{Backend failed?}

    Failed -->|Yes| E502([502, or 504 on proxy_timeout])
    Failed -->|No| Send([Send the Backend's response])
```
