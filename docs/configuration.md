# Configuration

Divisor reads one YAML file. This page lists every key it accepts, section by
section. Ready-made configs live in [`examples/`](../examples/), and
[`advanced.config.yaml`](../examples/advanced.config.yaml) sets every key
outside `middlewares` with a comment (`backends[].health_check_status`
commented out); [`middleware.config.yaml`](../examples/middleware.config.yaml)
declares Middlewares.

Each table gives, per key:

- **Type**: `string`, `int`, `bool`, `list`, `map`, or `duration`, a Go
  duration string such as `500ms`, `30s`, `5m` or `1h30m`
- **Default**: the value used when the key is absent; `required` keys have none
- **Since**: the divisor release that introduced the key
- **Reload**: `yes` when a [Reload](#reload) applies a change to the key;
  `no` when the change needs a restart

## Command-line flags

| Flag | Description | Default |
| --- | --- | --- |
| `--config` | Path to the config file; use an absolute path | `./config.yaml` |
| `--version` | Print the version and exit | - |

## Minimal config

`port` and at least one Backend are the only required keys;
[`basic.config.yaml`](../examples/basic.config.yaml) is a complete config with
little more than that.

## Top-level settings

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `port` | string | required | 0.1.0 | no | Port divisor listens on for clients. A number such as `8000` is fine |
| `host` | string | `0.0.0.0` | 0.1.0 | no | Address divisor listens on for clients. The default accepts IPv4 traffic from other hosts; the Monitoring server stays on `localhost`. An IPv6 address works too, bare or in brackets (`"::1"` or `"[::1]"`). divisor exits at startup when the port is already in use |
| `type` | string | `round-robin` | 0.1.0 | no | The Balancer: `round-robin`, `w-round-robin`, `ip-hash`, `random`, `least-connection` or `least-response-time`; any other value is a startup error |
| `ip_hash.header` | string | - | 1.2.0 | no | Under `type: ip-hash`, the request header whose value picks the Backend in place of the client's address; a request without it, or with it empty, is picked by its address. Must be a header name; under any other `type` it is a startup error. See [ip-hash on a request header](#ip-hash-on-a-request-header) |
| `health_checker_time` | duration | `5s` | 0.1.0 | yes | Interval between Probe rounds; each round Probes every Backend, Alive and Down, all at the same time, and each Probe opens a new connection. `0` or negative means the default (30s before 1.2.0) |
| `health_checker_timeout` | duration | `5s` | 1.0.0 | yes | Bound on each Probe as a whole (connect, send, answer); connecting ends after 3 seconds at most, and for a Backend listed by hostname that includes looking the name up. A slower answer is a failed Probe. `0` means the default; negative is a startup error |
| `resolve_interval` | duration | `5s` | 1.2.0 | yes | Interval between DNS lookups of every `resolve: true` entry (see [Backends from DNS](#backends-from-dns)); each lookup that answers with addresses makes the entry's Backends that set. `0` means the default; negative is a startup error |

The [examples README](../examples/README.md#choosing-the-right-algorithm) has
a table for choosing a Balancer.

### ip-hash on a request header

By default `ip-hash` sends each client to a Backend by the client's address
(see [The Client IP behind a trusted proxy](#the-client-ip-behind-a-trusted-proxy)).
`ip_hash.header` names a request header to use instead, such as a tenant ID or
an API key, so every request with the same value reaches the same Backend
whatever address it comes from:

```yaml
type: ip-hash
ip_hash:
  header: X-Tenant-ID
```

- **The value** is the header's first line as the client sent it, compared
  exactly: `Acme` and `acme` go to Backends of their own, and a value with
  commas is one value. Any header name works, `Host` included, which keeps each
  host name on one Backend.
- **Without the header**, or with it empty, the request goes by the client's
  address as before. So an app's own session cookie or session header cannot
  make sessions sticky: the request that creates the session has no value yet,
  and the next one, carrying it, may go to another Backend.
- **Clients choose the value**, so a client can choose its Backend. It spreads
  requests; it does not keep anyone out.
- **One busy value** puts all its requests on one Backend: divisor does not
  move part of them elsewhere when that Backend is loaded. Pick a header with
  many values.
- **Middlewares come too late to change it**: divisor picks the Backend before
  any `OnRequest` runs, so a header a Middleware sets does not move the request.
- **Retries and replicas**: a request [retried](#retry) after a failed
  connection goes to the Backend its value maps to once the failed one is
  Down, and several divisor instances running the same config send a value to
  the same Backend while the same Backends are Alive on each.
- **A Retry reads the header again**, from the request as divisor and your
  Middlewares changed it. When that changed the value, the Retry goes by the
  new one (or by the client's address if the header is gone), so it may land on
  another Backend than the value's: with `X-Forwarded-For`, which divisor
  appends to; `Host` under `server.host_header: backend`; a header a Middleware
  rewrites or removes. A Retry happens only in the seconds before a stopped
  Backend is marked Down, and the request is still answered.
- Divisor never writes the value to a log, `/metrics` or `/stats`: it may be
  an API key.

## Backend settings

Each `backends` entry is one Backend, with its own Probe, connection pool and
stats row. An entry with `resolve: true` is one Backend per address its
hostname resolves to instead: see [Backends from DNS](#backends-from-dns).

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `backends` | list | required | 0.1.0 | yes | The Backends; at least one |
| `backends[].url` | string | required | 0.1.0 | yes | The Backend address, `host:port`; see [Validation rules](#validation-rules) for what is accepted |
| `backends[].resolve` | bool | `false` | 1.2.0 | yes | `true` looks the `url`'s hostname up in DNS at startup and every `resolve_interval`, and makes every address in the answer a Backend of its own on the `url`'s port, each with its own health checks and stats; every other key of the entry applies to each of them. Takes the IPv4 addresses, or the IPv6 ones when the name has none. A lookup that fails keeps the entry's Backends; one that finds no address keeps them for 30 seconds. See [Backends from DNS](#backends-from-dns). On a `url` whose host is an IP address it is a startup error |
| `backends[].health_check_path` | string | `/` | 0.1.0 | yes | Path each Probe requests with a `GET`; it must start with `/`, anything else is a startup error. Redirects are not followed |
| `backends[].health_check_status` | int | any 2xx or 3xx | 1.0.0 | yes | The exact status a Probe must answer (e.g. `204`); any other status is a failed Probe. Must be 200-599; `0` means unset |
| `backends[].weight` | int | - | 0.1.0 | yes | Share of traffic under `w-round-robin`, which requires a positive weight on every Backend (a single Backend may leave it unset: it defaults to `1`); only the ratio counts, so `100` and `200` share traffic like `1` and `2`. Above `1000` once every weight is divided by their greatest common divisor is a startup error. On a `resolve: true` entry it is the weight of each of its Backends, so the entry's share grows with its number of addresses. Other Balancers ignore it |
| `backends[].max_conn` | int | `512` | 0.1.0 | yes | Max connections divisor opens to this Backend; an open Streamed response holds one. An open [WebSocket](#websockets)'s connection is not counted. `0` or negative means the default |
| `backends[].max_conn_timeout` | duration | `30s` | 0.1.0 | yes | How long a request waits for a free connection when all `max_conn` are busy. `0` or negative means the default |
| `backends[].max_conn_duration` | duration | `10s` | 0.1.0 | yes | A connection to the Backend is closed once it has been open this long. It does not apply to an open [WebSocket](#websockets)'s connection. `0` or negative means the default |
| `backends[].max_idle_conn_duration` | duration | `10s` | 0.1.0 | yes | An idle connection to the Backend is closed after this long. `0` or negative means the default |
| `backends[].max_idemponent_call_attempts` | int | `5` | 0.1.0 | yes | How many times divisor sends an idempotent request (`GET`, `HEAD`, `PUT`) to this same Backend, the first send included, when its connection fails once the request is on it. These sends again, Repeats, never go to another Backend: that is the [Retry](#retry), for a request divisor could not connect to its Backend at all. The key is spelled `idemponent`. `0` or negative means the default |

A Reload compares entries as a whole: an entry left as it was keeps its
Backends, while a changed entry gets new ones.

### Backends from DNS

One hostname can stand for several servers: the pods of a Kubernetes
Deployment behind a headless Service, or the containers of a Docker Compose
service scaled with `--scale`. Listed as an ordinary entry, such a name is one
Backend: divisor spreads that Backend's connections over the addresses, with
one health check, one liveness and one stats row for all of them, so the
Balancer cannot choose among the servers. With `resolve: true`, divisor looks
the name up itself, a **lookup**, and makes every address in the answer a
Backend of its own:

```yaml
backends:
  - url: app:8080
    resolve: true
```

- **One Backend per address**, at that address and the entry's port, with its
  own health checks, liveness, connections, `/stats` row and metric series.
  The Balancer picks among them like among listed Backends. An address listed
  twice in one answer is one Backend.
- **Every key of the entry applies to each of its Backends**:
  `health_check_path`, `health_check_status`, the connection keys and
  `weight`. Under `w-round-robin` the weight counts per Backend, not per
  entry: two entries with the same weight, one resolving to three addresses
  and the other to one, split traffic 3 to 1.
- **The Backends follow the answer**, with no Reload: divisor looks the name
  up again every `resolve_interval` (5s by default). A new address is
  health-checked first and gets traffic once a health check succeeds. An
  address the answer no longer holds is removed at once; the requests it is
  serving finish. An address that comes back later is a new Backend, with
  fresh stats and a new `backend_hash`. Each change is logged as
  `Lookup applied`, with the addresses added and removed.
- **One address family**: divisor takes the name's IPv4 addresses, and its
  IPv6 addresses only when it has no IPv4 one, so a server with both is one
  Backend. A name with only IPv6 addresses works too.
- **A lookup that fails keeps the Backends**: no answer within 5 seconds, a
  DNS server that cannot be reached or answers with an error. The entry keeps
  the Backends it has, however long the failures last, and health checks
  still decide which of them get traffic. A failed IPv4 query is a failed
  lookup: divisor never switches to the IPv6 addresses because of it. The log
  has `Lookup failed, divisor keeps the entry's Backends`, with the `error`,
  when the failures start and when the error changes, and
  `Lookup succeeded again` when they stop.
- **No address for 30 seconds empties the entry**: an answer that the name
  does not exist, or has no address, keeps the Backends too at first, so a
  moment when every server fails its readiness at once does not turn into
  `503`s. Once every lookup for 30 seconds in a row has found no address, the
  entry has no Backends, and the log has
  `Lookup found no address for 30 seconds, the entry has no Backends`, with
  the addresses `removed`. A failed lookup in between starts the 30 seconds
  again. The next answer with addresses fills the entry. Without this rule a
  stale address could stay for ever, and a platform may give it to another
  app.
- **At startup** divisor looks every `resolve: true` entry up before it
  serves, so its first health checks cover the addresses; a DNS server that
  does not answer delays startup by up to 5 seconds. An entry whose lookup
  fails, or finds no address, starts with no Backends, with a warning
  (`Lookup failed, the entry starts with no Backends` or
  `Lookup found no address, the entry starts with no Backends`), and the first
  lookup that finds addresses fills it. Until then, with no other Backend
  Alive, divisor answers `503`.
- **`Host`**: wherever divisor would send a Backend's own address as `Host`
  (under `server.host_header: backend`, for a request that came without a
  `Host`, and in every health check), a Backend of a `resolve: true` entry
  gets the entry's `host:port` (`app:8080`), not its IP address. Turning
  `resolve` on changes nothing the Backends see.
- **`server.dns_cache_duration` does nothing** for such an entry: its
  Backends are addresses, which divisor never resolves again. It still
  applies to every Backend listed by hostname.
- **Reload**: `resolve_interval` and every key of the entry are reloadable.
  An entry left as it was keeps its Backends, their liveness and stats, and
  the Reload does not look it up. A changed entry, `resolve` turned on or off
  included, is a new entry: the Reload looks its name up, its Backends are
  health-checked and join before the old entry's Backends leave, so there is
  no moment without them. When that lookup fails, or finds no address, the
  Reload is still applied: if the changed entry has the same `url` as the
  one it replaces, it keeps that entry's addresses (Backends with the new
  settings, health-checked before they get traffic) as that entry would
  have, the 30 seconds without an address included; otherwise it starts
  with no Backends, and the next lookups fill it.
  `Reload applied` lists the Backend addresses added and removed. A changed
  `resolve_interval` takes effect at once: the next lookup comes one new
  interval after the Reload.
- **Not supported**: a DNS service that answers with a different subset of
  its addresses each time. Each address that drops out of an answer is
  removed and comes back as a new Backend, so the Backends and their stats
  would churn on every lookup. Kubernetes and Docker answer with every
  address.
- Divisor asks the operating system's resolver (on Linux, `/etc/resolv.conf`
  and `/etc/hosts`). There is no key to choose a DNS server, the address
  family or the 5-second limit, and the records' TTL is not used:
  `resolve_interval` decides how often divisor asks.
- `resolve: true` on a `url` whose host is an IP address is a startup error
  naming the entry's index.

A server that stops without warning stays in the answer until it is gone
from DNS and divisor has looked the name up again, and gets requests
meanwhile, until a health check marks it Down. When divisor cannot connect to
it, it sends the request to another Backend (a [Retry](#retry)), but a request
already sent on a connection divisor had open to it gets `502`, as for any
Backend that stops.

## Monitoring settings

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `monitoring.host` | string | `localhost` | 0.1.0 | no | Address the Monitoring server listens on. Set `0.0.0.0` when an orchestrator probes `/healthz` and `/ready` from outside the host. Takes an IPv6 address like `host`, and a port already in use is a startup error too |
| `monitoring.port` | string | `8001` | 0.1.0 | no | Port the Monitoring server listens on |
| `monitoring.disabled` | bool | `false` | 1.2.0 | no | `true` turns the Monitoring server off: nothing listens on `monitoring.host`/`monitoring.port`, so there is no dashboard, `/stats`, `/metrics`, `/healthz` or `/ready`. Leave it on where an orchestrator probes divisor (the Helm chart and the Kubernetes example do) |

What the Monitoring server serves is in [Observability](observability.md).

## Logging settings

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `logging.format` | string | `json` | 1.0.0 | no | Application log encoding on stderr: `json` or `console` |
| `logging.level` | string | `info` | 1.0.0 | no | Minimum Application log level: `debug`, `info`, `warn`, `error`, `dpanic`, `panic` or `fatal` |
| `logging.access_log` | bool | `false` | 1.0.0 | no | Write the Access log, one JSON line per answered request, to stdout |

There is no file logging: Application logs go to stderr and the Access log to
stdout. The field reference is in [Observability](observability.md).

## Server settings

Every `server` key needs a restart to change. Divisor serves HTTP/1.1 with
fasthttp and HTTP/2 with Go's `net/http`; a key marked *HTTP/1.1 path only* has
no effect under `http_version: http2`.

### Protocol and TLS

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `server.http_version` | string | `http1` | 0.3.0 | no | `http1` (HTTP/1.1; `http1.1` is accepted too) or `http2`; any other value is a startup error. `http2` requires `cert_file` and `key_file`, and also answers HTTP/1.1 clients over TLS |
| `server.cert_file` | string | - | 0.3.0 | no | TLS certificate file. Divisor serves TLS when both `cert_file` and `key_file` are set; one set without the other, a missing file, or a pair that does not load, is a startup error. Divisor re-reads both files on `SIGHUP` and checks them once a minute, so a renewed certificate at the same path is served without a restart (a [Certificate reload](#certificate-reload)); a pair that does not load is logged and the running certificate stays, and open connections are not interrupted. Changing the path itself needs a restart |
| `server.key_file` | string | - | 0.3.0 | no | TLS private key file for `cert_file`, re-read with it. Changing the path needs a restart |
| `server.tls_min_version` | string | runtime default | 1.0.0 | no | Minimum accepted TLS version: `"1.2"` or `"1.3"` (quote it); any other value is a startup error. Only matters when TLS is served |
| `server.http2.max_concurrent_streams` | int | `250` | 1.0.0 | no | Max concurrent streams a client may open per HTTP/2 connection. HTTP/2 path only. `0` or negative means the default; above `2147483647` is a startup error |

### Connections

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `server.concurrency` | int | `262144` | 0.3.0 | no | Max client connections served at once. A client connection carrying an open [WebSocket](#websockets) is not counted. HTTP/1.1 path only. `0` or negative means the default |
| `server.max_idle_worker_duration` | duration | `10s` | 0.3.0 | no | How long an idle worker of the connection worker pool is kept. HTTP/1.1 path only. `0` or negative means the default |
| `server.tcp_keepalive_period` | duration | Go's `15s` | 0.3.0 | no | TCP keep-alive period for accepted client connections, on both paths. `0` or negative keeps Go's default |
| `server.disable_keepalive` | bool | `false` | 0.3.0 | no | Close each client connection after its first response |
| `server.disable_response_batching` | bool | `false` | 1.1.0 | no | Turn off response batching. Divisor batches only when Go runs it on 2 CPUs or fewer (`GOMAXPROCS` of 2 or less): on a machine or CPU set (`docker run --cpuset-cpus`) with 2 CPUs or fewer, under a CPU limit of 2 or less such as Kubernetes `limits.cpu: 1` (Go rounds a limit under 2 up to 2), or with the environment variable `GOMAXPROCS` set to 2 or less. It then lets the other ready requests run before it writes each response, so the responses go out together: measured to raise the requests per second it serves and lower latency under load, whether one client holds many connections or many clients hold one each, with no measured cost for a single client. On 3 CPUs or more divisor never batches, so this key changes nothing there. HTTP/1.1 path only |
| `server.disable_retry` | bool | `false` | 1.2.0 | no | `true` turns off the [Retry](#retry): a request whose Backend divisor cannot connect to gets `502` at once instead of going to another Alive Backend. Changing it needs a restart |
| `server.disable_websockets` | bool | `false` | 1.2.0 | no | `true` stops divisor from forwarding [WebSockets](#websockets): a WebSocket handshake (the request a client sends to open a WebSocket: a `GET` with `Connection: Upgrade` and `Upgrade: websocket`) reaches the Backend as a plain `GET` without its `Upgrade` header, as in divisor 1.1. Changing it needs a restart |
| `server.websocket_idle_timeout` | duration | `5m` | 1.2.0 | no | Closes a [WebSocket](#websockets) after this long with no byte passed on in either direction, or with a write to one side blocked that long (a peer that stopped reading). Any byte counts, ping and pong frames included, so an app that pings more often keeps its WebSockets open; an app silent for longer needs a larger value. No other timeout applies to an open WebSocket: `read_timeout`, `write_timeout`, `idle_timeout` and `backends[].max_conn_duration` do not. `0` means the default; negative is a startup error; there is no unlimited setting. Changing it needs a restart |
| `server.max_conns_per_ip` | int | unlimited | 1.0.0 | no | Max concurrent connections from one address. It counts the address a connection comes from, before any request is read, so behind a proxy it limits the proxy, not its clients (see [The Client IP behind a trusted proxy](#the-client-ip-behind-a-trusted-proxy)). A client's open [WebSocket](#websockets) counts until it closes. HTTP/1.1 path only. `0` or negative means unlimited |
| `server.max_requests_per_conn` | int | unlimited | 1.0.0 | no | Max requests served on one keep-alive connection before it is closed. HTTP/1.1 path only. `0` or negative means unlimited |
| `server.read_buffer_size` | int | `4096` | 1.0.0 | no | Per-connection read buffer in bytes; it bounds the request header size, so raise it for large cookies or JWTs. HTTP/1.1 path only. `0` or negative means the default |
| `server.write_buffer_size` | int | `4096` | 1.0.0 | no | Per-connection write buffer in bytes. HTTP/1.1 path only. `0` or negative means the default |

### Timeouts and limits

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `server.read_header_timeout` | duration | `10s` | 1.2.0 | no | Time allowed to read an HTTP/1.1 request's headers, from when the connection opens or, on a keep-alive connection, from the request's first byte. A slower client is disconnected, so clients that send headers slowly cannot pile up connections. A shorter `read_timeout` lowers it to that value. HTTP/2 clients are bounded by `idle_timeout` instead. `0` means the default; negative is a startup error |
| `server.read_timeout` | duration | unlimited | 0.3.0 | no | Time allowed to read a request body once its headers are in. For an HTTP/1.1 client under `http_version: http2` it bounds the whole request instead, headers included, from where `read_header_timeout` starts. The default leaves it unlimited, so slow large uploads keep working. `0` means unlimited |
| `server.write_timeout` | duration | unlimited | 0.3.0 | no | Time allowed to write a response. A non-zero value also caps a whole [Streamed response](#streamed-responses). `0` means unlimited |
| `server.idle_timeout` | duration | `120s` | 0.3.0 | no | How long a keep-alive connection waits for its next request before divisor closes it. An HTTP/2 connection waits whenever no request is in progress on it, and a request is in progress only once all its headers are in, so this also bounds an HTTP/2 client that sends its headers slowly. `0` means the default; negative is a startup error |
| `server.proxy_timeout` | duration | `60s` | 1.0.0 | no | Bound on the time a request spends at its Backends (connecting and the full round trip); expiry answers `504`. One bound covers every attempt: a [Retry](#retry) gets only what is left of it, so a request never outlasts it by being Retried. Connecting to a Backend also ends after 3 seconds, which counts as a failed connection (`502`, or a Retry); a connection attempt this bound cuts short answers `504`. For a Streamed response it bounds the time to the status and headers, and for a [WebSocket](#websockets) the time to the Backend's answer to its handshake. `0` or negative means the default: there is no unlimited setting, so a hung Backend cannot hold a connection forever |
| `server.max_request_body_size` | int | `4194304` (4 MiB) | 1.0.0 | no | Max request body in bytes; a larger body is answered `413` and never reaches a Backend. `0` or negative means the default |
| `server.graceful_shutdown_timeout` | duration | `30s` | 1.0.0 | no | Budget for draining in-flight requests on `SIGINT`/`SIGTERM`; hitting it makes divisor exit with status 1. Open event streams are cut (see [Streamed responses](#streamed-responses)) and open WebSockets are closed (see [WebSockets](#websockets)) when the drain begins, each with its Access log line, so a restart never waits for them; a WebSocket handshake its Backend accepts after that is answered `503` instead, so its client reconnects to another instance. `0` means the default; negative is a startup error |
| `server.dns_cache_duration` | duration | `60s` | 1.0.0 | no | How long the IP address of a Backend listed by hostname is reused, by the proxy and by Probes, before resolving again. Set a few seconds when Backend IPs churn, e.g. Kubernetes pods listed by name. Does nothing for a `resolve: true` entry, whose Backends are addresses (see [Backends from DNS](#backends-from-dns)). `0` means the default; negative is a startup error |

### Streaming

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `server.streaming` | bool | `false` | 1.0.0 | no | Forward a Backend response as its bytes arrive when it is `text/event-stream` or has no `Content-Length`; every other response is buffered. See [Streamed responses](#streamed-responses) |
| `server.stream_idle_timeout` | duration | `5m` | 1.0.0 | no | Ends a Streamed response after this long with no data from the Backend, or with a write to the client blocked (a client that stopped reading). `0` means the default; negative is a startup error; there is no unlimited setting |

The two keys that decide what a Backend learns about the client's request,
`server.host_header` and `server.trusted_proxies`, are in
[Forwarding](#forwarding).

Header names are always normalized to canonical form (`x-api-key` →
`X-Api-Key`) on both the request and the response, as RFC 9110 §5.1 makes them
case-insensitive; Middleware lookups such as
`ctx.Request.Header.Peek("X-Api-Key")` therefore match whatever case the
client sent.

## Forwarding

**Upgrading from 1.1 or earlier behind a load balancer that terminates TLS?**
Name it in `server.trusted_proxies` when you upgrade. Divisor now sets
`X-Forwarded-Proto` on every request, and behind such a load balancer
divisor's own listener is plain HTTP, so its value is `http`. It replaces the
load balancer's `X-Forwarded-Proto: https` unless the load balancer is a
**trusted proxy**: a proxy in front of divisor whose address is in
`server.trusted_proxies`, and whose forwarding headers (every `X-Forwarded-*`
header but `X-Forwarded-For`, plus `Forwarded`, `Front-End-Https` and
`X-Url-Scheme`) divisor passes on
instead of replacing. Without that, an app that redirects plain HTTP to HTTPS
(Rails `force_ssl`, Django `SECURE_SSL_REDIRECT`) answers every request with a
redirect to HTTPS, and the site never loads. See
[Behind another proxy](#behind-another-proxy).

The other change since 1.1: a Backend receives the `Host` the client sent, not
its own address. `server.host_header: backend` brings the old `Host` back.

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `server.host_header` | string | `client` | 1.2.0 | no | The `Host` a Backend receives: `client` forwards the `Host` the client sent, its port included (on HTTP/2, the client's `:authority`); `backend` replaces it with the Backend's address, as divisor 1.0 and 1.1 did. A request that arrives without a `Host` (HTTP/1.0) gets the Backend's address under both. Health checks always send the Backend's address. For a Backend of a `resolve: true` entry, the Backend's address here is the entry's `host:port`, not its IP address. Any other value is a startup error |
| `server.trusted_proxies` | list of strings | `[]` (trusts nobody) | 1.2.0 | no | The trusted proxies: the addresses of the proxies in front of divisor, as CIDRs (`10.0.0.0/8`, `fd00::/8`) or bare IPv4/IPv6 addresses (one address). A request whose connection comes from one of them keeps the forwarding headers it carries (every `X-Forwarded-*` header but `X-Forwarded-For`, plus `Forwarded`, `Front-End-Https` and `X-Url-Scheme`); divisor sets `X-Forwarded-Proto` or `X-Forwarded-Host` only where it sent none with a value. Divisor also reads the client's address for such a request from the `X-Forwarded-For` header it carries, instead of taking the proxy for the client (see [The Client IP behind a trusted proxy](#the-client-ip-behind-a-trusted-proxy)). From any other address divisor removes the forwarding headers, sets its own two, and takes the address the connection comes from as the client's. An entry that does not parse is a startup error naming its index |

### What a Backend receives

- **`Host`**: the `Host` the client sent, port included; on HTTP/2, the
  client's `:authority`. Only the header changes: the request still goes to
  the Backend divisor picked. Under `server.host_header: backend`, the
  Backend's own address (`host:port`, as in `backends[].url`), as in 1.0 and
  1.1, and for a [Retry](#retry) the address of the Backend it goes to. A
  request without a `Host`, which only HTTP/1.0 allows, gets the Backend's
  address under both values. A Backend of a `resolve: true` entry gets the
  entry's `host:port` instead of its IP address (see
  [Backends from DNS](#backends-from-dns)).
- **`X-Forwarded-Proto`**: `https` when divisor was started with `cert_file`
  and `key_file`, else `http`. It depends on how divisor was started, not on
  the request, so on `http_version: http2` it is always `https`.
- **`X-Forwarded-Host`**: the client's `Host`, under both `host_header`
  values, so a Backend that receives its own address in `Host` can still
  learn the hostname. Not set on a request without a `Host`.
- **Every other forwarding header**: any `X-Forwarded-*` header but
  `X-Forwarded-For` (`X-Forwarded-Port`, `X-Forwarded-Prefix`,
  `X-Forwarded-Ssl`, `X-Forwarded-Scheme`...), plus `Forwarded`,
  `Front-End-Https` and `X-Url-Scheme`: never set by divisor. Frameworks read
  them for the scheme or the URLs they build: Ruby Rack (and so Rails) reads
  `X-Forwarded-Ssl: on` even ahead of `X-Forwarded-Proto`, and Spring and
  Werkzeug read `X-Forwarded-Prefix`.
- **What the client sent for all of these is removed**, every line of each,
  also when the client names them in its `Connection` header, and also when
  it spells them with underscores (`X_Forwarded_Proto`), which some Backends
  (CGI, PHP, Python WSGI, Ruby Rack) read as the same header. A client cannot
  make a Backend believe a plain request was HTTPS, or put its own hostname in
  the links and redirects the Backend builds. A trusted proxy's are kept: see
  below.
- **`X-Forwarded-For`**: the chain the request carried, with the address its
  connection came from appended, as before; see
  [Custom headers](#custom-headers).

[Custom headers](#custom-headers) have the last word: one named like any of
these, `Host` included, replaces divisor's value. A Middleware's `OnRequest`
sees the request with these headers already set, and what it changes is what
the Backend receives (see [Middleware](middleware.md#onrequestctx)).

### Behind another proxy

When divisor runs behind another proxy, such as a cloud load balancer, a
Kubernetes Ingress controller or a CDN, the client reached that proxy, not
divisor: the proxy knows the scheme and hostname the client used, and divisor
may only see plain HTTP from the proxy. List the addresses its connections to
divisor come from in `server.trusted_proxies`:

```yaml
server:
  trusted_proxies:
    - 10.0.0.0/8      # the load balancer's subnet
    - 192.168.1.10    # one proxy
    - fd00::/8
```

For a request whose connection comes from a trusted proxy:

- Its forwarding headers reach the Backend exactly as the proxy sent them, comma-separated chains and repeated lines included.
- Divisor sets its own `X-Forwarded-Proto` or `X-Forwarded-Host`, each on its
  own, only when the proxy sent no line of it with a value: none, or only
  empty ones, which divisor's value replaces. One line with a value keeps
  every line the proxy sent. The other headers never count: a proxy that
  sends only `Forwarded: proto=https` still gets `X-Forwarded-Proto: http`
  beside it, so have it send `X-Forwarded-Proto` too, or have the app read
  `Forwarded`.
- The client's address is read from the `X-Forwarded-For` header the proxy
  sent, so the Access log, `ip-hash` and `$remote_addr` see the client and
  not the proxy: see
  [The Client IP behind a trusted proxy](#the-client-ip-behind-a-trusted-proxy).
- Trust depends only on the address the connection comes from, never on a
  header, so a client cannot claim to be the proxy. An IPv4 address that
  arrives in IPv6 form (`::ffff:10.0.0.5`) matches an IPv4 entry.

Each entry is a CIDR or a single address, IPv4 or IPv6. A CIDR with host bits
set (`10.1.2.3/8`) means its range (`10.0.0.0/8`). A hostname, a port, an
address in brackets (`[::1]`), a zone (`fe80::1%eth0`), a range written as
two addresses (`10.0.0.1-10.0.0.9`), or spaces around the entry fail startup
with an error naming the entry's index:
`server.trusted_proxies: entry at index 2 is neither a CIDR nor an IP address, got "10.0.0.0/33"`.
An IPv4 range written in IPv6 form must stay inside `::ffff:0:0/96`
(`::ffff:10.0.0.0/104` is `10.0.0.0/8`); a wider one, such as
`::ffff:0:0/80`, fails startup too, since it would trust IPv6 addresses and
no IPv4 one.
The list is empty by default: divisor trusts nobody, which is right when
clients connect to it directly.

**Keep the list as narrow as your proxies.** Every address in it may set these
headers for the requests it sends, and name the client those requests come
from. A list as wide as `0.0.0.0/0` lets every IPv4 client do both (`::/0`
every IPv6 one), so a client can again make a Backend believe a plain request
was HTTPS, or choose the hostname in its links. It can also choose its own
`client_ip` in the Access log and the Backend `ip-hash` sends it to, by
sending an `X-Forwarded-For` header. Name the proxies' own addresses or
subnet, never the networks your clients come from. Two more rules for the
list, about what your proxies write into `X-Forwarded-For`, are in
[What the trusted proxy list has to get right](#what-the-trusted-proxy-list-has-to-get-right).

### The Client IP behind a trusted proxy

The **Client IP** is the address divisor takes as the client's. The Access
log writes it as `client_ip`, the `ip-hash` Balancer picks the Backend by it,
the `$remote_addr` [custom header](#custom-headers) carries it, and a
[Middleware](middleware.md#onrequestctx) reads it from `ctx.RemoteIP()`.

When clients connect to divisor directly, the Client IP is the **connecting
address**: the address the connection comes from. Behind a proxy the
connecting address is the proxy's, for every client. So when it is a trusted
proxy's (an address in `server.trusted_proxies`), divisor reads the Client IP
from the `X-Forwarded-For` header the proxy sent. That header is a chain of
addresses separated by commas: each proxy a request passes through appends
the address it received the request from.

- Divisor reads the chain from the right and passes over every entry that is
  a trusted proxy's address. **The Client IP is the rightmost entry that is
  not one.** Entries further left are never used: a client can write them
  itself.
- When every entry is a trusted proxy's address, the Client IP is the
  leftmost entry, so a service inside a listed range that calls through the
  proxy keeps its own address.
- An entry that is not an IP address (`unknown`, a hostname, nothing between
  two commas) ends the search. The Client IP is then the last address before
  it: the entry to its right, or the connecting address when it was the
  rightmost entry. Divisor never steps over such an entry to an address
  further left.
- Without an `X-Forwarded-For` header, as on a proxy's own health checks, the
  Client IP is the connecting address.

With `10.0.0.0/8` listed and a connection from the proxy `10.0.0.5`:

| The proxy sent | Client IP | Why |
| --- | --- | --- |
| `X-Forwarded-For: 203.0.113.9` | `203.0.113.9` | The only entry, and not a trusted proxy's address |
| `X-Forwarded-For: 198.51.100.1, 203.0.113.9` | `203.0.113.9` | The rightmost entry; the client may have written the one to its left |
| `X-Forwarded-For: 203.0.113.9, 10.0.0.7` | `203.0.113.9` | `10.0.0.7` is a trusted proxy's address, so it is passed over |
| `X-Forwarded-For: 10.0.0.7, 10.0.0.8` | `10.0.0.7` | Every entry is a trusted proxy's address: the leftmost |
| `X-Forwarded-For: 203.0.113.9, unknown, 10.0.0.7` | `10.0.0.7` | The search ends at `unknown`: the last address before it |
| `X-Forwarded-For: 203.0.113.9, unknown` | `10.0.0.5` | The search ends at the rightmost entry: the connecting address |
| no `X-Forwarded-For` | `10.0.0.5` | The connecting address |

For a request whose connecting address is not a trusted proxy's, the header
decides nothing, whatever it carries: the Client IP is the connecting
address. With the list empty, the default, that is every request.

**How the chain is read.** Every `X-Forwarded-For` line of the request counts,
in the order the lines arrived, as one chain; an empty line is skipped. The
chain is read as the request arrived, so also when the proxy names
`X-Forwarded-For` in its `Connection` header, which leaves the Backend only
the entry divisor appends. There is no limit on the number of entries. An
entry is read in each of these forms:

| Form | Entry | Read as |
| --- | --- | --- |
| An IPv4 address | `203.0.113.9` | `203.0.113.9` |
| An IPv4 address with a port | `203.0.113.9:51234` | `203.0.113.9` |
| An IPv6 address | `2001:db8::1` | `2001:db8::1` |
| An IPv6 address in brackets | `[2001:db8::1]` | `2001:db8::1` |
| An IPv6 address in brackets with a port | `[2001:db8::1]:443` | `2001:db8::1` |
| An IPv6 address with a zone, in brackets or not | `fe80::1%eth0` | `fe80::1` |

A port is read on an IPv4 entry and on an IPv6 entry in brackets. An IPv6
address without brackets is read whole, since it cannot carry a port:
`2001:db8::1:443` is the address `2001:db8::1:443`. Anything else is not an
address and ends the search, for example a hostname with or without a port,
an IPv4 address in brackets, or a port that is not a number up to 65535.

**Each address is written one way**, however the proxy spelled it: an IPv4
address that arrives in IPv6 form (`::ffff:203.0.113.9`) as IPv4
(`203.0.113.9`), an IPv6 address in lowercase and in its shortest form
(`2001:DB8:0:0:0:0:0:1` as `2001:db8::1`). One client is one `client_ip` and
one `ip-hash` key, and reaches the same Backend whether it connects directly
or through the proxy. An entry is compared with the list in that form too:
`::ffff:10.0.0.7` is a trusted proxy's address under `10.0.0.0/8`.

**What stays the connecting address.** Three things never use an address read
from the chain:

- Trust: only the connecting address decides whether a request comes from a
  trusted proxy.
- The entry divisor appends to `X-Forwarded-For`. The Backend receives the
  chain as the proxy sent it, ports and brackets included, with the proxy's
  address appended (`203.0.113.9, 10.0.0.5`), so a Backend that reads the
  chain itself still sees every proxy on the way.
- `server.max_conns_per_ip`, which counts connections before any request is
  read: behind a proxy it limits the proxy, not its clients.

The Access log keeps the connecting address too: a line whose connection came
from a trusted proxy has it as `trusted_proxy`, beside `client_ip` (see
[Access log fields](observability.md#access-log-fields)). The two are equal
when the chain named no other address. Divisor writes no other log line and
counts no metric for that case.

### What the trusted proxy list has to get right

A list that is too wide hands the Client IP to clients, as
[Keep the list as narrow as your proxies](#behind-another-proxy) says. So do
two mistakes that a narrow list can still make, and divisor cannot detect
either:

- **Every listed proxy has to append the address it saw.** Divisor takes the
  rightmost entry for the address the proxy received the request from. A
  proxy that sends the client's `X-Forwarded-For` on unchanged lets every
  client choose its Client IP by sending that header. An AWS Application
  Load Balancer does so when its `X-Forwarded-For` processing mode is
  `preserve`: do not list one in that mode.
- **The list has to name every address your proxies write into the chain**,
  not only the addresses their connections come from. Google Cloud's external
  Application Load Balancer appends two entries, the client's address and then
  the address of its own forwarding rule (`<client>, <load balancer>`). Until
  that second address is in the list, it is the Client IP of every request.

**A load balancer that passes TCP through** without reading the requests (a
network load balancer, for example in front of a divisor that terminates TLS
itself) adds no `X-Forwarded-For`, so the Client IP stays the connecting
address: the load balancer's, unless the load balancer keeps the client's
address on the connection. Do not list it: the only `X-Forwarded-For` that
arrives through it is the one the client wrote.

### Health checks and host allow-lists

A Probe is divisor's own request, not a client's: it always sends the
Backend's address as `Host` (the entry's `host:port` for a `resolve: true`
entry), under both `host_header` values, and no forwarding headers. An app that accepts only the hostnames it knows (Django
`ALLOWED_HOSTS`, for one) now accepts proxied requests, which carry the
client's `Host`, but still rejects the Probe, which keeps the Backend Down.
Exempt its health path (`backends[].health_check_path`) from that check, or
add the Backend's address to the list.

## Custom headers

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `custom_headers` | map | - | 0.1.0 | no | Headers set on every request sent to a Backend: header name to one special variable. A custom header replaces a same-named header, whether the client sent it or divisor set it (`Host` and the [forwarding headers](#forwarding) included) |

**Special variables**, the only values accepted (anything else is a startup
error):

- `$remote_addr`: the Client IP: the address the connection comes from, or
  the client's address read from `X-Forwarded-For` when the connection comes
  from a trusted proxy (see
  [The Client IP behind a trusted proxy](#the-client-ip-behind-a-trusted-proxy))
- `$time`: the request time, always UTC in RFC 3339 with milliseconds, e.g.
  `2026-08-23T09:41:07.123Z`
- `$uuid`: a new UUID per request
- `$incremental`: the Request sequence number, unique and increasing per
  Backend for the life of the process

Divisor always forwards `X-Forwarded-For`: the address the connection comes
from is appended to any chain the request carried
(`chain-as-sent, connecting-address`), so a Backend reads the rightmost entry
as the address divisor actually saw. That entry is the connecting address
also behind a [trusted proxy](#behind-another-proxy), a proxy listed in
`server.trusted_proxies`: the Client IP divisor reads from such a proxy's
chain decides `client_ip`, `$remote_addr` and the `ip-hash` Backend, and the
Backend receives `client, proxy`. A chain from any other address is passed on
the same way and decides nothing: the Client IP is then the connecting
address. A custom header named `X-Forwarded-For` replaces that chain.

[`production.config.yaml`](../examples/production.config.yaml) sets `$uuid`, `$time` and
`$incremental`, and leaves `X-Forwarded-For` to divisor.

## Middlewares

| Key | Type | Default | Since | Reload | Description |
| --- | --- | --- | --- | --- | --- |
| `middlewares` | list | - | 0.6.0 | no | The Middlewares, run in list order on the request and in reverse order on the response |
| `middlewares[].name` | string | required | 0.6.0 | no | Identifies the Middleware in logs; required even when `disabled` |
| `middlewares[].disabled` | bool | `false` | 0.6.0 | no | Skip this entry; a disabled entry needs neither `code` nor `file` |
| `middlewares[].code` | string | - | 0.6.0 | no | Inline Go source; set exactly one of `code` and `file` |
| `middlewares[].file` | string | - | 0.6.0 | no | Path to a Go source file; set exactly one of `code` and `file` |
| `middlewares[].config` | map | - | 0.6.0 | no | Free-form values handed to the Middleware's `New`; the only place unknown keys are allowed |

How to write one is in [Middleware](middleware.md);
[`middleware.config.yaml`](../examples/middleware.config.yaml) declares
several.

## Validation rules

Divisor validates the whole file at startup and exits non-zero on the first
error, naming it. A Reload applies the same rules and is rejected on any error,
except that it does not read the certificate files; a
[Certificate reload](#certificate-reload) does.

- **Unknown keys are errors**: a misspelled or removed key anywhere in the
  config (`proxy_timout`, `disable_header_names_normalizing`, ...) fails
  startup with the offending key and line, instead of being silently ignored.
  `middlewares[].config` stays free-form
- **Backend address**: `backends[].url` must be a dialable `host:port`. An
  optional `http://` scheme and a bare trailing slash are accepted and
  stripped, and a missing port defaults to `80`. A path, query, or userinfo is
  rejected at startup, and so is `https://`: divisor does TLS termination
  itself and always speaks plain HTTP to Backends
- **HTTP/2 requires TLS**: `server.http_version: http2` requires both
  `cert_file` and `key_file`; there is no cleartext HTTP/2
- **Weighted round-robin**: every Backend needs a positive `weight`, except
  that a single Backend's unset `weight` defaults to `1`, and no `weight` may
  exceed `1000` once every weight is divided by their greatest common divisor
- **Middlewares**: each needs a `name`, and either `code` or `file` (not both)
  unless `disabled: true`
- **Custom headers**: values accept only the four special variables
- **Forwarding**: `server.host_header` must be `client` or `backend`, and each
  `server.trusted_proxies` entry a CIDR or a single IP address; an invalid
  entry is named by its index
- **Backends from DNS**: `resolve: true` needs a hostname in `url`, not an IP
  address; the entry is named by its index
- **ip-hash on a header**: `ip_hash.header` needs `type: ip-hash`, and must be
  a header name: letters, digits and ``!#$%&'*+-.^_`|~``, no spaces or colon
- **Negative durations**: `health_checker_timeout`, `resolve_interval`,
  `server.read_header_timeout`, `server.idle_timeout`,
  `server.graceful_shutdown_timeout`, `server.dns_cache_duration`,
  `server.stream_idle_timeout` and `server.websocket_idle_timeout` reject a
  negative value instead of falling back to the default

## Reload

Divisor applies an edited config file without a restart when it receives
`SIGHUP` or notices the file change (a Kubernetes ConfigMap update included).
Only the keys marked `yes` in the Reload column may change: `backends`,
`health_checker_time`, `health_checker_timeout` and `resolve_interval`. An
edit touching any other key, or an invalid new config, is rejected as a whole;
divisor keeps serving the running config and logs why, naming every
restart-only key that changed. Writing out a default explicitly is no change.
A Backend entry left as it was keeps its Backends, their liveness and stats,
even if it moved in the list. A rejected edit changes nothing rather than
applying only its reloadable part, so divisor never runs a mix of the old and
the new file. A `resolve: true` entry needs no Reload to follow its name's
addresses; what a Reload does to one is in
[Backends from DNS](#backends-from-dns).

With TLS on, `SIGHUP` also re-reads the certificate and key: a
[Certificate reload](#certificate-reload), a separate step with its own log
line.

## Certificate reload

With TLS on, divisor re-reads `server.cert_file` and `server.key_file` while it
runs and serves a renewed pair without a restart: a **Certificate reload**.
Renew the certificate at the same paths, with certbot or another ACME client,
and new connections get it; [systemd](deployment/systemd.md#tls-certificate-renewal)
shows a certbot deploy hook.

- **When**: at once on `SIGHUP`, and by itself once a minute. The minute check
  needs no signal, so a renewal is picked up within about a minute without
  one, Windows (which has no `SIGHUP`) included. An edit of the config file
  does not trigger a Certificate reload.
- **What it serves**: divisor compares both files with what it read last.
  When they changed and the key matches the certificate, every TLS handshake
  after that gets the new certificate, on HTTP/1.1 and HTTP/2. Connections
  already open are not interrupted. An expired certificate is served too, with
  a warning, as at startup.
- **A pair that does not load** (a key that does not match the certificate,
  as when a renewal has written one file and not yet the other, or a missing
  or unreadable file): divisor keeps serving the running certificate and logs
  an error naming why. The minute check tries again, so a renewal caught
  halfway completes by itself, and it logs a pair that stays broken once, not
  every minute; `SIGHUP` logs it every time.
- **Paths are restart-only**: a Certificate reload re-reads the files at the
  paths divisor started with. Pointing `cert_file` or `key_file` at another
  path is a restart-only change, rejected by a Reload like any other.
- **Separate from a Reload**: `SIGHUP` runs both, and each logs its own
  outcome. Neither depends on the other: a rejected Reload does not keep a
  renewed certificate from being served, and a pair that does not load does
  not reject a Reload. A Reload does not read the certificate files at all, so
  a Backend change is applied even while a renewal is writing them.
- **In a container**, mount the directory that holds the files rather than
  each file on its own: a single mounted file keeps its old content once the
  renewal replaces it with a new file, so divisor would keep reading the old
  certificate.

The log lines (Application logs, see [Observability](observability.md#application-logs)):

| Message | Level | When |
| --- | --- | --- |
| `Serving the TLS certificate` | `info` | At startup, with the certificate's expiry in `not_after` |
| `Certificate reload applied` | `info` | A renewed pair is served; `trigger` is `SIGHUP` or `certificate file check`, `not_after` the new expiry |
| `Certificate reload rejected, divisor keeps serving the running certificate` | `error` | The pair did not load; `error` says why, `not_after` is the expiry of the certificate still served |
| `Certificate reload found no change` | `info` | `SIGHUP` found the files unchanged. The minute check logs nothing then |
| `The served TLS certificate has expired` | `warn` | The certificate divisor starts with, or a renewed one it applies, has already expired |

`/metrics` exports the served certificate's expiry, which an alert can watch
whatever stopped the renewal: see
[Certificate expiry](observability.md#certificate-expiry). Without TLS there
is no Certificate reload, no certificate log line and no certificate metric.

## Retry

When divisor cannot open a connection to the Backend it picked for a request,
it sends the request to another Alive Backend instead of answering `502`: a
**Retry**. Divisor cannot connect when the Backend refuses the connection,
resets it while it is being opened, or does not accept it within 3 seconds:
a **Connection failure**. Nothing of the request has reached that Backend
then, so a Retry can never run a request twice, and it applies to every
method, `POST` included. It is on by default; `server.disable_retry: true`
turns it off, and changing that key needs a restart.

- **At most two Retries per request**, each to an Alive Backend the request
  has not tried yet, so a request reaches at most three Backends.
- **One time budget.** Every attempt shares the request's
  `server.proxy_timeout`, counted from when divisor sends the request to the
  first Backend, so the time a Middleware's `OnRequest` takes is not part of
  it. A Retry gets only what is left, and with nothing left the client gets
  `504` without another attempt.
- **Divisor's own limits are not retried.** When divisor itself runs out of
  open files, sockets or local ports while connecting, the request gets `502`
  at once: another Backend would fail the same way.
- **The answer when no attempt succeeds**: `502` when divisor could not
  connect to any Backend it tried, also when no untried Alive Backend was
  left (a single Backend, for one); `504` when `server.proxy_timeout` ran out.
  `503` still means that no Backend was Alive to begin with.
- **The Balancer still chooses**, among the Alive Backends the request has not
  tried. `round-robin`, `random` and `least-connection` pick as usual;
  `w-round-robin` by the weights of the untried Backends; `ip-hash` sends the
  client to the Backend its address (or its
  [`ip_hash.header` value](#ip-hash-on-a-request-header)) maps to once the
  failed Backend is Down, so it lands where it will stay.
  `least-response-time` skips a Backend it is about to measure again after a
  failure (the one request it sends there,
  see [Choosing the right algorithm](../examples/README.md#choosing-the-right-algorithm)),
  and answers `502` when only such Backends are left.
- **Nothing else goes to another Backend.** Once a request was sent on a
  connection, divisor cannot know whether the Backend acted on it, so a
  failure after that (a connection closed or reset before the response, a
  timeout) is answered `502` or `504`, whatever the method. A Backend whose
  `backends[].max_conn` connections are all busy is overloaded, not down, so
  its requests stay with it too.
- **A Backend that stops.** Divisor keeps connections to its Backends open
  between requests. When a Backend stops, a request already sent on one of
  them gets `502`, whatever its method: divisor sends a `GET` again only to
  that same Backend, which is gone (a Repeat,
  `backends[].max_idemponent_call_attempts`).
  The first such failure makes divisor close that Backend's idle connections,
  so the requests after it open a new connection, fail to connect and are
  Retried. In a test that stopped one of three Backends under a steady load
  of `GET`s and `POST`s from 16 clients, 1 to 10 requests per stopped Backend
  got `502` this way, typically 3, out of several hundred; each within
  milliseconds.
- **What a Retry costs**: under a millisecond when the Backend refuses the
  connection; up to 3 seconds when its address no longer answers at all (a
  deleted pod, a stopped container on a Docker network, a machine that is
  off), for every request routed to it until a Probe marks it Down. That
  takes at most `health_checker_time` plus 3 seconds, 8 seconds with the
  defaults, while every other Backend answers its Probe within 3 seconds (a
  round acts once its slowest Probe has answered, which can take
  `health_checker_timeout`); a lower `health_checker_time` shortens it. A
  machine that goes silent leaves divisor's connections to it open: a
  request on one of them, one taken from the idle ones included, gets `504`
  at `server.proxy_timeout` and is not Retried.
- **Liveness is the Probe's.** A failed attempt never marks a Backend Down.
- **Once per request**: Middlewares run once (see
  [Middleware](middleware.md#retries)), the address the connection comes from
  is appended to `X-Forwarded-For` once, the [forwarding headers](#forwarding) are set once,
  and the [custom headers](#custom-headers) `$remote_addr`, `$time` and
  `$uuid` keep one value. So does `Host`: the client's, or the one a
  Middleware set. Under `server.host_header: backend`, and for a request that
  came without a `Host`, `Host` is instead the address of the Backend each
  attempt goes to (for a Backend of a `resolve: true` entry, the entry's
  `host:port`), unless a Middleware set its own. `$incremental` is set per
  attempt, to the Request sequence number at the Backend it goes to.
- **Counting**: every attempt counts in its Backend's request count and
  consumes a Request sequence number there, so a Backend that failed counts a
  request it never served. The Access log still has one line per request, and
  names the Backends that failed in `failed_backends`; the metrics count each
  failed attempt at its Backend and each request once. See
  [Observability](observability.md).

## Streamed responses

With `server.streaming: true`, a Backend response whose `Content-Type` is
`text/event-stream` or that has no `Content-Length` (a chunked body) is
forwarded as its bytes arrive, on HTTP/1.1 and HTTP/2 alike. Every other
response is buffered exactly as with streaming off. A Streamed response:

- must deliver its status and headers within `server.proxy_timeout` (`504`
  otherwise), and ends once the Backend sends nothing, or the client takes
  nothing, for `server.stream_idle_timeout`; while data flows it has no total
  time limit
- is cut by a non-zero `server.write_timeout`, which bounds the whole response
  on both stacks: leave it unset, or set it above your longest stream
- is aborted, Backend connection included, the moment its client disconnects
  (an HTTP/1.1 client half-closing its connection counts as disconnecting)
- never looks complete to the client when it ends any way but the Backend
  finishing it (idle timeout, Backend failure, write timeout, graceful
  shutdown): HTTP/2 resets the stream, HTTP/1.1 closes the connection without
  the final chunk
- holds one Backend connection while open, so `backends[].max_conn` caps
  concurrent streams per Backend
- drops the Backend's trailers
- is cut the moment graceful shutdown begins (`SIGINT`/`SIGTERM`) if it is an
  event stream (`text/event-stream`), with its Access log line, so a restart
  with live Server-Sent Events clients does not wait out
  `server.graceful_shutdown_timeout`; an event stream that opens after that is
  cut as it opens, and the client's EventSource reconnects on its own
- keeps graceful shutdown waiting like any request if it is of any other type,
  such as a download without a `Content-Length`: one still open at
  `server.graceful_shutdown_timeout` makes divisor exit with status 1

On HTTP/1.1, a request pipelined behind an open stream is not served: the
connection closes after the stream and the client must resend it. What a
Middleware sees of a Streamed response is in
[Middleware](middleware.md#streamed-responses).

## WebSockets

A WebSocket is a long-lived connection on which a client and a server both
send messages whenever they like: what a browser opens with
`new WebSocket("wss://...")` for live updates, notifications or chat. The
client opens it with a **WebSocket handshake**, an HTTP/1.1 `GET` with
`Connection: Upgrade` and `Upgrade: websocket`; when the server answers
`101 Switching Protocols`, the connection stops carrying HTTP and carries the
WebSocket instead. Divisor forwards WebSockets with no configuration, under
both `server.http_version` values. `server.disable_websockets: true` turns
this off: a handshake then reaches the Backend as a plain `GET` without its
`Upgrade` header, as in divisor 1.1.

**Upgrading from 1.1?** Two things change with no config edit. A handshake
used to reach the Backend as a plain `GET`, so no WebSocket ever opened
through divisor; now a Backend that accepts it opens one. And a restart now
closes open WebSockets and cuts open event streams at once, instead of
waiting for them (see [On shutdown](#on-shutdown) below).

### The handshake

Divisor takes a request for a WebSocket handshake when it is an HTTP/1.1
`GET` whose `Connection` header lists `upgrade` and whose `Upgrade` header is
`websocket`, in any letter case. A `GET` with a body is never one. Divisor
checks nothing else: `Sec-WebSocket-Key`, `Sec-WebSocket-Version`, `Origin`,
subprotocols and extensions are your Backend's to accept or refuse.

- **It is forwarded like any request.** The Balancer picks its Backend (under
  `ip-hash`, the Backend the client's other requests go to), and the Backend
  receives it prepared as any request is (`X-Forwarded-For`, the
  [forwarding headers](#forwarding), `Host`, your
  [custom headers](#custom-headers)) with `Connection: Upgrade` and
  `Upgrade: websocket` on top. Divisor opens a new connection to the Backend
  for each handshake.
- **The [Retry](#retry) applies**: when divisor cannot connect to the
  Backend, the handshake goes to another Alive Backend, unless
  `server.disable_retry` is set. Once divisor has connected, the handshake is
  never sent again.
- **`server.proxy_timeout`** bounds the wait for the Backend's answer: none
  in time is `504`. Under `least-response-time`, that wait is the response
  time the handshake counts for its Backend, however long the WebSocket then
  stays open.
- **Only the Backend's `101` with `Upgrade: websocket` opens a WebSocket.**
  Any other answer (`400`, `401`, `403`, `426`, ...) goes back to the client
  as an ordinary response, read whole whatever `server.streaming` says. A
  `101` that switches to another protocol is answered `502`.
- **A Middleware** sees the handshake in `OnRequest` and can refuse it, and
  sees the Backend's `101` in `OnResponse`, but no byte after it: see
  [Middleware](middleware.md#websockets).

Once the Backend answers `101`, divisor sends the `101` to the client and
copies bytes both ways between the client and that Backend connection. It
reads no message: subprotocols, extensions and compression pass untouched.

- **Under `http_version: http2`**, a browser opens its WebSocket on an
  HTTP/1.1 connection over TLS, which divisor answers on the same port.
  Divisor does not offer WebSocket over HTTP/2, and a browser that is not
  offered it uses HTTP/1.1 by itself.
- **No other upgrade is forwarded.** A request asking to switch to any other
  protocol (`Upgrade: h2c`, or `websocket` together with another one) reaches
  the Backend as a plain request without its `Upgrade` header, as every
  request did before 1.2, so a client cannot switch its connection to a
  protocol divisor cannot follow.

### How long a WebSocket stays open

A WebSocket ends when the client or the Backend closes its connection or the
connection fails, when no byte has passed for `server.websocket_idle_timeout`
(5 minutes by default), or when divisor shuts down. Either way divisor closes
both connections at once.

- **Any byte keeps it open**, ping and pong frames included, in either
  direction. Most WebSocket libraries can send a ping on an interval; an app
  that sends nothing, pings included, for longer than the timeout needs a
  larger `websocket_idle_timeout`. A peer that stops reading is closed by the
  same timeout: a write to it that stays blocked that long ends the WebSocket.
- **No other timeout applies** once the connection is switched:
  `server.read_timeout`, `server.write_timeout` and `server.idle_timeout` do
  not cut a WebSocket, and `backends[].max_conn_duration` does not close its
  Backend connection.
- **Divisor never writes a WebSocket Close frame.** When divisor ends a
  WebSocket (the idle timeout, a restart, the Backend's connection failing),
  the client sees its connection closed without one, which a browser reports
  as close code `1006`, and has to reconnect. A client that reconnects
  whenever its connection drops handles every case.
- **A Backend that goes Down keeps its open WebSockets**, and so does one
  that a [Reload](#reload) or a DNS lookup removes: they run until they end,
  so a failed health check or a config change disconnects nobody. New
  handshakes go to the Backends in the rotation.

#### On shutdown

When graceful shutdown begins (`SIGINT`/`SIGTERM`), divisor closes every open
WebSocket at once, each with its Access log line, so a restart never waits out
`server.graceful_shutdown_timeout` for them and their clients reconnect to
another instance. A handshake its Backend accepts after that is answered `503`
instead. Open event streams are cut at the same moment (see
[Streamed responses](#streamed-responses)).

### What limits count

- **`server.max_conns_per_ip`** (`http_version: http1`) counts a client's
  open WebSocket, as the client connection it is, until it closes.
- **`backends[].max_conn`** and **`server.concurrency`** do not count it: a
  Backend can hold its `max_conn` connections plus one per open WebSocket.
- **There is no limit of its own** on open WebSockets: only the process's open
  file limit bounds them, two connections each. Watch
  `divisor_open_websockets`, the number open to each Backend (see
  [Observability](observability.md#open-websockets)).
- **An open WebSocket counts as a request in flight at its Backend** until it
  closes, so `least-connection` and `least-response-time` send a Backend that
  holds many of them fewer new requests of every kind.

Each WebSocket gets one Access log line when it closes, with the bytes it
carried each way; [Observability](observability.md#access-log) has the line,
the metrics and the debug line that names why each one closed.

## Buffering limits

- Response streaming is opt-in. With `server.streaming` off (the default),
  the whole Backend response is read before it is sent to the client, so
  Server-Sent Events and other never-ending bodies end with `504` when
  `server.proxy_timeout` expires. Long-polling (a response that does
  eventually end) works either way; set `proxy_timeout` above the poll time.
- Request bodies are never streamed: an upload is buffered whole, up to
  `server.max_request_body_size`, before it is sent to the Backend.
- A client that disconnects does not cancel a buffered Backend request; the
  attempt runs until the Backend answers or `server.proxy_timeout` expires,
  and the result is dropped. A Streamed response is aborted at once.
