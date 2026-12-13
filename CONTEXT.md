# Divisor

A layer-7 HTTP load balancer. Clients send requests to divisor; divisor picks a Backend and forwards the request to it.

## Language

### Load balancing

**Backend**:
An upstream HTTP server at one Backend address that divisor forwards client requests to, with its own Probe, liveness, connection pool, and stats row. Every Backend comes from a Backend entry. Two Backends may share an address (the same entry listed twice): they share a server, a legitimate way to double that server's share of traffic.
_Avoid_: server, upstream, target, node

**Backend entry**:
One item of the config's `backends` list. It yields exactly one Backend, at its `url`, unless it is a Resolved entry.
_Avoid_: backend config, backend definition, upstream block

**Resolved entry**:
A Backend entry with `resolve: true`: divisor looks its hostname up in DNS and every IP address in the answer is a Backend on the entry's port. Every key of the entry (weight, connection settings, Probe settings) applies to each of them, so under w-round-robin its share of traffic grows with the number of addresses. It takes the name's IPv4 addresses, and its IPv6 addresses only when it has no IPv4 one, so a dual-stack server is one Backend, not two. The set follows the Lookups: an address the latest answer no longer holds is removed, and one that comes back later is a new Backend. To such a Backend, `Host` under `server.host_header: backend`, and in every Probe, is the entry's `host:port`, not the resolved address.
_Avoid_: dynamic backend, DNS backend, service discovery, server template

**Lookup**:
One DNS query for a Resolved entry's hostname, repeated every `resolve_interval` (5s by default) on its own timer and never part of a Probe round; the first runs at boot, or inside the Reload that adds the entry. A Lookup that fails, or takes longer than 5 seconds, keeps the entry's Backends as they are, however long it keeps failing: Probes still decide which are Alive. One that finds no address keeps them too, until every Lookup has found none for 30 seconds; then the entry has no Backends.
_Avoid_: discovery, refresh, re-resolve, DNS poll

**Balancer**:
The algorithm that picks which Backend serves a given request (round-robin, w-round-robin, ip-hash, random, least-connection, least-response-time).
_Avoid_: algorithm, strategy, scheduler

**Pool**:
All configured Backends together with each one's liveness. The Pool runs the Probes, moves Backends between Alive and Down, and tells the Balancer which Backends it may pick from; the Balancer never decides liveness itself.
_Avoid_: server list, server map, registry

**Index**:
A Backend's identity number for the life of the process: its position in the Backend list at boot (the entries in config order, a Resolved entry's Backends by ascending IP address), and a number never used before for a Backend a Reload or a Lookup adds. It never changes when the list is reordered or shrinks, so after the first Backend added it no longer matches the position. Shown as `backend_hash` in `/stats` and as the `index` label, next to `address` and `entry`, on every per-Backend `/metrics` series, so two Backends sharing an address keep separate series. It depends on the process's Reload and Lookup history, so ip-hash never places Virtual nodes by it.
_Avoid_: backend hash, backend ID, position

**Backend address**:
The dialable `host:port` divisor connects to, derived from the config `url` key by validation: an optional `http://` scheme and a bare trailing slash are accepted and stripped, a missing port defaults to 80; a path, query, userinfo, or `https://` scheme is rejected at startup. For a Backend of a Resolved entry it is one resolved IP address with the entry's port.
_Avoid_: backend URL, upstream address

**Address occurrence**:
How many Backends before a Backend in the current Backend list share its Backend address: `0` for the first, `1` for the second. Unlike the Index it comes from the config and the Lookups' latest answers alone, so a Reload or a Lookup can change it, and divisor instances running one config with the same answers and the same Backends Alive route each ip-hash Hash key alike whatever their history.
_Avoid_: duplicate index, ordinal

**Probe**:
A single health-check request (GET on the Backend's `health_check_path`) sent to a Backend on a new connection to decide whether it is Alive. A Probe succeeds when the Backend answers with a 2xx or 3xx status within the Probe timeout (`health_checker_timeout`, one deadline covering dial, write and read; the dial ends after 3 seconds at most, as an Attempt's does); a connection failure, a timeout, or any other status is a failed Probe. A Backend with a `health_check_status` overrides that rule: only that exact status is a successful Probe. Redirects are not followed.
_Avoid_: ping, heartbeat

**Probe round**:
One pass of the Pool's Probe loop, every `health_checker_time`: each registered Backend, Alive or Down, is Probed once and moved between Alive and Down by the result. least-response-time counts time in Probe rounds.
_Avoid_: health check cycle, tick

**Alive / Down**:
The two liveness states of a Backend. Only Alive Backends receive traffic; a Down Backend keeps being probed so it can Rejoin.
_Avoid_: healthy/unhealthy, up/dead

**Rejoin**:
A Down Backend returning to the traffic rotation after a successful Probe.
_Avoid_: recovery, re-add

**Pending request**:
A request divisor has forwarded to a Backend and not yet received the response for; a Streamed response stays pending until its stream ends, and a WebSocket until it closes. It is what least-connection counts and compares, and what least-response-time weighs each Score by — not TCP connections.
_Avoid_: in-flight request, active connection, open connection

**Score**:
What least-response-time compares: a moving average of a Backend's recent response times (`RecentResponseTime`), a failed request counting as at least 10s. Each Pick draws two different Alive Backends at random and takes the one with the lower Score × (Pending requests + 1), so a burst of concurrent requests spreads over Backends instead of following the lowest Score. `0` means unmeasured — never answered, or just Rejoined — and an unmeasured Backend competes with the median Score of the measured Alive Backends; while none is measured (a cold start), Pending requests alone decide. Unlike the lifetime average `/stats` reports, it forgets old samples, and it changes only when a request to the Backend finishes.
_Avoid_: weight, rank, latency

**Trial request**:
The one request least-response-time sends, ahead of its two-Backend comparison, to an Alive Backend that traffic bypassed for three Probe rounds: rounds in which requests were routed to other Backends and none to it. A round in which no Backend got a request bypassed none. The two Backends a Pick compares are never the same one, so the worst Backend never wins a comparison: a Trial request is how one penalized by a failure gets measured again. Its response time replaces the Backend's Score instead of averaging into it, so one failed request cannot keep a healthy Backend out of traffic. A Backend still failing costs one request every four Probe rounds that carry traffic: the round that sees the Trial request, then three bypassing it. A Trial request an `OnRequest` Middleware answers never reached the Backend, so the next request takes it.
_Avoid_: probe request (a Probe is the health check), retry

**Attempt**:
One try of a client request at one Backend. A request usually has one Attempt; a Retry adds another, at another Backend.
_Avoid_: try, call, upstream request

**Connection failure**:
An Attempt that fails before a connection to the Backend exists: the Backend refuses it, resets it while it is being opened, or does not answer within the dial timeout (3s; a dial that the `proxy_timeout` budget cuts short first is a timeout, answered 504, not a Connection failure). No part of the request has reached the Backend, whatever its method. A Backend with no free connection is not a Connection failure, and neither is a failure on a connection that was already open, nor an Attempt whose request took a connection, on its first send or on a Repeat, whatever its last error, nor a dial that failed because divisor itself ran out of descriptors, buffers or local ports.
_Avoid_: connect error, dial error, unreachable (the client-facing 502 covers more than this)

**Retry**:
Sending a client request to another Alive Backend after a Connection failure, at most twice per request, so a Backend that just stopped costs the client latency instead of an error. Nothing else is retried on another Backend. A Retry never changes liveness: only a Probe moves a Backend to Down.
_Avoid_: failover (traffic moving after a Backend goes Down), redispatch, resend

**Repeat**:
fasthttp sending an idempotent request (GET, HEAD, PUT, QUERY) again to the same Backend, within one Attempt, after the connection it went out on failed; an Attempt sends a request at most `max_idemponent_call_attempts` times. A Repeat follows a send that reached a connection, so an Attempt with a Repeat is never a Connection failure and never Retried, even when the Repeat cannot connect: the Backend may have received the request.
_Avoid_: resend, re-send, try, retry (a Retry goes to another Backend)

**Client IP**:
The address divisor takes as the client's: the TCP peer, unless that is a Trusted proxy, in which case the rightmost entry of the `X-Forwarded-For` chain it sent that is not a Trusted proxy's address. When every entry is a Trusted proxy's address it is the leftmost one, an entry that is not an address ends the search at the last address before it, and without a chain it is the TCP peer. It is written one way per address, as a TCP peer's is. It is ip-hash's Hash key unless `ip_hash.header` names one the request carries, what the Access log's `client_ip` and `$remote_addr` carry, and what a Middleware reads from `ctx.RemoteIP()`. An `X-Forwarded-For` from any other peer never decides it, and with `server.trusted_proxies` empty, the default, it is always the TCP peer.
_Avoid_: real IP, remote address, origin IP

**TCP peer**:
The address the connection to divisor comes from. It alone decides whether the sender is a Trusted proxy, it is what divisor appends to `X-Forwarded-For`, and it is what `server.max_conns_per_ip` counts. It is the Client IP too, except behind a Trusted proxy.
_Avoid_: remote address, connection IP, peer IP

**Trusted proxy**:
A TCP peer whose address is in `server.trusted_proxies`. Divisor passes on the Forwarding headers it sends instead of replacing them, and reads the Client IP from its `X-Forwarded-For`. With the list empty, the default, no peer is one: divisor is the first proxy the client reaches.
_Avoid_: upstream proxy, edge proxy, front proxy

**Forwarding headers**:
every `X-Forwarded-*` header but `X-Forwarded-For` (`X-Forwarded-Proto`, `X-Forwarded-Host`, `X-Forwarded-Port`, `X-Forwarded-Prefix`, `X-Forwarded-Ssl`...), plus `Forwarded`, `Front-End-Https` and `X-Url-Scheme`: the headers that tell a Backend how the client reached the first proxy. Divisor deletes every one a client sent, underscore spellings (`X_Forwarded_Proto`) included, then sets the first two, and does neither to what a Trusted proxy sent. `X-Forwarded-For` is not one of them: it is a chain divisor always appends to.
_Avoid_: proxy headers, X-headers

**Hash key**:
The value ip-hash places a request by: the value of the header `ip_hash.header` names, byte for byte from the header's first line as the client (or a Trusted proxy) sent it, when the request carries it non-empty; else the Client IP. A Middleware's `OnRequest` runs after the Pick, so it cannot change it. A Retry reads it again from the request as divisor prepared it and `OnRequest` left it, so a header either rewrote moves the Retry off the value's Backend. Never logged or exported: it may be an API key.
_Avoid_: hash value, affinity key, sticky key

**Virtual node**:
One of the several positions a Backend occupies on the ip-hash ring so that Hash keys spread evenly across Backends; a Backend leaves or rejoins the ring with all of its virtual nodes at once. Placed by the Backend address and Address occurrence (`addr#0`, `addr#1`), never by Index.
_Avoid_: replica, vnode

**TLS termination**:
Divisor decrypts client TLS itself; traffic from divisor to Backends is always plaintext HTTP. Divisor never speaks TLS to a Backend.
_Avoid_: end-to-end TLS, TLS passthrough (neither exists here)

**Middleware**:
A user-supplied Go snippet, declared in the config file, that runs before and/or after proxying and may mutate the request or response. Each config entry is constructed once at startup by its `New` function and that single instance serves every request concurrently; it must not keep the request context beyond the hook that received it.
_Avoid_: plugin, hook, interceptor

**Short-circuit**:
A Middleware answering the request itself: from `OnRequest`, so the Backend is never asked, or from `OnResponse`, replacing the Backend's answer (typically a failure, or a Streamed response before its first body byte) with a response of its own. Divisor sends that response unchanged, and no later Middleware runs: from `OnRequest`, the Middlewares after it (and no `OnResponse` at all); from `OnResponse`, the Middlewares before it in config order, since `OnResponse` runs in reverse order.
_Avoid_: handled, override, fallback, intercept, abort

**Request sequence number**:
The position of an Attempt among all Attempts divisor has routed to one Backend since the process started: the first is 1, every later one is exactly one higher, and no two Attempts at the same Backend share a number. It equals the Backend's total request count at the moment the Attempt was counted, so a request a Middleware short-circuits, or an Attempt that ended in a Connection failure and was Retried elsewhere, still consumes a number and the Backend sees a gap. A Retry carries the number of the Backend it goes to. Two Backends each have their own sequence; it restarts at 1 with the process. Exposed as the `$incremental` custom-header variable.
_Avoid_: incremental counter, request counter, request ID

**Access log**:
One JSON line per request divisor answers, written to stdout, describing who asked and how it was served: Client IP, the Trusted proxy it came through when the TCP peer is one (`trusted_proxy`), method and path as the client sent them (the path raw, without its query: not percent-decoded or normalized; a Middleware rewrite is not logged), status, the Backend of its last Attempt (the one that served it, failed last, or that a Middleware short-circuited) and that Attempt's Request sequence number, the Backend's entry when it is a Resolved entry (`backend_entry`), the Backends whose Attempts failed before it in Attempt order (`failed_backends`, only when the request was Retried), duration (every Attempt included), and bytes out. Still one line per request however many Attempts it took. A Streamed response's line is written when its stream ends, so it covers the whole stream. A WebSocket's line is written when it closes: status 101, the duration of the whole WebSocket, bytes out to the client after the `101`, and `bytes_in`, the bytes to the Backend after the handshake, a field no other line has. Off by default. Application logs go to stderr; the access log is the only thing on stdout.
_Avoid_: request log, traffic log

**Application log**:
What divisor logs about itself — startup, Backends going Down and Rejoining, Reloads, shutdown — written to stderr only, JSON by default (`logging.format`, `logging.level`). Never mixed with the Access log, so each stream can be routed on its own.
_Avoid_: app log, error log, system log

**Monitoring server**:
The separate HTTP listener (`monitoring.host`/`monitoring.port`, `localhost:8001` by default) serving the stats dashboard, `/stats`, Prometheus `/metrics`, and the `/healthz` and `/ready` probe endpoints. Neither probe endpoint depends on Backend liveness. `monitoring.disabled: true` turns it off, probe endpoints included.
_Avoid_: admin server, metrics server, stats server

**Streamed response**:
A Backend response divisor forwards to the client as bytes arrive instead of buffering it whole — what Server-Sent Events and large downloads need. Opt-in (`server.streaming`); once on, a response streams when it is an event stream (`text/event-stream`) or declares no length, and every other response is still buffered. `OnResponse` sees its status and headers, never its body, and can still Short-circuit before the first body byte; a client disconnect aborts the Backend stream.
_Avoid_: SSE mode, passthrough, chunked mode

**WebSocket handshake**:
A client's HTTP/1.1 GET asking to switch its connection to the WebSocket protocol (`Connection: Upgrade`, `Upgrade: websocket`). Divisor forwards it to one Backend like any request, and only that Backend's `101` with `Upgrade: websocket` makes the switch; any other answer goes back as an ordinary response. It is the only connection upgrade divisor forwards.
_Avoid_: upgrade request, WebSocket request

**WebSocket**:
A client connection divisor has switched after a Backend answered its WebSocket handshake with `101`. From then on divisor copies bytes both ways between the client and one connection to that Backend and reads no frame, until either side closes, no byte has passed for the idle timeout, or Graceful shutdown begins. Not a stream: that word means a Streamed response.
_Avoid_: tunnel, upgraded connection, socket, stream

**Response batching**:
The HTTP/1.1 handler yielding (`runtime.Gosched()`) after it serves a buffered response and before fasthttp writes it, so the other requests that are ready run first and the responses go out together. On by default when Go runs divisor on 2 CPUs or fewer (`GOMAXPROCS` at startup), never above; `server.disable_response_batching` turns it off. Measured to raise requests per second on 1 and 2 CPUs for fan-in and independent clients alike, with no cost found for a lone client (ADR 0010). A Streamed response never batches.
_Avoid_: the yield, Gosched optimization, write coalescing

**Reload**:
Applying an edited config file to a running divisor without restart: only the Backend entries, the Probe settings and `resolve_interval` may change; an edit touching any other key — or an invalid new config — is rejected as a whole, divisor keeps serving with the old config and logs why. A Backend entry left as it was keeps its Backends (liveness, stats) even if it moved in the list; a changed entry is a new entry, so the old one's Backends are removed and the new one's added. Triggered by SIGHUP or by a change to the config file, including a ConfigMap update (which replaces the file rather than writing it); a burst of changes is one Reload.
_Avoid_: hot reload, live update, refresh

**Certificate reload**:
Divisor re-reading the TLS certificate and key at the configured paths and serving the new pair to the TLS handshakes that follow, without restart. Not a Reload: no config key changes, and each succeeds or fails on its own. A pair that does not load is not served: divisor keeps the certificate it has and logs why. Triggered by SIGHUP, and by divisor checking the files on its own once a minute.
_Avoid_: certificate rotation (the renewal tool rotates; divisor reloads), hot certificate swap, TLS reload

**Certificate file check**:
Divisor's own Certificate reload trigger: once a minute, fixed, it reads the certificate and key files and reloads them only when their bytes changed. It logs only a changed pair, so a pair left broken is reported once, and its next run completes a renewal caught half-written. Needs no signal, so it works where SIGHUP does not exist (Windows).
_Avoid_: certificate poller, file watch (the config file watch is a Reload trigger), periodic reload

**Graceful shutdown**:
How divisor stops on SIGTERM or SIGINT: `/ready` answers 503, no new connections are taken, and divisor exits once every request it has begun to serve has its full response, within `server.graceful_shutdown_timeout`. It never forwards a request it cannot answer: a request that arrives on a connection divisor is closing is dropped unhandled, so it never reaches a Backend. The exceptions are an event stream (a Streamed response of `text/event-stream`) and a WebSocket, which never end by themselves: when the drain begins divisor cuts every open event stream and closes every open WebSocket, each with its Access log line, and returns from the drain once those lines are written. Later, an event stream is cut as it opens and a WebSocket handshake whose Backend answers `101` gets 503 instead, so their clients reconnect elsewhere. A Streamed response of any other type is waited for like any request.
_Avoid_: graceful stop, soft shutdown

### Integration testing

**Integration suite**:
The black-box test suite in which divisor and its Backends each run as Docker containers and tests drive real HTTP traffic from outside.
_Avoid_: e2e suite, docker tests

**Echo backend**:
The purpose-built test Backend image that identifies which instance served a request and echoes the request back (method, headers, body), with knobs for delay and forced failure, plus an endpoint that streams Server-Sent Events.
_Avoid_: mock server, stub, fake

**Scenario**:
One divisor configuration under test (Balancer type × HTTP version × TLS on/off). A Scenario owns one divisor container plus its Echo backends; tests grouped under a Scenario share them.
_Avoid_: fixture, environment, setup

**Failover**:
Traffic rerouting to the remaining Alive Backends after a Backend goes Down.
_Avoid_: fallback

**Spec-red**:
A test written against agreed 1.0 spec behavior that has not shipped yet; it skips unless explicitly opted into, so the blocking CI job stays green while the spec gap stays tracked. Shipping the behavior removes the marker and the test starts gating PRs.
_Avoid_: born-red, expected-failure, xfail

### Release benchmark

**Release benchmark**:
The performance comparison run for each stable divisor release: every Contender serves the same traffic, one after another, on one machine in one run, so its numbers compare Contenders with each other and never with an earlier run's numbers.
_Avoid_: perf test, load test, benchmark suite

**Contender**:
One proxy measured in a Release benchmark, configured by the Equivalent setup: the divisor being released, Caddy, nginx and Traefik.
_Avoid_: competitor, target, subject

**Equivalent setup**:
How every Contender is configured so they all do the same work: round-robin over the same Backends, HTTP/1.1 without TLS towards clients and Backends with keep-alive on both sides, `X-Forwarded-For` added, no access logging, the same CPU and memory, active health checks at the same interval where the proxy has them, and otherwise each proxy's own defaults. No config file is shared; each proxy states the same setup in its own config language.
_Avoid_: same config, identical config, tuned config

**Workload**:
One traffic shape every Contender serves in a Release benchmark: Throughput (a fixed number of keep-alive connections sending as fast as they can) or Fixed-rate latency (a constant request rate well below every Contender's maximum).
_Avoid_: scenario (an Integration suite term), test case, profile

**Benchmark backend**:
The purpose-built Backend every Contender forwards to in a Release benchmark. It answers every request, Probes included, with the same small fixed body and does as little work as it can, so it is never what limits a Contender.
_Avoid_: echo backend (the Integration suite's), mock server
