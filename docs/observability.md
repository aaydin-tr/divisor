# Observability

Divisor gives you three signals:

- **Application logs** on stderr: what divisor itself is doing (startup,
  Backends going Down and Rejoining, Reloads, DNS lookups, Certificate
  reloads, shutdown).
- **The Access log** on stdout, opt-in: one JSON line per request divisor
  answers.
- **The Monitoring server**, a separate HTTP listener: a dashboard, JSON
  stats, Prometheus metrics and the `/healthz` and `/ready` probe endpoints.

Divisor writes no log files. Each stream carries one kind of line, so you can
route, parse and retain them separately; the
[Loki example](#shipping-logs-to-loki) below does exactly that.

## Application logs

Application logs go to stderr, as JSON by default. `logging.format: console`
switches to a human-readable encoding for local runs, and `logging.level`
sets the minimum level (`info` by default). The keys are in
[Configuration](configuration.md#logging-settings).

A JSON line always has `time` (ISO 8601 with milliseconds and the host's UTC
offset; `Z` in the official image), `level` and `msg`; some lines add fields:

```json
{"level":"warn","time":"2026-10-29T16:45:46.067Z","msg":"All backends are down, serving 503 until a backend rejoins"}
{"level":"info","time":"2026-10-29T16:46:02.311Z","msg":"Reload applied","trigger":"SIGHUP","added_backends":["whoami-3:80"],"removed_backends":[],"kept_backends":2,"probe_settings_changed":false}
```

Lines worth alerting on:

| Message | Level | Meaning |
| --- | --- | --- |
| `All backends are down, serving 503 until a backend rejoins` | `warn` | The last Alive Backend went Down; every request gets `503` until one Rejoins |
| `No Backend is Alive at startup; serving 503 until a Probe succeeds` | `warn` | Divisor started before its Backends; they Rejoin as Probes succeed |
| `Backend is Down, leaving rotation, Addr: ...` | `info` | A Probe failed for an Alive Backend |
| `Backend is Alive again, Rejoining rotation, Addr: ...` | `info` | A Down Backend Rejoined |
| `Reload rejected, divisor keeps serving the running config` | `error` | A Reload was refused; its `error` field names why (see [Reload](configuration.md#reload)) |
| `Certificate reload rejected, divisor keeps serving the running certificate` | `error` | The TLS certificate files do not load as a pair (or one is missing); divisor keeps serving the certificate it has. Its `error` field names why and `not_after` is the expiry of the certificate still served (see [Certificate reload](configuration.md#certificate-reload)) |
| `The served TLS certificate has expired` | `warn` | Divisor serves an expired certificate: the one it started with, or one a Certificate reload applied |
| `Graceful shutdown timeout reached, forcing shutdown` | `warn` | Shutdown hit `server.graceful_shutdown_timeout`; divisor exits `1` |

For a Backend of a `resolve: true` entry (see
[Backends from DNS](configuration.md#backends-from-dns)), the Backend lines
name the entry after the address:
`Backend is Down, leaving rotation, Addr: 10.0.0.7:8080, Entry: app:8080`.

When a Backend gives no response, divisor logs `error when proxying the
request: ` and the error at `info` level, once for every attempt that failed:
a request [Retried](configuration.md#retry) on another Backend has a line
for each Backend that failed, whatever answer the client then got, a
Middleware's included.

### DNS lookups

A `resolve: true` entry logs each change its lookups make, and each change of
their state, once. Every line has the entry's `url` in `entry`:

```json
{"level":"info","time":"2026-12-10T19:03:01.897Z","msg":"Lookup applied","entry":"whoami:80","added":["172.21.0.6:80"],"removed":[]}
{"level":"warn","time":"2026-12-10T19:03:20.894Z","msg":"Lookup failed, divisor keeps the entry's Backends","entry":"whoami:80","error":"lookup whoami: i/o timeout"}
```

| Message | Level | When |
| --- | --- | --- |
| `Lookup applied` | `info` | The answer changed the entry's Backends; `added` and `removed` list their addresses. A Backend added this way then logs whether it is Alive, like one a Reload adds |
| `Lookup failed, divisor keeps the entry's Backends` | `warn` | Lookups of the entry started failing, or fail with another `error` than before. The entry keeps its Backends |
| `Lookup succeeded again` | `info` | The first lookup after failures that got an answer, with or without addresses |
| `Lookup found no address for 30 seconds, the entry has no Backends` | `warn` | Every lookup for 30 seconds found no address: the entry's Backends, listed in `removed`, are removed |
| `Lookup failed, the entry starts with no Backends` | `warn` | At startup, or when a Reload adds the entry: its first lookup failed (`error`) |
| `Lookup failed, the entry keeps the addresses of the entry it replaces` | `warn` | A Reload changed the entry, keeping its `url`, and its first lookup failed (`error`): it starts with the old entry's addresses |
| `Lookup found no address, the entry keeps the addresses of the entry it replaces` | `warn` | A Reload changed the entry, keeping its `url`, and its first lookup found no address: it starts with the old entry's addresses, until 30 seconds without one |
| `Lookup found no address, the entry starts with no Backends` | `warn` | At startup, or when a Reload adds the entry: its first lookup found no address |

At `debug` level divisor also logs every Streamed response's end
(`Streamed response ended`, with its `backend`, `cause` and
`forwarded_bytes`), and every [WebSocket](configuration.md#websockets)'s end
(`WebSocket closed`, with its `backend`, `cause`, and the bytes it carried
after the `101`: `bytes_to_client` and `bytes_to_backend`). A WebSocket's
`cause` says why it closed, whichever happened first:

| `cause` | The WebSocket closed because |
| --- | --- |
| `client closed` | The client closed its connection |
| `backend closed` | The Backend closed its connection |
| `client failed` | Reading from or writing to the client failed, a reset connection for one; the line adds the `error` |
| `backend failed` | Reading from or writing to the Backend failed; the line adds the `error` |
| `idle timeout` | No byte passed either way, or a write stayed blocked, for `server.websocket_idle_timeout` |
| `shutdown` | Graceful shutdown began |

## Access log

Turn it on with `logging.access_log: true`. Divisor then writes one line per
request it answers to stdout, and nothing else ever goes to stdout. The
Access log is always JSON, whatever `logging.format` says: it is a machine
stream. Off, it costs the request path one disabled-check.

```json
{"time":"2026-10-29T16:44:56.444Z","client_ip":"172.20.0.1","method":"GET","path":"/hello","status":200,"backend":"whoami-1:80","request_seq":2,"duration_ms":0.597997,"bytes_out":198}
{"time":"2026-10-29T16:45:12.020Z","client_ip":"172.20.0.1","method":"GET","path":"/admin","status":403,"backend":"whoami-2:80","request_seq":7,"duration_ms":0.031,"bytes_out":21,"short_circuit":true}
{"time":"2026-10-29T16:45:30.718Z","client_ip":"172.20.0.1","method":"POST","path":"/orders","status":201,"backend":"whoami-1:80","request_seq":9,"failed_backends":["whoami-2:80"],"duration_ms":1.204,"bytes_out":198}
{"time":"2026-10-29T16:45:47.134Z","client_ip":"172.20.0.1","method":"GET","path":"/down","status":503,"duration_ms":0,"bytes_out":35}
{"time":"2026-12-10T19:01:04.849Z","client_ip":"172.20.0.1","method":"GET","path":"/","status":200,"backend":"10.0.0.7:8080","request_seq":1,"backend_entry":"app:8080","duration_ms":0.436978,"bytes_out":24}
{"time":"2026-12-12T10:15:02.118Z","client_ip":"203.0.113.9","trusted_proxy":"10.0.0.5","method":"GET","path":"/hello","status":200,"backend":"whoami-1:80","request_seq":3,"duration_ms":0.512,"bytes_out":198}
{"time":"2026-12-13T09:12:40.552Z","client_ip":"172.20.0.1","method":"GET","path":"/chat","status":101,"backend":"chat-1:80","request_seq":4,"duration_ms":93514.204,"bytes_out":48213,"bytes_in":3170}
```

A line is written when the response is ready: for a buffered response, once
divisor has it in full; for a [Streamed response](configuration.md#streamed-responses),
when the stream ends, however it ends (the Backend finished, the stream sat
idle past `server.stream_idle_timeout`, the client disconnected or stopped
reading, graceful shutdown cut it). An open stream has no line yet, and its
one line covers the whole stream.

A [WebSocket](configuration.md#websockets) (a connection a client opens with
a WebSocket handshake, which divisor forwards to a Backend and then carries
both ways until either side closes it) gets its one line when it closes,
however it closes, graceful shutdown included: an open WebSocket has no line
yet. The line has `status` `101`, the duration of the whole WebSocket, and the
bytes it carried each way: `bytes_out` to the client and `bytes_in` to the
Backend. A handshake the Backend answers with any other status, or that
fails, gets its line at once, like any request. The `WebSocket closed` debug
line above says why one closed.

Requests the server rejects before divisor routes them get no line: a body
over `server.max_request_body_size` (`413`), a malformed request (`400`), an
oversized header (`431`) or a read timeout (`408`).

### Access log fields

| Field | Type | Present | Meaning |
| --- | --- | --- | --- |
| `time` | string | always | When the line was written, RFC 3339 in UTC with milliseconds (`2026-10-29T16:44:56.444Z`) |
| `client_ip` | string | always | The Client IP, the address divisor takes as the client's. It is the address the connection came from, unless that address is a trusted proxy (a proxy in front of divisor that `server.trusted_proxies` lists): then it is the client's address, read from the `X-Forwarded-For` header that proxy sent (see [The Client IP behind a trusted proxy](configuration.md#the-client-ip-behind-a-trusted-proxy)). An `X-Forwarded-For` from any other address is ignored, so behind a proxy that is not listed this is that proxy |
| `trusted_proxy` | string | only when the connection came from a trusted proxy | The address the connection came from: the trusted proxy that handed divisor the request, the one address on the line a client cannot choose. Equal to `client_ip` when the proxy's `X-Forwarded-For` named no other address (its own health check, for one); nothing else reports that case. With `server.trusted_proxies` empty, the default, no line has this field |
| `method` | string | always | The method as the client sent it; a Middleware rewrite is not logged |
| `path` | string | always | The path exactly as the client sent it, without the query string: no percent-decoding or normalizing (`/a//b/../c%20d?q=1` logs `/a//b/../c%20d`); a Middleware rewrite is not logged |
| `status` | number | always | The status divisor sent: the Backend's, `502` for a Backend that failed or that divisor could not connect to (after any [Retry](configuration.md#retry)), `504` when `server.proxy_timeout` expired, `500` when a Middleware returned an error, a Short-circuit's own status, or `503` with no Alive Backend, or for a WebSocket handshake its Backend accepted once graceful shutdown had begun. A Streamed response cut short keeps the status it started with |
| `backend` | string | omitted only on the `503` no-Alive-Backend line | The address of the Backend the request's last attempt went to: the one that served it, the last one that failed, or the one a Middleware short-circuited (a Short-circuit from `OnRequest` names the Backend that was picked). The Backends tried before it are in `failed_backends` |
| `request_seq` | number | with `backend` | The Request sequence number of the last attempt: its position among all requests routed to the Backend in `backend` since start, the value its `$incremental` custom header carries. A short-circuited request consumes one too, and so does each failed attempt at its own Backend |
| `backend_entry` | string | only for a Backend of a `resolve: true` entry | The entry the Backend in `backend` comes from, its `url` (`app:8080`). Pod and container addresses change; this names the app. Every other line is as without `resolve` |
| `failed_backends` | array of strings | only when the request was [Retried](configuration.md#retry) | The addresses of the Backends divisor could not connect to before the one in `backend`, in the order it tried them: one or two. A line without it was not Retried |
| `duration_ms` | number | always | Milliseconds from the request reaching divisor's proxy to the response being ready, Middlewares and every attempt included; for a Streamed response, until the stream ended; for a WebSocket, until it closed. `0` on the `503` no-Alive-Backend line |
| `bytes_out` | number | always | Response body bytes, headers excluded; for a Streamed response, the bytes forwarded to the client before it ended; for a WebSocket, the bytes written to the client after the `101`. A body a Middleware sets as a stream logs `0` |
| `bytes_in` | number | only on a WebSocket's line | The bytes the WebSocket wrote to the Backend after the handshake. A line without it is not a WebSocket's |
| `short_circuit` | bool | only when a Middleware answered | Always `true`: a Middleware [Short-circuited](middleware.md#short-circuiting) the request, from `OnRequest` or `OnResponse` |

A Middleware replacing a Streamed response before its first body byte is a
Short-circuit: the line describes the Middleware's response, and the Backend
stream it closed gets no line of its own.

## Monitoring server

A separate HTTP server, `localhost:8001` by default (`monitoring.host`,
`monitoring.port`; see [Configuration](configuration.md#monitoring-settings)).
In a container, `localhost` is unreachable from outside: bind `0.0.0.0` and
publish the port only where it should be reachable, since none of these
endpoints is authenticated. `monitoring.disabled: true` turns the whole server
off, probe endpoints included.

| Path | Serves |
| --- | --- |
| `/` | A dashboard: CPU and RAM usage, goroutines, open connections, and a card per Backend, showing its address and, for a `resolve: true` entry, the entry under it. A Backend that is gone loses its card. It needs no internet access: divisor serves everything it loads |
| `/stats` | The same data as JSON, read at request time |
| `/metrics` | Prometheus metrics, read at scrape time |
| `/healthz` | Liveness: `200` whenever the process runs |
| `/ready` | Readiness: `200` once the listeners are bound, `503` from the moment graceful shutdown begins |

Neither probe endpoint depends on Backend liveness: with every Backend Down
divisor is still working, answering `503`, and restarting it would not help.
[Kubernetes](deployment/kubernetes.md) wires them as liveness and readiness
probes.

### `/stats`

```json
{
  "backends": [
    {"addr": "whoami-1:80", "entry": "whoami-1:80", "total_req_count": 3, "avg_res_time": 1.667, "last_use_time": "2026-10-29T16:44:56Z", "conns_count": 1, "is_host_alive": true, "backend_hash": 0}
  ],
  "memory": {"process_percent": 0.16, "total_percent": 9.31, "process_mb": 26.43},
  "cpu": {"process_percent": 0.39, "total_percent": 1.16},
  "total_goroutine": 20,
  "open_conn_count": 4
}
```

`backends` has one row per Backend, in config order (a `resolve: true`
entry's Backends by ascending IP address), Down Backends included:

| Field | Meaning |
| --- | --- |
| `addr` | The Backend address: for a `resolve: true` entry, one of its IP addresses with the entry's port |
| `entry` | The entry the Backend comes from, its `url`: the same as `addr` for an entry without `resolve` |
| `total_req_count` | Requests routed to the Backend since start, failed and short-circuited ones included (its latest `request_seq`). It counts every attempt at the Backend, a [Retried](configuration.md#retry) request's failed attempt included, where `divisor_requests_total` counts each client request once, under the Backend of its last attempt, so the two can differ |
| `avg_res_time` | Lifetime average response time of the Backend's successful requests, in milliseconds; a Streamed response counts its time to the first response byte |
| `last_use_time` | The last time divisor used a connection to the Backend |
| `conns_count` | Open connections from divisor to the Backend, busy and idle, an open WebSocket's own connection not included (see [Open WebSockets](#open-websockets)) |
| `is_host_alive` | `true` while the Backend is Alive, `false` while it is Down |
| `backend_hash` | The Backend's Index: its position in this list at boot, and a number never used before for a Backend added later, by a Reload or by a DNS lookup |

`cpu` and `memory` are read from the operating system: `cpu.process_percent`
is the CPU the divisor process used since the previous reading (at least one
second ago; for the first reading, since divisor started), in percent of one
CPU; `cpu.total_percent` and `memory.total_percent` are the whole host's.
`open_conn_count` is the open client connections on the HTTP/1.1 listener,
open WebSockets included, always `0` with `server.http_version: http2`. A
Backend's row has no count of its open WebSockets (that is
`divisor_open_websockets`): a WebSocket handshake counts in
`total_req_count`, and `avg_res_time` takes its time to the `101`.
`/metrics` carries none of the
CPU and memory numbers: use the standard `process_*` series, or node_exporter
for the host.

### Prometheus metrics

`/metrics` serves these series, read from the same data when it is scraped, so
a request is in the very next scrape:

| Metric | Labels | Meaning |
| --- | --- | --- |
| `divisor_requests_total` | `address`, `entry`, `index`, `code` | Counter of the requests divisor answered, by the Backend of the last attempt and the status the client got (see [Request counts](#request-counts)) |
| `divisor_request_duration_seconds` | `address`, `entry`, `index` | Histogram of how long divisor took to answer those requests, in seconds, by the Backend of the last attempt (see [Request latency](#request-latency)) |
| `divisor_backend_failures_total` | `address`, `entry`, `index`, `reason` | Counter of the attempts at a Backend that got no response, by why: `connect`, `timeout`, `no_free_connection` or `other` (see [Backend failures](#backend-failures)) |
| `divisor_backend_alive` | `address`, `entry`, `index` | Gauge: `1` while the Backend is Alive, `0` while it is Down |
| `divisor_backend_connections` | `address`, `entry`, `index` | Gauge of the open connections from divisor to the Backend, busy and idle; an open WebSocket's own connection is counted in `divisor_open_websockets` instead |
| `divisor_client_connections` | | Gauge of the open client connections on the HTTP/1.1 listener, a client's open WebSocket included. Absent with `server.http_version: http2`, where divisor does not count them, rather than a misleading `0` |
| `divisor_open_websockets` | `address`, `entry`, `index` | Gauge of the WebSockets open to the Backend (see [Open WebSockets](#open-websockets)) |
| `divisor_tls_certificate_expiry_timestamp_seconds` | | Gauge: when the TLS certificate divisor serves expires, in Unix seconds. Absent without TLS (see [Certificate expiry](#certificate-expiry)) |

The `address` label is the Backend address, `entry` the entry it comes from
(its `url`, as in `/stats`), and `index` its Index, the number `/stats` shows
as `backend_hash`, so each Backend has its own series, even two listing the
same address. When a Reload or a DNS lookup removes a Backend, its series
disappear. The endpoint also serves the Prometheus Go client's standard
`go_*` runtime metrics (`go_goroutines`, memory and garbage collection),
`process_*` metrics (on Linux: CPU seconds, resident memory, open file
descriptors) and `promhttp_*` metrics about `/metrics` itself.

For an entry without `resolve`, `entry` equals `address`. For a
`resolve: true` entry, the per-Backend series come and go with the addresses:
each pod or container gets its own series when it appears, starting at `0`,
and they disappear when it leaves the answer, so a rollout ends every old
pod's series and starts new ones. Sum by `entry` to follow the app across
them:

```promql
# Requests per second per entry, whatever pods served them
sum by (entry) (rate(divisor_requests_total{entry!=""}[5m]))
```

Some starting points; the sections below have more:

```promql
# A Backend is Down
divisor_backend_alive == 0

# Every Backend is Down: divisor is answering 503
sum(divisor_backend_alive) == 0

# Requests per second per Backend address, summing Backends that share one
sum by (address) (rate(divisor_requests_total{address!=""}[5m]))

# Share of each entry's requests answered with a 5xx, e.g. a canary Deployment against the main one
sum by (entry) (rate(divisor_requests_total{code=~"5..", entry!=""}[5m]))
  / sum by (entry) (rate(divisor_requests_total{entry!=""}[5m]))

# Share of requests answered with a 5xx
sum(rate(divisor_requests_total{code=~"5.."}[5m])) / sum(rate(divisor_requests_total[5m]))
```

A minimal scrape config is
[`examples/observability/prometheus.yml`](../examples/observability/prometheus.yml).

### Request counts

`divisor_requests_total` counts one request for every Access log line, with
that line's `status` as `code` and its `backend` as `address` and `index`
(whether the Access log is on or not):

- A request counts once, however many Backends it tried: a request
  [Retried](configuration.md#retry) after a Connection failure counts under
  the Backend of its last attempt, the one that answered it or failed last,
  as its Access log line names it. The failed attempts are in
  [Backend failures](#backend-failures).
- `code` is the exact status the client got, after every Middleware: a
  Backend's own status, divisor's `502` (the Backend failed, or divisor could
  not connect to any Backend it tried) or `504` (`server.proxy_timeout` expired), a Middleware's
  status when it answered the request itself (a Short-circuit), or `500` when
  a Middleware returned an error. A status outside 100–599, which only a
  Middleware can set, counts as `code="other"`.
- A request a Middleware answered or failed on counts under the Backend its
  Access log line names: the picked one for `OnRequest`, the last attempt's
  for `OnResponse`.
- The `503` divisor answers when no Backend is Alive counts with
  `address=""`, `entry=""` and `index=""`. A Backend's own `503` carries that
  Backend's labels, so `{code="503", address=""}` means exactly "no Alive
  Backend". This series is there at `0` from startup; any other `code` series
  appears with its first request.
- A [Streamed response](configuration.md#streamed-responses) counts when its
  headers arrive, not when its stream ends, so a long event stream is in the
  request rate from its start (its Access log line comes at the end).
- A WebSocket handshake the Backend accepts counts under `code="101"` when
  its `101` arrives, not when the WebSocket closes, so handshakes are in the
  request rate as they happen (see [Open WebSockets](#open-websockets)). A
  handshake the Backend refused, or that failed, counts under the status the
  client got, as any request.
- Requests the server rejects before divisor routes them are not counted,
  just as they get no Access log line: a body over
  `server.max_request_body_size`, a malformed request, an oversized header or
  a read timeout.

```promql
# Share of requests answered with a 5xx, per Backend address
sum by (address) (rate(divisor_requests_total{code=~"5.."}[5m]))
  / sum by (address) (rate(divisor_requests_total[5m]))

# Share of all requests answered with a 5xx, the no-Alive-Backend 503s included
sum(rate(divisor_requests_total{code=~"5.."}[5m])) / sum(rate(divisor_requests_total[5m]))

# Divisor answered 503 because no Backend was Alive
increase(divisor_requests_total{code="503", address=""}[5m]) > 0
```

### Request latency

`divisor_request_duration_seconds` is a histogram with one observation for
every request `divisor_requests_total` counts under a Backend, so a Backend's
`_count` equals its `divisor_requests_total` summed over every `code`. The
`503` answered because no Backend was Alive is not observed.

- The duration runs from divisor starting on the request until it has the
  response it will send: what the client waited for divisor and the Backend
  together, Middlewares and every attempt included. A Retried request lands
  in the histogram of the Backend that answered it, with the time its failed
  attempts took. It is the Access log's `duration`, except
  for a Streamed response, whose duration ends when its headers arrive, so an
  hour-long stream does not drown the histogram. A WebSocket's observation is
  likewise the time to its `101`, never how long it stayed open.
- Failed requests are observed too: a `504` lands at about
  `server.proxy_timeout`, so hanging Backends show in the high percentiles.
- The bucket bounds are fixed, in seconds: 0.00025, 0.0005, 0.001, 0.0025,
  0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30 and 60.
- Every Backend's histogram is there with all buckets at `0` from startup.

Read latency next to the error rate above. While a Backend is down and
before a Probe notices, divisor Retries the requests it cannot connect to it
on other Backends: a refused connection adds almost nothing, but a Backend
whose address no longer answers adds up to 3 seconds to each, which shows in
the high percentiles of the Backends that answered them. With the Retry off
(`server.disable_retry`), or no other Backend Alive, those requests get fast
`502`s instead, which pull the low percentiles down and make the latency look
better just as the errors rise.

```promql
# p99 latency per Backend address over the last 5 minutes, in seconds
histogram_quantile(0.99,
  sum by (address, le) (rate(divisor_request_duration_seconds_bucket[5m])))

# Average latency per Backend address, in seconds
sum by (address) (rate(divisor_request_duration_seconds_sum[5m]))
  / sum by (address) (rate(divisor_request_duration_seconds_count[5m]))
```

### Backend failures

`divisor_backend_failures_total` counts the attempts divisor made at a
Backend that got no response from it, by `reason`:

| `reason` | Meaning | The client got |
| --- | --- | --- |
| `connect` | A Connection failure: divisor could not open a connection, because the Backend refused it, reset it while it was being opened, or did not accept it within 3 seconds. No part of the request reached the Backend | The answer of a [Retry](configuration.md#retry) on another Backend; `502` when no Backend it tried could be connected to, none was left to try, or the Retry is off; `504` when `server.proxy_timeout` ran out before a Retry |
| `timeout` | `server.proxy_timeout` expired before the Backend's response was in, connecting included | `504` |
| `no_free_connection` | All the Backend's `backends[].max_conn` connections stayed busy for `backends[].max_conn_timeout` (when `server.proxy_timeout` expires first, it is a `timeout`): raise `max_conn` or add capacity | `502` |
| `other` | Every other failure, such as divisor itself running out of open files, sockets or local ports while connecting, a connection closed or reset before the response (a Backend stopping with a request on it, also when divisor then could not connect to it to send a `GET` again, a Repeat), or a malformed response | `502` |

- A Backend that answers, even with a `5xx`, is not a failure: that answer is
  in `divisor_requests_total` under its own `code`.
- A failure is counted even when a Middleware then answers the client itself
  (for example an `OnResponse` fallback that sends a `200`): this counter is
  about the Backend, not about what the client got.
- A [Streamed response](configuration.md#streamed-responses) cut after its
  headers is not a failure: the Backend did respond.
- A WebSocket handshake that fails counts under `connect`, `timeout` or
  `other`, as any request; never under `no_free_connection`, since divisor
  opens a connection of its own for each handshake, outside
  `backends[].max_conn`. A WebSocket that ends after the `101`, however it
  ends, is not a failure.
- Every Backend has all four `reason` series, at `0` from startup.

The two counters answer different questions. `divisor_requests_total` counts
client requests, by the answer the client got; `divisor_backend_failures_total`
counts attempts at one Backend, by what went wrong there. A request Retried
after a `connect` failure counts that failure at the Backend it could not
connect to, and once in `divisor_requests_total` under the Backend that
answered it, with that Backend's status. So `connect` failures without as
many `502`s are requests the Retry saved.

```promql
# Failures per second per Backend address, by reason
sum by (address, reason) (rate(divisor_backend_failures_total[5m]))

# A Backend is refusing connections or unreachable
sum by (address) (increase(divisor_backend_failures_total{reason="connect"}[5m])) > 0

# A Backend's connection limit is too small
sum by (address) (rate(divisor_backend_failures_total{reason="no_free_connection"}[5m])) > 0
```

### Open WebSockets

A WebSocket is a long-lived connection a client opens with a WebSocket
handshake (a `GET` with `Connection: Upgrade` and `Upgrade: websocket`): once
the Backend answers `101 Switching Protocols`, divisor carries bytes both ways
between the client and that Backend until either side closes, the idle
timeout passes or divisor shuts down (see
[WebSockets](configuration.md#websockets)).
`divisor_open_websockets` is how many are open to each Backend right now: it
rises when the `101` reaches divisor and falls when the WebSocket ends.

- Every Backend has the series, at `0` from startup.
- When a Reload or a DNS lookup removes a Backend, its series disappears with
  its other series, while the WebSockets already open to it keep running until
  they end.
- On the HTTP/1.1 listener `divisor_client_connections` keeps counting a
  client's connection while its WebSocket is open.
- Nothing but the open file limit bounds how many WebSockets divisor holds:
  they do not count against `backends[].max_conn` or `server.concurrency`.
  This gauge is the number to watch.
- Each one that closes gets its Access log line, with `bytes_in`, when the
  Access log is on (see [Access log](#access-log)), and a `WebSocket closed`
  debug line naming why (see [Application logs](#application-logs)).

```promql
# Open WebSockets per entry, whatever pods hold them
sum by (entry) (divisor_open_websockets)

# WebSocket handshakes the Backends accepted, per second per Backend address
sum by (address) (rate(divisor_requests_total{code="101"}[5m]))
```

### Certificate expiry

`divisor_tls_certificate_expiry_timestamp_seconds` is the expiry (the
certificate's "not after" date) of the TLS certificate divisor serves, in
Unix seconds, read when `/metrics` is scraped. It follows every
[Certificate reload](configuration.md#certificate-reload): when a renewed
certificate is served, the value moves to its expiry. Without TLS the series
is absent.

Alert on how long the served certificate has left rather than on a failed
renewal: one alert then covers every reason a renewed certificate is not
served, a renewal that never ran, a pair divisor keeps rejecting, or files it
cannot read.

```promql
# The served certificate expires in under 14 days
divisor_tls_certificate_expiry_timestamp_seconds - time() < 14 * 24 * 3600
```

certbot renews a certificate when a third of its lifetime is left, 30 days
for a 90-day certificate, so a working setup stays well clear of 14 days. For
a certificate that lives only days, set the threshold below the time it has
left when it renews.

### Metric names before 1.2.0

1.2.0 renamed every divisor series once, gave each the `divisor_` prefix,
and removed divisor's own copies of process metrics. No series is exported
under both names. Every per-Backend series keeps its `address` and `index`
labels and gains `entry`.

| Before 1.2.0 | Since 1.2.0 |
| --- | --- |
| `backend_alive` | `divisor_backend_alive` |
| `backend_connection_count` | `divisor_backend_connections` |
| `open_conn_count` | `divisor_client_connections`, absent with `server.http_version: http2` instead of `0` |
| `backend_total_request_count` | `sum without (code) (divisor_requests_total)`, a counter of client requests. The per-try count stays in `/stats` as `total_req_count` |
| `backend_average_response_time` | `rate(divisor_request_duration_seconds_sum[5m]) / rate(divisor_request_duration_seconds_count[5m])`, in seconds rather than milliseconds, failed requests included. The lifetime average stays in `/stats` as `avg_res_time` |
| `total_goroutine` | `go_goroutines` |
| `process_cpu_percent` | `rate(process_cpu_seconds_total[1m]) * 100` (Linux) |
| `process_memory_mb` | `process_resident_memory_bytes / 1024 / 1024` (Linux) |
| `process_memory_percent` | Removed. With node_exporter: `process_resident_memory_bytes / node_memory_MemTotal_bytes * 100` |
| `total_cpu_percent` | Removed, no replacement on `/metrics`: use node_exporter |
| `total_memory_percent` | Removed, no replacement on `/metrics`: use node_exporter |

`/stats` kept its fields, its rows gaining `entry`, and the dashboard its panels.

## Shipping logs to Loki

[`examples/observability/`](../examples/observability/) runs divisor in Docker
Compose with two Backends, [Grafana Alloy](https://grafana.com/docs/alloy/)
shipping its logs to Loki, and Prometheus scraping `/metrics`:

| File | Role |
| --- | --- |
| [`examples/observability.config.yaml`](../examples/observability.config.yaml) | The divisor config: Access log on, Monitoring server on `0.0.0.0:8001` |
| [`examples/observability/compose.yaml`](../examples/observability/compose.yaml) | divisor, two `traefik/whoami` Backends, Loki, Alloy, Prometheus |
| [`examples/observability/config.alloy`](../examples/observability/config.alloy) | The log pipeline |
| [`examples/observability/prometheus.yml`](../examples/observability/prometheus.yml) | The scrape config |

```bash
cd examples/observability
docker compose up -d
curl http://localhost:8080/hello
```

The pipeline keys on the stdout/stderr split. Docker keeps the two streams
apart, and Alloy's `loki.source.docker` exposes which one a line came from as
`__meta_docker_container_log_stream`; `config.alloy` turns that into a `log`
label, so the Access log and the Application logs land in Loki as separate
streams:

| Container stream | Loki stream | Pipeline |
| --- | --- | --- |
| stdout | `{service="divisor", log="access"}` | Line timestamp taken from `time` |
| stderr | `{service="divisor", log="app"}` | Line timestamp taken from `time`; `level` becomes a label |

Access log fields stay in the line rather than becoming labels (`client_ip`
and `path` would explode Loki's stream count); LogQL's `json` parser reads
them at query time. Query Loki (`http://localhost:3100`, or through Grafana)
with, for example:

```logql
# Every request that failed
{service="divisor", log="access"} | json | status >= 500

# Requests per status over the last 5 minutes
sum by (status) (count_over_time({log="access"} | json [5m]))

# p99 duration per Backend
quantile_over_time(0.99, {log="access"} | json | unwrap duration_ms [5m]) by (backend)

# Application warnings and errors
{service="divisor", log="app", level=~"warn|error"}
```

The pipeline expects JSON Application logs, the default; with
`logging.format: console` the `log="app"` stream still arrives, unparsed.

### Other platforms

The same split works wherever the platform keeps stdout and stderr apart.

- **Kubernetes**: `kubectl logs` and the pod log API merge the two streams,
  so a collector reading through the API (Alloy's `loki.source.kubernetes`)
  cannot tell them apart. Tail the node's pod log files instead
  (`/var/log/pods/*/*/*.log`, Alloy's `local.file_match` and
  `loki.source.file` on a DaemonSet): the container runtime writes each line
  with its stream, and `stage.cri {}` in `loki.process` extracts it as
  `stream`, which `stage.labels { values = {stream = ""} }` makes a label to
  match `{stream="stdout"}` on.
- **systemd**: journald keeps both streams under the unit without recording
  which one a line came from. Tell them apart by shape (below), or give the
  Access log its own destination with `StandardOutput=` in the unit (see
  [Running divisor with systemd](deployment/systemd.md)).
- **Anywhere the stream is lost**, tell the lines apart by shape: an Access
  log line never has a `level` or `msg` key, and a JSON Application log line
  always has both.
