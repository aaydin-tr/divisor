# Features — post-1.0

Capabilities divisor does not have, from the post-1.0 review (2026-10-29) and
the items 1.0 deferred. Defects are in [bugs.md](bugs.md); the 1.0 record and
its carry-over items are in [TODO.md](TODO.md).

Priority reflects how much the feature changes what divisor is good for, not
its size. Each entry has the evidence for the gap, a sketch of the shape, and
the decisions it needs before a spec. Specs and tickets go to
`.scratch/<feature>/` as usual ([development/agents/issue-tracker.md](development/agents/issue-tracker.md)).

An entry marked **Reviewed** has been through a critical review (is it needed,
what does it cost, what do other proxies do) and keeps that reasoning, the
parts that were cut included, for the grilling session before its spec.

## Checklist

High
- [x] [F1a — Retry on another Backend when the connection fails](#f1a)
- [x] [F1c — A shorter default Probe interval](#f1c)
- [x] [F1d — A Probe's dial ends when an Attempt's would](#f1d)
- [x] [F2 — TLS certificate reload without a restart](#f2)
- [x] [F3 — Forward the client's Host, X-Forwarded-Proto and X-Forwarded-Host](#f3)
- [x] [F4 — Request metrics: status codes and latency](#f4)
- [x] [F5 — A load-aware least-response-time](#f5)
- [x] [F6 — One Backend per DNS record](#f6)
- [x] [F7 — The Client IP behind a trusted proxy](#f7)
- [x] [F10 — WebSockets](#f10)

Medium
- [x] [F8a — ip-hash on a request header](#f8a)
- [ ] [F9 — Helm chart values for real clusters](#f9)
- [ ] [F16 — Streaming on by default](#f16)
- [ ] [F19 — Large responses are held whole in memory](#f19)

Low (or large and later)
- [ ] [F8b — Sticky sessions by a divisor-set cookie](#f8b)
- [ ] [F11 — Draining a Backend](#f11)
- [ ] [F12 — Slow start](#f12)
- [ ] [F13 — Routing by host or path to several Pools](#f13)
- [ ] [F15 — TLS to Backends](#f15)
- [ ] [F17 — PROXY protocol on the listener](#f17)
- [ ] [F18 — gRPC, and HTTP/2 to Backends](#f18)

Not planned (reviewed and declined)
- [F1b — A failed Attempt triggers an immediate Probe](#f1b): 0.4s gained
  at the defaults; [F1d](#f1d) instead
- [F14 — Per-Backend proxy_timeout](#f14): no use case

Docs
- [ ] [FD1 — A known-limitations page](#fd1)
- [ ] [FD2 — A hardening guide](#fd2)
- [ ] [FD3 — The docs site](#fd3)
- [ ] [FD4 — Deploying your Backends without errors](#fd4)

## Order of work

Put together from the reviews (2026-11-12 to 2026-11-17). Priority says what
matters; this says what comes first, and why.

1. **Docs that help today:** [FD1](#fd1), then [FD4](#fd4) and [FD2](#fd2).
2. **Seeing and shrinking failures:** Concurrent Probe rounds
   ([TODO.md](TODO.md#kubernetes)), then [F1c](#f1c), which depends on them.
   [F4](#f4), at least its failure counters, before [F1a](#f1a), so the
   retry's effect can be measured. Then F1a.
3. **Small and independent, at any time:** [F2](#f2), implemented
   (2026-12-08). [F1d](#f1d) (decided 2026-12-13), for 1.2.0, on its own
   branch.
4. **One release together:** [F3](#f3) and [F7](#f7), which share the
   `trusted_proxies` list. Both are implemented: F3 on 2026-12-06, with the
   list, and F7 on 2026-12-12. Then [F8a](#f8a), which builds on F7's Client
   IP, implemented (2026-12-13) for 1.2.0 with [F1d](#f1d).
5. **Kubernetes:** [F6](#f6) after F1a, implemented (2026-12-10); [F9](#f9)
   gets its own session.
6. **Streams:** [F10](#f10), implemented (2026-12-13), its first ticket
   ending open event streams when the drain begins
   ([TODO.md](TODO.md#streaming)). Next, [F19](#f19) together with
   [F16](#f16) (the flip alone triples the memory of a large response).
   F19's buffer sizing is a one-line fix that can go at once.
7. **On a real request:** [F8b](#f8b) with [F11](#f11), [F12](#f12),
   [F15](#f15) with [F18](#f18), [F17](#f17). [F13](#f13) is revisited when
   the High list is done. [FD3](#fd3) before a public announcement.

---

## High

<a id="f1"></a>
### F1. A failed Backend: retry and faster detection

Reviewed 2026-11-12. The entry was "Retry on another Backend, and passive
ejection": three features in one. It is now [F1a](#f1a) (the retry, High),
[F1c](#f1c) (a shorter default Probe interval: High, nearly free, so first)
and [F1b](#f1b) (faster detection, Medium). Three parts of the old shape were
cut. This section holds what the three entries share. F1b was reviewed and
declined on 2026-12-13; [F1d](#f1d) (a Probe's dial bounded like an
Attempt's) came out of that review.

- **Gap:** failure detection is Probe-only. `Serve` makes one Pick and one
  attempt ([core/balancer.go:104-113](core/balancer.go#L104-L113)), and a
  failed request never touches liveness. ADR 0003 states it: divisor "never
  retries the request on another Backend". With the defaults, a crashed
  Backend's share of requests gets 502 for up to `health_checker_time` +
  `health_checker_timeout` (10s since 1.2.0's [F1c](#f1c), 35s before): a
  quarter of all requests with four Backends.
- **Why it matters:**
  - A load balancer has two jobs: spread load, and hide a Backend failure
    from clients. divisor does the second only once a Probe has noticed.
  - It is not only crashes. Every Backend deploy or restart is a window of
    502s, so the errors are routine, not rare.
  - It is the first test an evaluator runs: start three Backends, kill one,
    watch. nginx with its defaults keeps answering; divisor fails a third of
    the requests for up to 10s (35s before 1.2.0).
  - Clients do not cover it: a browser does not retry a 502.
- **Other proxies** (from their documentation as recalled on 2026-11-12, not
  re-read: confirm before an ADR cites them; the HAProxy row was re-read on
  2026-12-06 from the 3.2 manual, `doc/configuration.txt` at v3.2.0, and its
  source for the `retries` default; the passive ejection column was re-read
  on 2026-12-13, with its sources in [F1b](#f1b)):

  | Proxy | Retry on a connection failure | Passive ejection |
  |---|---|---|
  | nginx | On by default: `proxy_next_upstream error timeout`. A non-idempotent request is not passed on once it was sent (`non_idempotent` lifts that) | On by default: `max_fails=1 fail_timeout=10s`. It is the only health check in open-source nginx (active checks are NGINX Plus). Ignored for a group of one server |
  | HAProxy | `retries 3` by default (`CONN_RETRIES` in its source; the manual names no default), only on connection failures by default (`retry-on conn-failure`: "the connection or the SSL handshake failed and the request could not be sent"), on the same server after a turn-around of min(`timeout connect`, 1s). `option redispatch`, off by default, moves the last retry to another server (`option redispatch <interval>` sets which retries) | Opt-in: `observe` (layer4 or layer7, "disabled" by default, needs health checks) with `on-error`, which acts after `error-limit` consecutive errors (10 by default) and whose default mode `fail-check` then counts one failed health check (one step of `fall 3`) instead of marking the server down |
  | Caddy | Opt-in (`lb_try_duration`, `lb_retries`). A failed dial is always retryable; once connected, only requests matching `lb_retry_match` (GET by default) | Opt-in (`fail_duration`, `max_fails`) |
  | Traefik | Opt-in Retry middleware (`attempts`) | Opt-in since v3.6.0: `passiveHealthCheck` (`maxFailedAttempts` 1 within a `failureWindow` of 10s, out for that long) |
  | Envoy | Opt-in retry policy (`retry_on: connect-failure`) | Opt-in outlier detection, guarded by `max_ejection_percent` (default 10%) and an ejection time that grows with each ejection |

  Every upstream Contender of the Release benchmark (Caddy, nginx, Traefik)
  can retry a connection failure on another server; nginx does by default.
- **Verified in the code** (2026-11-12, fasthttp v1.78.0):
  - fasthttp never retries a failed connection: `transport.RoundTrip`
    returns `retry=false` when `AcquireConn` fails, so refused, dial timeout
    and no free connection reach the client as a 502 after one attempt. It is
    also the one point where no request byte can have reached the Backend,
    which makes a retry safe for any method, POST included.
  - Once the request is written, fasthttp retries GET, HEAD, PUT and QUERY
    (`isIdempotent`) on the same Backend, up to
    `max_idemponent_call_attempts` (default 5), inside the one
    `proxy_timeout` deadline. With `server.streaming` on, a failure while
    reading the response body is not retried (ADR 0007, [F16](#f16)).
  - Re-read on 2026-12-03 (same version): a non-idempotent request is not
    retried at all, not even on `io.EOF` (`retryFunc = isIdempotent`,
    `client.go:1736`). So after a crash each dead pooled connection costs one
    POST a 502 (`ErrConnectionClosed`, not a dial error), and a GET's 5
    attempts can each take another dead pooled connection and run out before
    any dial. `HostClient.CloseIdleConnections` closes only the idle ones.
  - A dial is bounded at 3s (ADR 0003). A refused connection fails at once; a
    black-holed address (a dead node, often a deleted pod's IP) costs the
    whole 3s.
  - One failed Probe marks a Backend Down and one success Rejoins it: there
    is no threshold (`Pool.updateLiveness`). A round Probes one Backend after
    another under `transitionsMu`.
  - The Probe has its own client ([pkg/http/http.go](pkg/http/http.go)), so
    it passes while the Backend's `HostClient` has no free connection.
  - With `server.streaming` on, a connection failure returns from
    `forwardAllowingStream` before any response exists, so a retry needs no
    streaming case.
- **Cut from the old shape, and why:**
  - *Retry on another Backend after the request was sent (idempotent
    methods).* Every attempt shares one `proxy_timeout` budget, so a 504 can
    never be retried: the budget is spent. What is left is a connection reset
    mid-request, which is rare and which fasthttp already retries on the same
    Backend; a retry elsewhere risks running a PUT twice. Reopen only with
    numbers ([F4](#f4)'s `divisor_backend_failures_total{reason}`).
  - *"No free connection" as a retryable failure.* It is saturation, not
    failure. With the defaults (`max_conn: 512`, `max_conn_timeout: 30s`) it
    arrives after a 30s wait, half the `proxy_timeout` budget, and a retry
    moves the overload to the next Backend. A separate decision if it is ever
    wanted.
  - *Passive ejection: N consecutive failed attempts mark a Backend Down.*
    Replaced by [F1b](#f1b) (itself declined on 2026-12-13, where passive
    ejection was weighed again and stayed cut), because:
    - With F1a in place it prevents no errors. It only saves latency, and
      only for a black-holed Backend (3s per attempt): retrying past a
      refused connection costs under a millisecond.
    - It makes request failures a second judge of liveness beside the Probe.
      A Backend whose Probe passes while requests to it fail would be ejected
      and Rejoined every round.
    - Any network blip on divisor's side could mark healthy Backends Down for
      a whole Probe interval. Envoy needs `max_ejection_percent` and growing
      ejection times against that; nginx ignores `max_fails` for a lone
      server.
    - N and its time window are two more knobs to explain.

<a id="f1a"></a>
### F1a. Retry on another Backend when the connection fails

Split from [F1](#f1), which has the evidence and what was cut. Design settled
2026-12-03: [ADR 0011](development/adr/0011-retry-only-on-connection-failure.md)
holds every decision, CONTEXT.md the terms (Attempt, Connection failure,
Retry). Implemented 2026-12-06 (`.scratch/retry/`) for 1.2.0, after
[F4](#f4)'s failure counters. Departures from the ADR, each amended there:
the Access log field kept its name `request_seq`; least-response-time skips a
Backend whose Trial request is due or in flight, and answers 502 when only
such Backends are left; each dial ends after 3s or when the `proxy_timeout`
budget runs out, whichever comes first, a dial the budget cut short answering
504 (ADR 0003 amended); an Attempt that took a connection, on its first
send or on a Repeat, is never Retried, and counts as `other`. The first
Attempt keeps its Backend's whole `proxy_timeout` from when it is forwarded, and with no untried Alive Backend
left the answer is 502 whatever the budget. Hot-path A/B (ADR 0011's
Consequences): Throughput medians 30,325 req/s before and 30,001 after
(−1.1%), inside a run-to-run spread of about 20%; a lean of a few percent
within ABBA blocks (median −3.2%) is not ruled out on the noisy machine.
Accepted as no measurable cost (2026-12-06).

- **Gain:** a crashed, restarting or deploying Backend costs almost no client
  an error while another Backend is Alive. The 502 window becomes added
  latency: nothing for a refused connection, the 3s dial timeout for a
  black-holed one. What is left are the requests already holding a dead
  pooled connection when the Backend stops (see F1, re-read 2026-12-03):
  a POST, and a GET too, since a request that reached a connection may have
  reached the Backend and is never Retried, even when fasthttp's same-Backend
  re-send of it then fails to connect. Measured 2026-12-06 by the integration
  suite's kill-under-load Scenario (`retry_test.go`: three Backends, 16
  clients of mixed GET and POST, one Backend killed, Probes every second),
  80 runs, 40 over HTTP/1.1 and 40 over HTTP/2: 1 to 10 failed requests per
  kill (median 3; 1 in 15 runs, 2 in 12, 3 in 22, 4 in 16, 5 in 11, 6, 7, 9
  and 10 once each), out of 480 to 790 requests; by method 0 to 5 GETs
  (median 1, at least one in 58 of the 80 runs) and 0 to 7 POSTs (median 1).
  Each failed within 50ms with a 502; no request was served twice. A killed
  container's address is black-holed, not refused, so the requests sent to
  it before the Probe marked it Down (32 in every run) each took the 3s dial
  timeout and then succeeded on another Backend.
- **Shape:**
  - When an Attempt ends in a Connection failure (refused, reset during the
    dial, dial timeout), Pick another Alive Backend and try again, whatever
    the method.
  - On by default, as in nginx: the case is safe for every method.
    `server.disable_retry` (restart-only) turns it off.
  - At most 2 other Backends, every Attempt inside the one `proxy_timeout`
    budget. The last Attempt's error decides the answer: 502, or 504 when the
    budget expired.
  - An Attempt that ends with a closed or reset connection, or a failed dial,
    closes that Backend's idle connections, so later requests dial, fail as a
    Connection failure and are Retried.
  - A failed Attempt still feeds the failed Backend's Score
    (`recordFailure`), as today, so least-response-time steers away before
    the Probe notices.
- **Cost:**
  - The retry loop is small and runs only after a failure: the success path
    gains one branch. Measure it A/B anyway, as H5 and the Access log were
    (done: see the Implemented line above).
  - The work was in `ReverseProxyHandler` (since split into
    `ClientRequestHandler` in
    [internal/proxy/client_request.go](internal/proxy/client_request.go) and
    `Attempt` in [internal/proxy/attempt.go](internal/proxy/attempt.go)):
    one per-Backend method owned the whole request (sequence number, Access
    log entry, `preReq` (now `prepareClientRequest`), `OnRequest`, the
    attempt, `OnResponse`, the error answer). `preReq` rewrote `ctx.Request`
    in place, before `OnRequest`: it set `Host`, appends to `X-Forwarded-For` and sets `custom_headers`.
    Handing the request to a second Backend's handler would append
    `X-Forwarded-For` twice, run `OnRequest` twice and write two Access log
    lines. So "the client request, once" has to be split from "the attempt,
    per Backend", in the file that also holds Streamed responses, the Trial
    request and trailers.
  - `Pick` has to exclude tried Backends: a `pool.Balancer` change in all six
    Balancers. Calling `Pick` again and skipping a repeat is not enough,
    because ip-hash returns the same Backend every time. ip-hash can walk the
    ring to the next position an untried Backend owns, which is the Backend
    that client maps to anyway once the failed one is Down.
- **Decided** (2026-12-03, in full in ADR 0011):
  - On by default, one off switch (`server.disable_retry`), no knob for the
    cap of 2.
  - `OnRequest` and `OnResponse` run once per client request. `OnRequest`
    sees the first picked Backend as `Host`, as today; a Retry rewrites
    `Host` only while it still names the failed Backend. After [F3](#f3)
    this holds only under `server.host_header: backend` (ADR 0013).
  - Once per client request: hop-by-hop headers, trailers, URI credentials,
    `X-Forwarded-For`, `$remote_addr`, `$time`, `$uuid`. Per Attempt: `Host`
    and `$incremental`.
  - Every Attempt counts in its own Backend's request count and consumes a
    Request sequence number there. A Trial request that fails to connect
    replaces the Score as any failed one does, and the request is Retried.
  - Access log: one line; `backend` and `request_sequence` are the last
    Attempt's, `failed_backends` lists the earlier ones (omitted when none).
  - For [F4](#f4): the failures counter counts per Attempt at the failed
    Backend (`connect`), `divisor_requests_total` once per client request
    under the last Attempt's Backend, no retries counter. `/stats` keeps its
    request count per Attempt, off `/metrics` (ADR 0014).
  - `pool.Balancer` gains a second method taking the tried Backends; `Pick`
    is unchanged. ip-hash: the ring's next untried owner. w-round-robin: the
    next slot of an untried Backend. least-response-time: two untried
    Backends, no Trial request claimed. The others: their usual Pick over the
    untried Backends.
- **Open:** nothing. HAProxy's row in F1's table was re-read on 2026-12-06;
  the ADR still does not cite it.
- **Docs** (done 2026-12-06): docs/getting-started.md's stopped-Backend step
  ([bugs.md D2](bugs.md#d2)), the Retry section and `server.disable_retry` in
  docs/configuration.md, `failed_backends` and the counting rule in
  docs/observability.md, "hooks run once" and the `Host` rule in
  docs/middleware.md, the client-retry advice in docs/deployment/kubernetes.md,
  the [FD1](#fd1) line, and the Access log and Request sequence number
  entries in CONTEXT.md.

<a id="f1c"></a>
### F1c. A shorter default Probe interval

Split from [F1](#f1). Design settled 2026-12-03. Implemented for 1.2.0,
after Concurrent Probe rounds ([TODO.md](TODO.md#kubernetes)).

- **Gap:** `health_checker_time` defaulted to 30s
  ([pkg/config/config.go:79](pkg/config/config.go#L79)), which with the 5s
  `health_checker_timeout` was the 35s window. HAProxy's default `inter` is
  2s, NGINX Plus's `health_check` interval 5s, a Kubernetes readiness probe's
  `periodSeconds` 10s; Caddy and Traefik default to 30s (recalled, as in F1).
- **Shape:** the default becomes 5s, so the window is 10s. A Probe is one GET
  per Backend per round, so it costs nothing that matters. A one-line change
  that shrinks the 502 window 3.5 times before F1a exists; after F1a it
  shrinks the time a black-holed Backend costs 3s per attempt.
- **Depends on:** Concurrent Probe rounds, its own change, first. The
  dependency is soft: the loop is a `time.Ticker`, which drops the ticks of a
  round that outlasts the interval, so rounds never pile up and 5s is never
  worse than 30s. But with sequential rounds one black-holed Backend holds a
  round for the whole `health_checker_timeout`: every Backend behind it is
  Probed every 10s, not 5s, and `transitionsMu` is held almost all the time.
  The 10s window would be false exactly when a Backend is down.
- **Decided** (2026-12-03):
  - 5s, not 10s: NGINX Plus's value, and what the quickstart already taught.
  - `health_checker_timeout` keeps its 5s default. At 2s, a health endpoint
    that touches a database, or a Backend in a GC pause, would flap, because
    one failed Probe means Down. No "timeout at most the interval" rule: the
    ticker makes it unnecessary, and it would turn a valid
    `health_checker_time: 3s` into a startup error and a rejected Reload.
  - No failure threshold (HAProxy's `fall 3 rise 2`, Kubernetes's
    `failureThreshold: 3`): one failed Probe still means Down, one success
    Rejoins. A threshold of 3 puts the window back at about 20s and adds two
    knobs. A false Down costs one round: lost capacity, pooled connections
    closed on Rejoin, ip-hash clients remapped, a reset Score. Reopen only if
    [F4](#f4)'s numbers or a user report show flapping.
  - least-response-time's Score expiry stays 3 Probe rounds, so a bypassed
    Backend gets its Trial request after about 15s, not 90s.
  - No ADR: a default, reversible in one line. No CONTEXT.md change.
- **Docs and configs:**
  - docs/configuration.md: the row says `5s`, "30s before 1.2.0". A release
    note: a config that does not set the key Probes six times as often;
    `health_checker_time: 30s` restores the old behavior. No migration page.
  - The quickstart, quickstart-local and observability examples and
    docs/getting-started.md drop the key; the failover step says "at most 10
    seconds with the defaults" and names the two keys. The systemd example
    keeps its 10s, the one example of tuning it.
  - The advanced and ip-hash examples move to the new default. The production
    (15s) and least-connection (20s) examples lose their overrides and their
    "more frequent" comments.
  - examples/README.md's "90 seconds" and the 35s window in
    [bugs.md D2](bugs.md#d2) and [FD1](#fd1) follow.
  - The benchmark Contender keeps its explicit 30s, so results stay
    comparable across releases and with Caddy and Traefik.

<a id="f1d"></a>
### F1d. A Probe's dial ends when an Attempt's would

Decided 2026-12-13, in the review that declined [F1b](#f1b), and grilled
again the same day: a Probe also opens a new connection every time, or the
dial bound holds only on the rounds that happen to dial. Implemented for
1.2.0, on its own branch.

- **Gap:** a Probe has one deadline, `health_checker_timeout` (5s), over
  dial, write and read ([pkg/http/http.go](pkg/http/http.go)), while an
  Attempt's dial ends after 3s (ADR 0003). So:
  - A Probe to a black-holed address fails only after the whole 5s. With the
    defaults such a Backend is Down 5 to 10s after it dies, 7.5s on average
    (the model is in F1b). A client that keeps sending pays about one 3s
    stall per 3s of that time.
  - A Probe can call a Backend Alive that no Attempt could connect to: one
    whose connection takes 3 to 5s to open.
  - A Probe does not always dial. Its client keeps a connection for 5s
    (`MaxIdleConnDuration`) and sends no `Connection: close`. Measured
    2026-12-13 with `NewHttpClient` against a local server, 5 Probes per
    interval: 1 connection opened at 1s, 3 at 5s, 5 at 10s. At the 5s
    default it is a race with fasthttp's idle-connection cleaner
    (`connsCleaner`, v1.81.0): the next round starts about a millisecond
    before the connection expires. A Probe on a reused connection to a host
    that went silent writes into the dead connection and waits the whole
    timeout, whatever bounds the dial. (A killed process closes its sockets,
    so the Probe finds its connection closed, fasthttp sends the GET again,
    and that send dials.)
- **Shape:**
  - Every Probe opens a new connection: it sends `Connection: close`.
  - Its dial ends after 3s or when `health_checker_timeout` runs out,
    whichever comes first. Waiting for the health endpoint's answer keeps
    the whole timeout, so F1c's reason for 5s (an endpoint that touches a
    database, a GC pause) is untouched.
  - One function in `pkg/http` decides the dial timeout from the time left,
    and both the Attempt's dialer (`boundDialByRequestTimeLeft`, which keeps
    its error marking) and the Probe's call it.
  - A black-holed Backend, killed or silent, is Down 3 to 8s after it dies,
    5.5s on average: more than F1b's triggered Probe gained (7.1s), with no
    new mechanism.
- **Precedent** (read 2026-12-13 in each project's documentation and
  source):
  - *The dial bound.* HAProxy bounds a check's connect phase by the traffic
    connect timeout: "If set, HAProxy uses min("timeout connect", "inter")
    as a connect timeout for check and "timeout check" as an additional read
    timeout" (`timeout check`, `doc/configuration.txt` at v3.2.0). It does
    so only when `timeout check` is set; otherwise `inter` covers connect
    and read together.
  - *A new connection per check.* Where the check is the judge of liveness
    it is the default:

    | System | Default | Source |
    |---|---|---|
    | Kubernetes kubelet v1.37.4 | New connection per probe, hard-coded | `DisableKeepAlives: true` (`pkg/probe/http/http.go`) |
    | HAProxy v3.5.0 | A dedicated connection per check; reuse is opt-in since 3.2 (`check-reuse-pool`) | `http-check send` "will automatically append a "Connection: close" header" |
    | NGINX Plus | New connection per check | `keepalive_time`: "By default keepalive connections are disabled" |
    | AWS ALB | New connection per check, not configurable | "the load balancer node closes the connection that was established for the health check" |
    | Envoy v1.40.2 | Reuses | `reuse_connection`: "Default is true" |
    | Caddy v2.11.9, Traefik v3.8.2 | Reuse, by construction | The check uses the proxy's own transport, keep-alive on |

    The kubelet's probe dialer exists "to avoid lingering sockets on
    TIME-WAIT state". For divisor a closed Probe connection waits there
    about a minute: some 12 sockets per Backend at the 5s default, 60 at a
    1s interval, counted per Backend address, so far from exhaustion.
- **Decided** (2026-12-13):
  - Every Probe: a round's, the boot's, and those of the Backends a Reload
    or a Lookup adds.
  - A new connection per Probe costs one TCP handshake per Backend per
    round, and the Backend sees `Connection: close` on Probes. Accepted.
  - fasthttp's Repeat stays for a Probe (v1.81.0, `client.go`). A failed
    dial is never sent again (`AcquireConn` fails with `retry=false`), so a
    black-holed Backend is one 3s dial. A Probe whose connection the Backend
    closes or resets before answering is sent again, up to 5 sends inside
    the one Probe timeout, each on its own connection: a GET Attempt is
    Repeated the same way, so the Probe keeps agreeing with traffic. With a
    new connection per Probe the Repeat no longer covers a kept-alive
    connection closed between rounds, only a Backend that drops a new
    connection and answers a later send.
  - For a Backend listed by hostname the 3s includes its DNS lookup:
    fasthttp's dialer resolves inside the dial deadline (`resolveTCPAddrs`).
    A lookup slower than 3s fails the Probe, as it already fails an
    Attempt. No separate allowance: it would make the Probe more patient
    than traffic again. A Resolved entry's Backends are dialed by IP.
  - No key. The 3s is the Attempt's own constant
    (`fasthttp.DefaultDialTimeout`), so the two cannot drift; a key would
    let the Probe disagree with traffic again. A `health_checker_timeout`
    under 3s still bounds the dial.
  - Accepted: a Backend whose connection takes 3 to 5s to open passes Probes
    today and will be Down (every Attempt that needs a new connection to it
    already fails). Raising `health_checker_timeout` no longer buys connect
    time, only time for the answer. A round, or a Reload adding Backends,
    that meets a black-holed address holds `transitionsMu` for 3s, not 5s.
  - No ADR: reversible in a line. ADR 0003's dial paragraph gets a dated
    sentence, with the HAProxy precedent.
- **Tests:** unit tests only, in `pkg/http` beside
  `TestProbeTimeoutBoundsTheDial`. Through `newProbeClient`'s injected dial,
  which records what it is handed and returns at once: 3s under a longer
  Probe timeout, what is left under a shorter one. Against a local server:
  three Probes open three connections. No "Down within N seconds" assertion
  in the integration suite: it would be timing-sensitive on CI, and the kill
  Scenario keeps logging its counts.
- **Next:** a spec and one ticket under `.scratch/probe-dial-bound/`, then
  the implementation.
- **Docs** (with the implementation, not before):
  - CONTEXT.md, Probe: "A single health-check request (GET on the Backend's
    `health_check_path`) sent to a Backend on a new connection", and "one
    deadline covering dial, write and read; the dial ends after 3 seconds at
    most, as an Attempt's does". No new term, and no mention of the Repeat.
  - docs/configuration.md: the `health_checker_time` row adds "each Probe
    opens a new connection". The `health_checker_timeout` row adds
    "connecting ends after 3 seconds at most; for a Backend listed by
    hostname that includes looking the name up". "What a Retry costs" gains
    the bound
    (`health_checker_time` plus 3s: 8s with the defaults) and the lever (a
    lower `health_checker_time`), and one sentence on a host that goes
    silent (see F1b, "What no shape of it reaches": confirm the
    idle-connection part with a run before the docs state it).
  - docs/getting-started.md: the `docker stop` step says "at most 8 seconds
    with the defaults"; 10s stays the bound for a Backend that accepts a
    connection and then hangs.
  - A release note for 1.2.0: a Backend sees one new connection per Probe,
    with `Connection: close`, and a Probe gives up connecting after 3
    seconds.
  - CLAUDE.md's Probe line, and the [FD1](#fd1) line.

<a id="f2"></a>
### F2. TLS certificate reload without a restart

Reviewed 2026-11-13: kept at High, with a smaller shape. The old shape's
fsnotify watch and its `tls.NewListener` detour are cut; expiry visibility
and the half-written pair are added. Implemented 2026-12-08
(`.scratch/certificate-reload/`) for 1.2.0, as
[ADR 0012](development/adr/0012-certificate-reload-is-its-own-event.md)
decided.

- **Gap:** both stacks load the certificate pair once, in `ServeTLS`
  ([internal/server/server.go:66-69](internal/server/server.go#L66-L69),
  [:115-116](internal/server/server.go#L115-L116)). A renewed certificate at
  the same path changes no config key, so a Reload does nothing. With
  cert-manager or ACME, divisor serves the old certificate until restarted.
  No doc mentions it.
- **Why it matters:**
  - The failure is silent and looks like success.
    [docs/deployment/systemd.md](docs/deployment/systemd.md) says
    `systemctl reload divisor` sends `SIGHUP`. An operator who puts that in
    certbot's deploy hook, as for nginx, gets a Reload that finds no changed
    key: divisor keeps the old certificate, and nothing fails until it
    expires weeks later.
  - The workaround, a restart on every renewal, is a short full outage for a
    single divisor: the listener is closed while the old process drains.
    nginx's reload has no such gap.
  - Everyone on HTTP/2 has a certificate at divisor: HTTP/2 requires TLS.
  - Priority: it does not change what divisor is good for. It stays High
    because it is one or two days of work, low risk, and the failure is an
    outage.
- **Other proxies** (re-read against their documentation on 2026-12-03,
  except where marked):
  - nginx re-reads its configuration on `HUP`, and HAProxy loads
    certificates at startup; HAProxy can also swap one over its Runtime API
    (`set ssl cert`, `commit ssl cert`). certbot's `--deploy-hook` runs only
    after a successful renewal. This is the baseline. (That nginx has no
    watch on certificate files is recalled: its docs describe none.)
  - Caddy and Traefik run ACME themselves (recalled).
  - Envoy's SDS watches the certificate's directory for file moves, with a
    poll interval as the fallback.
  - Lifetimes are shrinking: the CA/Browser Forum maximum falls to 100 days
    from 15 March 2027 and 47 days from 15 March 2029 (the 200-day step from
    March 2026 is recalled). Let's Encrypt issues 90-day certificates and
    offers 6-day and 45-day ones. certbot (since 4.0.0) renews when less
    than a third of the lifetime remains, half for lifetimes of 10 days or
    less; before 4.0.0 it was a fixed 30 days.
- **Verified in the code** (2026-11-13, fasthttp v1.78.0):
  - fasthttp's `ServeTLS` loads the files when `certFile` or `keyFile` is
    non-empty, or when the config has neither `Certificates` nor
    `GetCertificate`. With `GetCertificate` set and both paths empty it loads
    nothing, so `ServeTLS(ln, "", "")` serves from `GetCertificate`.
    net/http's `ServeTLS` documents the same rule.
  - `tlsConfig` returns nil when `tls_min_version` is unset
    ([internal/server/server.go:128-134](internal/server/server.go#L128-L134)):
    with `GetCertificate` it always has to build a config.
  - The chart and docs/deployment/kubernetes.md have no way to mount a
    certificate today.
  - The config file watch raises no event for a single-file Docker bind mount
    or for an edit through a symlink into another directory (ADR 0006).
- **Shape:**
  - `tls.Config.GetCertificate` returning an
    `atomic.Pointer[tls.Certificate]`: one atomic load per handshake. Both
    stacks call `ServeTLS(ln, "", "")`.
  - The pair is re-read on `SIGHUP` and by a poll once a minute, and swapped
    in when the files changed and load. The poll stops with graceful
    shutdown.
  - A pair that fails to load keeps the running certificate and logs it, like
    a rejected Reload. The next poll tries again, which covers a renewal
    caught half-written (new certificate, old key); with `SIGHUP` alone
    divisor would stay on the old pair.
  - Every load logs the certificate's expiry (`NotAfter`), and `/metrics`
    exports it, so expiry can be alerted on. Without that, a reload that
    fails quietly is the same trap moved one step.
  - Only the files' content reloads: a changed `cert_file` or `key_file` path
    stays restart-only.
- **Cut from the old shape, and why:**
  - *The fsnotify watch reusing `reload.ConfigFileWatch`'s symlink
    resolution.* A certificate renews with a third of its lifetime left, so a
    minute's delay costs nothing, and a poll needs no symlink logic. A poll
    also works where the watch does not (Verified). certbot's `live/`
    directory is symlinks into `archive/`.
  - *The Kubernetes Secret volume as the design driver.* No chart value or
    doc can mount one today, and in a cluster TLS usually ends at the Ingress
    or Gateway. The poll covers a Secret volume anyway.
  - *Serving through `tls.NewListener`.* Not needed: empty paths are enough
    (Verified).
- **Decided** (grilled 2026-12-03,
  [ADR 0012](development/adr/0012-certificate-reload-is-its-own-event.md);
  the term is **Certificate reload** in CONTEXT.md):
  - Its own event, not a Reload: own package (`internal/certificate`), own
    log lines, outside `PlanReload` and the `Reloader`. On `SIGHUP` both run
    and neither gates the other.
  - Found while grilling: `PlanReload` runs `PrepareConfig`, which loads the
    pair ([pkg/config/config.go:534-555](pkg/config/config.go#L534-L555)), so
    a pair caught mid-renewal rejects a Backend change today. A Reload stops
    reading the certificate files (existence and pair load); boot keeps both
    checks.
  - Triggers: `SIGHUP` and a check once a minute, fixed, no knob. The config
    file watch does not trigger it. Both stop in `stopReloading`.
  - A change is seen by reading both files and comparing the bytes with the
    last pair read.
  - A pair is acceptable when `tls.LoadX509KeyPair` accepts it, as at boot.
    An expired pair is served, with a warning.
  - A failed load logs an error once per file content, and again on `SIGHUP`.
    No failure metric: the expiry gauge is the alert.
  - The gauge is `divisor_tls_certificate_expiry_timestamp_seconds` (the
    leaf's `NotAfter`, absent without TLS), shipped with the prefix now,
    whatever [F4](#f4)'s timing.
  - One loader for boot and every reload; a failed first load is fatal.
  - Log lines: `Certificate reload applied` (info: `trigger`, `not_after`),
    `Certificate reload rejected, divisor keeps serving the running
    certificate` (error), `Certificate reload found no change` (info, on
    `SIGHUP` only; the check is silent). Boot logs `not_after` once. The
    triggers are `SIGHUP` and `certificate file check`.
- **Tests:** unit tests in `internal/certificate` on real temp files (renewed
  pair, half-written then completed, same bytes, missing file, expired pair),
  one loop test with a short interval; `internal/server` on both stacks (a
  new handshake gets the new certificate, an open connection keeps working);
  one integration scenario (replace the pair, `SIGHUP`, new certificate and
  the gauge), which does not wait for the one-minute check.
- **Docs** (done 2026-12-08): docs/deployment/systemd.md (the certbot deploy
  hook, `systemctl reload divisor`), docs/configuration.md (`cert_file` /
  `key_file` and a Certificate reload section beside Reload), and
  docs/observability.md (the gauge, an alert under 14 days, the log lines).
  The certificate rotation lines of [FD1](#fd1) and [FD2](#fd2) are gone.
  Nothing for Kubernetes until [F9](#f9) can mount a certificate.

<a id="f3"></a>
### F3. Forward the client's Host, X-Forwarded-Proto and X-Forwarded-Host

Reviewed 2026-11-13: kept at High and widened. Forwarding the client's `Host`
becomes the main part and the default, and the `trusted_proxies` list moves
here from [F7](#f7) (both decided). `Forwarded` (RFC 7239) is cut.
Implemented 2026-12-06 (`.scratch/forwarding-headers/`) for 1.2.0, as
[ADR 0013](development/adr/0013-forward-the-clients-host-and-own-the-forwarding-headers.md)
decided. Pinned while building (fasthttp v1.81.0): `Request.SetHost` changes
the URI's host only, and fasthttp writes the URI's host unless
`UseHostHeader` is set, so the two setters differ; divisor reconciles them
after `OnRequest` under `host_header: client`, and both reach the Backend. A
`custom_headers` mapping of `Host` wins under both values and on a request
without a `Host`. A Trusted proxy's `X-Forwarded-Proto` or `X-Forwarded-Host`
counts as sent when any of its lines has a value (then every line passes);
only empty lines count as not sent. Hot-path A/B of the Release
benchmark's Throughput Workload (2026-12-06, default empty list, 12 turns
each): 33,418 vs 33,744 req/s on main (-1%, within the 3-5% turn spread but
consistent across blocks), p50/p99 unchanged; the cost of setting the two
headers and deleting the four on every request, not of the trust check.

- **Gap:** divisor replaces `Host` with the Backend address
  ([internal/proxy/proxy.go:278](internal/proxy/proxy.go#L278)) and sets
  neither `X-Forwarded-Proto` nor `X-Forwarded-Host`. `custom_headers` cannot
  either: it accepts only its four variables
  ([pkg/config/config.go:327-331](pkg/config/config.go#L327-L331)). A
  client-sent `X-Forwarded-Proto` or `X-Forwarded-Host` passes through
  untouched.
- **Why it matters:**
  - The scheme. A Backend behind divisor's TLS cannot tell the request was
    HTTPS. An app that forces HTTPS (Rails `force_ssl`, Django
    `SECURE_SSL_REDIRECT`, WordPress) answers every request with a redirect
    to HTTPS: a loop, and the site does not load. Secure-cookie logic
    misfires.
  - The hostname. The Backend receives `Host: <backend address>`: the wrong
    virtual host, redirects and absolute URLs that point at the Backend
    address, host allow-lists (Django `ALLOWED_HOSTS`) that reject the
    request, no routing by subdomain.
  - Spoofing at the edge. When divisor faces clients, a client can send
    `X-Forwarded-Host: evil.example` or `X-Forwarded-Proto: https` and the
    Backend may believe it.
  - No supported way around it. `custom_headers` cannot set these. A
    Middleware can (Verified), but that is Go code written against a detail
    no doc states.
- **Other proxies** (recalled on 2026-11-13. Re-read on 2026-12-03 for ADR
  0013: Caddy's row, and Traefik's `passHostHeader` default; the rest is
  still recalled):

  | Proxy | Client's `Host` | `X-Forwarded-Proto` / `-Host` |
  |---|---|---|
  | nginx | Replaced by default (`$proxy_host`); nearly every config adds `proxy_set_header Host $host` | Not set by default; set by hand in nearly every config |
  | HAProxy | Forwarded unchanged | Opt-in (`http-request set-header`) |
  | Caddy | Forwarded unchanged | Set by default; client-sent values dropped unless the peer is in `trusted_proxies` |
  | Traefik | Forwarded unchanged (`passHostHeader`) | Set by default; client-sent values kept only from `forwardedHeaders.trustedIPs` |
  | Envoy | Forwarded unchanged | `x-forwarded-proto` set by default |
  | AWS ALB | Forwarded unchanged | Adds `X-Forwarded-Proto` and `X-Forwarded-Port` |

  divisor's rewrite is nginx's default, the one default every nginx guide
  overrides. nginx lets you; divisor has no knob. Caddy and Traefik treat
  "set these headers" and "whom to trust" as one feature.
- **Verified** (2026-11-13, fasthttp v1.78.0; the first two by running a
  small program against fasthttp):
  - `req.SetHostBytes` (in `PrepareAttempt` since [F1a](#f1a); `preReq`
    when this was verified) changes the request URI's host only.
    `req.Header.Host()` and `Header.Peek("Host")` still return the client's
    `Host` afterwards. So the value for `X-Forwarded-Host` is at hand in
    `prepareClientRequest`, and a Middleware's `OnRequest` can read it today, although
    [docs/middleware.md:121-124](docs/middleware.md#L121-L124) says only
    "`Host` set to the Backend's address".
  - `Request.Write` puts the URI's host on the wire unless
    `Request.UseHostHeader` is true. With it true the client's `Host` goes
    out, and the connection still goes to the Backend (`HostClient` dials its
    own `Addr`). Forwarding `Host` is that one flag.
  - On the HTTP/2 stack the adapter builds the `RequestCtx` with
    `ctx.Init(..., nil)`
    ([internal/proxy/nethttp_adapter.go:58-59](internal/proxy/nethttp_adapter.go#L58-L59)):
    there is no TLS connection behind it, so `ctx.IsTLS()` should be false
    there although every such connection is TLS (read, not run).
  - A test pins the rewrite
    ([internal/proxy/proxy_test.go:1529-1549](internal/proxy/proxy_test.go#L1529-L1549)).
- **Decided (2026-11-13):**
  - The client's `Host` is forwarded by default. Changing 1.0 behavior is
    accepted when the docs say so clearly.
  - The `trusted_proxies` list ships with this feature, not with F7.
- **Decided** (2026-12-03, in full in ADR 0013):
  - The knob is `server.host_header: client | backend`, global,
    restart-only, default `client`. Not per Backend.
  - A Trusted proxy that sends no `X-Forwarded-Proto` or `X-Forwarded-Host`
    gets divisor's own value for the missing one, each header on its own.
    What it did send passes through byte for byte.
  - Every other `X-Forwarded-*` header but `X-Forwarded-For`, plus
    `Forwarded`, `Front-End-Https` and `X-Url-Scheme`: never set, deleted
    unless the peer is a Trusted proxy, underscore spellings included.
  - Under `host_header: client`, `OnRequest` sees the client's `Host` and
    the `Host` it sets reaches the Backend; ADR 0011's per-Attempt `Host`
    applies only under `backend`. Exposing the picked Backend to a
    Middleware is a separate feature.
  - The upgrade break behind a TLS-terminating load balancer (its
    `X-Forwarded-Proto` is replaced until `trusted_proxies` names it) is
    accepted: the list stays empty by default, and the release notes say so
    first.
  - `server.trusted_proxies`: CIDRs and bare addresses, an entry that does
    not parse is a startup error naming its index, restart-only, matched
    against the TCP peer, an IPv4-mapped IPv6 peer matches an IPv4 entry.
  - A request with no `Host`: the Backend address goes out as `Host`, no
    `X-Forwarded-Host`.
  - Probes keep the Backend address as `Host`. `custom_headers` stay last
    and win. `X-Forwarded-Host` is set under `host_header: backend` too. No
    switch turns the two headers off.
- **Shape:**
  - Forward the client's `Host` to the Backend. A knob brings back the
    rewrite to the Backend address, for a Backend that routes by its own
    name.
  - Set `X-Forwarded-Proto` (`https` when divisor serves TLS, else `http`)
    and `X-Forwarded-Host` (the client's `Host`), replacing whatever the
    client sent.
  - `server.trusted_proxies`, a CIDR list, empty by default (divisor is the
    edge). When the TCP peer is in it, its `X-Forwarded-Proto` and
    `X-Forwarded-Host` pass through unchanged: the proxy in front terminated
    TLS and knows the real values.
  - TLS is per process (a certificate is configured or it is not), so the
    scheme is a startup constant, not read from `ctx.IsTLS()`.
- **Cut, and why:**
  - *`Forwarded` (RFC 7239).* Frameworks read `X-Forwarded-*`, and sending
    both gives a Backend two sources that can disagree. Reopen on a real
    request.
  - *`X-Forwarded-Host` alone, the rewrite kept as the default.* Every
    framework has to be told to trust it (Django `USE_X_FORWARDED_HOST`,
    Express `trust proxy`), where a forwarded `Host` needs nothing. The
    rewrite only suits a Backend that routes by its own name, rare for
    plaintext Backends on a private network.
  - *Always on with no trust list.* Behind a load balancer that terminates
    TLS, divisor's own listener is plain HTTP, so it would write
    `X-Forwarded-Proto: http` over the load balancer's correct `https`. That
    setup works today, because the header passes through; it would become a
    redirect loop.
- **Cost:** small code: one flag and two header writes per request in
  `prepareClientRequest`, and a CIDR check only when the list is set. Measure the hot path
  A/B. The work is the decisions and the docs.
- **To verify while building:** how fasthttp's `Request.SetHost` and
  `Header.SetHost` behave once `UseHostHeader` is on. Pin with a test what a
  Middleware reads and what its change puts on the wire, before
  docs/middleware.md promises it.
- **Docs** (done 2026-12-06, the condition for changing 1.0 behavior):
  docs/configuration.md's Forwarding section (what divisor forwards, the
  upgrade note for a load balancer that terminates TLS first, a host
  allow-list and the Probe's `Host`, the too-wide-list warning, the Client IP
  still the TCP peer), docs/middleware.md (what `OnRequest` sees),
  docs/deployment/kubernetes.md (an Ingress or load balancer in front), and
  docs/migration-1.0.md (both behavior changes). The [FD1](#fd1) line is gone
  from its shape; the too-wide list stays a line for [FD2](#fd2).

<a id="f4"></a>
### F4. Request metrics: status codes and latency

Reviewed 2026-11-16, design settled 2026-12-03:
[ADR 0014](development/adr/0014-request-metrics-count-access-log-lines.md)
holds every decision and the options turned down. Implemented 2026-12-05
(`.scratch/request-metrics/`), in 1.2.0 since 1.1.0 was already tagged, ahead
of [F1a](#f1a). One departure from the ADR: each Monitoring server registers
the collector on its own registry, served together with the default one, so
two can start in one process. The hot-path A/B found no measurable cost.

- **Gap:** `/metrics` has gauges only
  ([internal/monitoring/prometheus.go:17-63](internal/monitoring/prometheus.go#L17-L63)):
  request counts, a lifetime average response time, liveness. No status code
  appears anywhere. Metric names have no namespace, and
  `backend_total_request_count` is a gauge that should be a counter.
- **Why it matters:**
  - `/metrics` cannot answer "is divisor returning errors right now?". The
    only source is the Access log, which is off by default and needs a log
    pipeline to become a number.
  - The latency metric is a lifetime average. After a day of traffic it
    barely moves, and an average hides the slow tail: no latency objective
    can be built on it.
  - No error-rate alert is a blocker for production for most teams, and
    `/metrics` is one of the first things an evaluator opens.
- **Other proxies** (recalled on 2026-11-13, not re-read; the ADR does not
  cite them):
  - Rate, errors and duration are the standard three. Traefik, Caddy and
    Envoy export requests by status code and a duration histogram. HAProxy
    exports responses by code class, and averages. Open-source nginx exports
    almost nothing (`stub_status`), a known weakness people patch with
    exporters and log parsing.
  - Who made the error is what operators want most from a load balancer. AWS
    ALB has two metrics for it, `HTTPCode_ELB_5XX` and
    `HTTPCode_Target_5XX`; Envoy has response flags. A 502 the Backend
    returned and a 502 divisor made because the Backend was unreachable call
    for different reactions.
- **Verified in the code** before the change (2026-11-16, client_golang as
  pinned in go.mod; the last three on 2026-12-03):
  - A poller copies every metric every 5s (`prometheusUpdateInterval`,
    [internal/monitoring/monitoring.go:26](internal/monitoring/monitoring.go#L26))
    from the Pool's stats and gopsutil. Nothing touches Prometheus during a
    request: `ProxyClient` keeps its own atomic counters.
  - `/metrics` serves `promhttp.Handler()`, the default registry, in which
    client_golang registers its process and Go collectors
    (`prometheus/registry.go:61-62`). So the standard `process_*` and `go_*`
    series stand next to divisor's `process_memory_mb`,
    `process_memory_percent`, `process_cpu_percent` and `total_goroutine`
    (read in the library source; `/metrics` was not scraped).
  - client_golang's default histogram buckets start at 5ms (`DefBuckets`).
    `ProxyClient` keeps microseconds because sub-millisecond Backends exist
    ([internal/proxy/proxy.go:229-232](internal/proxy/proxy.go#L229-L232)),
    so a fast Backend would fall entirely into the first bucket.
  - `backend_average_response_time` is in milliseconds
    ([docs/observability.md:142](docs/observability.md#L142)); the Prometheus
    convention is seconds.
  - The dashboard reads `/stats`, its own JSON, so a rename touches only
    `/metrics`. The names are asserted in
    integration-test/monitoring_test.go and listed in docs/observability.md
    and docs/migration-1.0.md.
  - The answers divisor makes itself: 503 (`NoAliveBackends`), 502 and 504
    (`serverError`), 500 (`middlewareError`), a Middleware Short-circuit, and
    fasthttp's `ErrorHandler` (413, 431, 408, 400), which never reaches the
    proxy handler.
  - The request timer starts before `preReq` and `OnRequest`
    ([internal/proxy/proxy.go:110](internal/proxy/proxy.go#L110)), so today's
    average already includes Middleware time.
  - `ErrorHandler`'s answers get no Access log line; the no-Alive-Backend
    503 does
    ([internal/proxy/proxy.go:391-428](internal/proxy/proxy.go#L391-L428)).
  - `/stats` reads a fresh snapshot per request
    ([internal/monitoring/monitoring.go:253-261](internal/monitoring/monitoring.go#L253-L261)):
    the poller feeds Prometheus only.
- **Decided** (2026-12-03, in full in ADR 0014):
  - `divisor_requests_total{address, index, code}`: one count per Access log
    line, with that line's `status` (the exact code the client got) and
    `backend`. A Short-circuit or Middleware 500 counts under the picked
    Backend; a Retried request once, under the last Attempt's Backend. A
    status outside 100–599 is `code="other"`.
  - The no-Alive-Backend 503 counts there with `address` and `index` empty:
    no counter of its own. `ErrorHandler`'s 4xx are not counted.
  - `divisor_request_duration_seconds{address, index}`: per client request,
    from the handler's start until the response is in hand (the headers, for
    a Streamed response), every Attempt included. It observes every request
    the counter counts with a Backend, failures and Short-circuits too, so
    its `_count` equals the Backend's request count.
  - Buckets, fixed, in seconds: 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01,
    0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60.
  - `divisor_backend_failures_total{address, index, reason}`: per Attempt
    that produced no response, at the failed Backend, whatever the client
    got. Reasons: `connect` (a Connection failure, F1a's condition),
    `timeout` (the `proxy_timeout` budget expired: exactly divisor's 504s),
    `no_free_connection` (`fasthttp.ErrNoFreeConns`), `other`. Not
    `upstream`: CONTEXT.md avoids the word.
  - A Streamed response counts at its headers. A stream cut after them is
    not counted as a failure; a `stream` reason can come with [F16](#f16) or
    [F10](#f10).
  - From 0 at start: each Backend's four reasons and histogram, and the
    no-Backend 503 series.
  - Renamed: `divisor_backend_alive`, `divisor_backend_connections`,
    `divisor_client_connections` (absent with HTTP/2, not 0).
  - Dropped from `/metrics`: `backend_total_request_count` and
    `backend_average_response_time` (both stay in `/stats`, the count per
    Attempt), divisor's process and goroutine gauges, and the host-wide
    `total_cpu_percent` and `total_memory_percent` (no replacement:
    node_exporter's job).
  - The poller goes: one collector on the default registry reads at scrape
    time. gopsutil serves `/stats` and the dashboard only. Graceful shutdown
    keeps stopping the Monitoring server before the Pool.
  - Nothing more now: no Pending requests gauge, no open-streams gauge, no
    `pool` label ([F13](#f13)'s hedge: a label added later is not a rename).
  - One rename, in one release, with an old-to-new table. No period of
    exporting both names.
- **Settled in [F6](#f6)'s grilling (2026-12-09):** every per-Backend series
  also carries `entry`, the Backend entry's `url` (ADR 0015).
- **Cost:** two to four days with the A/B run. Low risk in behavior.
- **Acceptance:** the hot-path cost measured A/B with the Release benchmark
  locally, as H5 and the Access log were.
- **Docs:** docs/observability.md (the table, the example queries, how
  `divisor_requests_total` and `divisor_backend_failures_total` differ, that
  a Retried request's wait sits under the Backend that answered, latency read
  next to the error rate, the `/stats` count per Attempt) and an old-to-new
  table there and in the release notes, naming the removed host-wide series.
  integration-test/monitoring_test.go asserts the names.

<a id="f5"></a>
### F5. A load-aware least-response-time

- **Gap:** the strict-minimum pick exiles a Backend after one failure
  ([bugs.md B2](bugs.md#b2)) and sends every concurrent request to one Backend
  ([bugs.md B3](bugs.md#b3)).
- **Shape:** power of two choices: pick two random Alive Backends and take the
  lower `moving average × (Pending requests + 1)`; score an unmeasured Backend
  as the pool's median, not as best. Drawn without replacement (Decisions), the
  worst Backend never wins a comparison: the Trial request keeps measuring it.
- **Decisions (settled 2026-11-03):** `least-response-time` changed in
  place. The two choices are drawn without replacement and the Trial request
  stays: drawn with, a Backend failing every request while its Probe passes
  would take 1/n² of requests (25% with two Backends); the Trial request
  already keeps B2 fixed. With nothing measured, Pending requests decide.
- **Fixes:** B3.

<a id="f6"></a>
### F6. One Backend per DNS record

Reviewed 2026-11-16: moved from Medium to High, ordered after [F1a](#f1a).
The shape gains three rules the old entry lacked (a failed lookup, where the
lookup runs, two levels of Backend). SRV records are cut. Implemented
2026-12-10 (`.scratch/resolved-entries/`) for 1.2.0, as
[ADR 0015](development/adr/0015-a-resolved-entry-yields-one-backend-per-address.md)
decided.

- **Gap:** a Backend is one `host:port`. To balance per pod, the docs require
  a StatefulSet behind a headless Service, one entry per pod
  ([docs/deployment/kubernetes.md:10-23](docs/deployment/kubernetes.md#L10-L23)).
  A Deployment behind a headless Service shows up as one Backend: one Probe,
  one liveness, one stats row, and least-connection cannot tell its pods
  apart.
- **Why it matters:**
  - It decides whether divisor is useful on Kubernetes at all. A normal
    Deployment has no stable pod names, so its pods cannot be listed.
  - Autoscaling cannot work: the pod set changes, the config does not.
  - The alternative, pointing divisor at the Service, lets Kubernetes
    balance: divisor's Balancers then choose nothing.
  - divisor ships a Helm chart, yet cannot balance the workload type most
    apps on Kubernetes use.
  - Not only Kubernetes: Docker Compose `--scale` and Consul publish several
    records per name too.
  - Priority: by this file's rule (how much it changes what divisor is good
    for) it was the biggest item in Medium.
- **What happens today:** a hostname with several records is not one address
  (Verified). fasthttp's dialer resolves all of them, caches them for
  `dns_cache_duration` and opens connections round-robin across them. So one
  Backend already spreads its connections over several pods, with one Probe
  (to whichever address the Probe client's own dialer takes next), one
  liveness and one stats row for all of them. Hidden, uneven, and not
  observable.
- **Other proxies** (recalled on 2026-11-16, not re-read: confirm before an
  ADR cites them):
  - HAProxy: `server-template` with a `resolvers` section, which also has
    hold times before a vanished record is dropped (`hold nx`,
    `hold obsolete`).
  - Envoy: `STRICT_DNS` clusters. Each resolved address is a host,
    re-resolved every few seconds.
  - Caddy: dynamic upstreams from A or SRV records.
  - nginx: `resolve` on upstream servers. NGINX Plus only for years, open
    source since 1.27.3.
  - Traefik and ingress controllers watch the Kubernetes API (EndpointSlices)
    instead. That is faster than DNS, but it needs a Kubernetes client and
    cluster permissions, and divisor "never calls the Kubernetes API"
    (docs/deployment/kubernetes.md:3-5). DNS is the right first step: it also
    works outside Kubernetes.
- **Verified in the code** (2026-11-16, fasthttp v1.78.0):
  - fasthttp's `TCPDialer` "dials all the resolved TCP addresses in
    round-robin manner until connection is established" and caches them for
    `DNSCacheDuration` (`tcpdialer.go`). divisor sets that from
    `server.dns_cache_duration`, one minute by default
    ([pkg/config/config.go:106](pkg/config/config.go#L106)).
  - The Probe client has its own dialer with the same cache duration
    ([pkg/config/config.go:349](pkg/config/config.go#L349)).
  - `ApplyReload` "relies on the Pool listing its Backends in the running
    config's order"
    ([core/balancer.go:84-85](core/balancer.go#L84-L85)). `PlanReload`
    reports kept, added and removed Backends by config position, the stats
    rows are in config order, and a Backend's Index is its config position at
    boot.
  - `Pool.ReplaceBackends` already Probes added Backends concurrently before
    they Join, lets removed ones Leave and closes them, and leaves the
    survivors untouched.
- **Shape:**
  - An opt-in per entry: its host is resolved to every A and AAAA record, and
    each address becomes a Backend on the entry's port, with the entry's
    weight and Probe settings.
  - The lookup has its own timer. It never runs inside a Probe round or under
    `transitionsMu`: a lookup can hang for seconds. Only applying the
    difference, through `Pool.ReplaceBackends`, takes the lock.
  - A failed or empty lookup keeps the last set. An address is removed only
    when a successful answer no longer contains it. This is safe because
    every address is Probed: a stale one goes Down.
  - Two levels: a config entry, and the Backends it resolved to. Reload, the
    stats order and the Index work on entries; a resolved address keeps its
    Index while it stays resolved.
  - A lookup that fails at startup starts the entry with no Backends (zero
    Alive Backends is a served state) and keeps trying.
- **Cut, and why:**
  - *SRV records.* A and AAAA with the entry's port cover Kubernetes and
    Compose. SRV is for dynamic ports (Consul): wait for a real request.
  - *"Re-resolved every Probe round".* Replaced by the lookup's own timer
    (Shape).
- **Order:** after F1a. DNS is slow to notice: a stopping pod can stay in the
  answer for some seconds (the DNS server's cache, then divisor's refresh
  interval). Probes and F1a's retry cover that gap.
- **Cost:** about a week, moderate risk. The resolver loop is small. The work
  is the one-to-one assumption between a config entry and a Backend, in
  `ApplyReload`, `PlanReload`'s positions, the stats order and the Index.
- **Decisions (settled 2026-12-09, grilled; the rules and the rejected
  options are in ADR 0015, the terms Backend entry, Resolved entry and Lookup
  in CONTEXT.md):**
  - Config: `resolve: true` on the entry (an IP address there is a startup
    error) and a top-level, reloadable `resolve_interval`, 5s by default.
    Each Lookup is bounded by 5s, a constant.
  - Changes the Shape in two places. One address family, not "every A and
    AAAA": IPv4 when the name has any, else IPv6, looked up separately (a
    dual-stack pod would be two Backends). And a Lookup that finds no address
    empties the entry after 30s of nothing but such answers (a stale pod IP
    can be given to another app); any other failure keeps the set.
  - An address that leaves the answer and returns is a new Backend. No hold
    per address: a DNS service answering with a rotating subset is not
    supported.
  - Metrics: an `entry` label on every per-Backend series (settles
    [F4](#f4)'s open point); the churn of `address` series is accepted.
    `/stats` rows gain `entry`; the Access log gains `backend_entry` for a
    resolved Backend only. The dashboard shows the entry and removes the
    card of a Backend that is gone (today it never does, also after a
    Reload).
  - `Host` under `host_header: backend`, and in Probes: the entry's
    `host:port`.
  - ip-hash: replicas disagreeing for a few seconds after an answer changes
    is accepted. The Backend list (entries in config order, a Resolved
    entry's Backends by ascending IP) decides `/stats` order, the Index at
    boot and the Address occurrence.
  - Reload: an unchanged Resolved entry keeps its Backends; a changed one is
    replaced with all of them, its first Lookup inside the Reload, the new
    Backends Joining before the old Leave.
  - Every key of the entry applies per Backend, `weight` included: weights
    between two Resolved entries are per pod, not per entry.
  - The Pool stays flat; `core` owns entries; the Lookup loop stops with the
    Reloader at shutdown.
  - Application log: `Lookup applied` on a changed set; a failing Lookup
    logged when it starts or its error changes, and when it recovers.
  - Chart and `examples/kubernetes` default to one Resolved entry
    (`app:8080`) and keep `dns_cache_duration: 5s` for users who list pods.
    [F9](#f9) gets its own session.
  - [F13](#f13)'s hedge holds: `resolve` lives in `backends`, and `entry` is
    independent of a later `pool` label.
- **Docs:** docs/deployment/kubernetes.md: a Deployment behind a headless
  Service becomes the usual way, the StatefulSet list the alternative.
  `examples/kubernetes` and the chart's default config change together
  (`TestHelmChartConfigMatchesTheKubernetesExample`).

<a id="f7"></a>
### F7. The Client IP behind a trusted proxy

Reviewed 2026-11-16: moved from Medium to High, to ship in the same release
as [F3](#f3), which brings the `trusted_proxies` list (moved there on
2026-11-13). Fallback rules and two docs warnings are added, CDN headers are
cut, and PROXY protocol gets its own entry ([F17](#f17)). Grilled
2026-12-12: decided, in full in
[ADR 0016](development/adr/0016-the-client-ip-is-read-from-a-trusted-proxys-x-forwarded-for.md);
the Shape below is as decided. Implemented 2026-12-12 on
`feature/client-ip` (`.scratch/client-ip/`) for 1.2.0, as the ADR decided,
with no departure from it. Pinned while building (fasthttp v1.81.0): the
remote address a request is given with `RequestCtx.SetRemoteAddr` is gone
before the next request of a kept-alive connection, on both listener stacks
(`TestEachRequestOfAKeptAliveConnectionGetsTheClientIPOfItsOwnXForwardedFor`;
recheck on a fasthttp bump). Settled while building: without brackets a port
is read only on an IPv4 entry, so an IPv6 entry without brackets is read
whole (`2001:db8::1:443` is that address); brackets and a zone belong to
IPv6, so `[198.51.100.7]:443` is not an address; the zone is cut before the
address is parsed, so the walk allocates nothing for any entry that is an
address. With the list empty a request allocates what it did before
(`BenchmarkServe`: 2 allocations under round-robin and 3 under ip-hash,
before and after), and naming the Trusted proxy on its line adds no
allocation to a request from one. Settled in the code review: an entry is
trimmed of spaces and tabs only, so any other character around it (Unicode
whitespace included) makes it an entry that is not an address. Hot-path A/B
of the Release benchmark's Throughput Workload (2026-12-12, default empty
list, 12 turns each, ABBA blocks): 32,536 vs 32,273 req/s on main (+0.8%;
block differences -1.8% to +2.5%, within the turn spread), p50/p99
unchanged: no measurable cost.

- **Gap:** deferred from 1.0 ([TODO.md](TODO.md#10-behavior-fixes-agreed-spec-tests-already-red),
  X-Forwarded-For semantics: "1.0 adds no trusted-proxy config"). The Client
  IP is always the TCP peer
  ([docs/configuration.md:156-161](docs/configuration.md#L156-L161)): behind
  a load balancer or CDN that speaks HTTP, it is that proxy.
- **Why it matters:**
  - ip-hash is unusable there. Every client hashes by the proxy's few
    addresses, so nearly all traffic lands on one or two Backends.
  - The Access log's `client_ip` shows the proxy on every line, and
    `$remote_addr` carries the proxy's address.
  - `X-Forwarded-For` to the Backend is already right: divisor appends to the
    chain.
  - In the cloud, most deployments sit behind such a proxy.
  - Timing: once F3 ships `trusted_proxies`, a user who sets it and still
    sees the proxy in `client_ip` will take it for a bug. What is left after
    F3 is about a day of work, so "Medium, later" made no sense.
- **Other proxies** (re-read on 2026-12-12 in their docs and source; commits
  and quotes in ADR 0016): the rightmost entry that is not trusted is opt-in
  in the three that have it: nginx (`real_ip_recursive on`), Caddy
  (`trusted_proxies_strict`; its plain `trusted_proxies` takes the leftmost
  valid address) and Envoy (`xff_trusted_cidrs`). Envoy's
  `xff_num_trusted_hops` and Traefik's `depth` count hops; Traefik's entry
  point derives no client address; HAProxy has no walk. The leftmost can be
  forged by the client.
- **Verified in the code** (2026-11-16, re-checked 2026-12-12): the Client IP
  is read as `ctx.RemoteIP()` in ip-hash's `Pick` and `PickUntried`
  ([core/ip-hash/ip_hash.go:67](core/ip-hash/ip_hash.go#L67),
  [:74](core/ip-hash/ip_hash.go#L74)), `ClientRequestHandler.Serve`
  ([internal/proxy/client_request.go:76](internal/proxy/client_request.go#L76): the
  `X-Forwarded-For` append, `$remote_addr`, the Access log entry) and
  `NoAliveBackends`' Access log line
  ([internal/proxy/proxy.go:358](internal/proxy/proxy.go#L358)). `Pick` runs
  before `ClientRequestHandler.Serve`
  ([core/balancer.go:155](core/balancer.go#L155)), so the Client IP is needed
  before the Balancer is asked. fasthttp v1.81.0 has a per-request
  `RequestCtx.SetRemoteAddr`, cleared before the next request on a kept-alive
  connection. `TestBehindATrustedProxyTheClientIPIsStillTheTCPPeer`
  ([internal/proxy/forwarding_test.go:522](internal/proxy/forwarding_test.go#L522))
  pins today's behavior and flips.
- **Shape** (as decided 2026-12-12):
  - When the TCP peer is in `server.trusted_proxies`, the Client IP is the
    rightmost `X-Forwarded-For` entry that is not in the list. The walk is a
    pure function in `pkg/trustedproxy`; `loadBalancer.Serve` runs it once
    per request before `Pick`, sets the result as the request's remote
    address (`SetRemoteAddr`), and hands the TCP peer on. So ip-hash, the
    Access log, `$remote_addr` and a Middleware's `ctx.RemoteIP()` all
    follow.
  - With every entry trusted, the Client IP is the leftmost entry (changed
    from "the TCP peer": an internal caller behind the load balancer keeps
    its own address). With no `X-Forwarded-For` it is the TCP peer. At an
    entry that is not an address, an empty one included, the walk stops and
    the Client IP is the last address before it (the nearest trusted hop, or
    the TCP peer); nothing is skipped.
  - All lines are read, joined in order. A port (`1.2.3.4:5678`,
    `[2001:db8::1]:443`), brackets and an IPv6 zone are dropped, and the
    address is written as a TCP peer's is (IPv4-mapped as IPv4, IPv6
    lowercase and compressed). No cap on the number of entries.
  - What divisor appends to `X-Forwarded-For` stays the TCP peer: the chain
    says whom divisor really saw. `max_conns_per_ip` and the trust check
    stay on the TCP peer too.
  - The Access log gets `trusted_proxy`, the TCP peer, only on a line whose
    TCP peer is a Trusted proxy. No log line and no metric when the chain
    gives nothing: `client_ip` equal to `trusted_proxy` is the signal.
  - An empty list, the default, costs nothing on the request path: checked
    with F3's A/B of the Release benchmark's Throughput Workload (done
    2026-12-12, no measurable cost).
- **Cut, and why:**
  - *CDN headers (`CF-Connecting-IP`, `True-Client-IP`).* CDNs send
    `X-Forwarded-For` too, and a choice of header is a second knob to
    explain. Reopen on a real request.
  - *`Forwarded: for=`, a hop count, a second list or a switch, a
    `private_ranges` shorthand, a `ClientIP()` on the Middleware context.*
    Reasons in ADR 0016.
- **Cannot be fixed here:**
  - `max_conns_per_ip` counts TCP connections before any request is read, so
    behind a proxy it limits the proxy, not the clients.
  - A load balancer that works at the TCP level adds no header:
    [F17](#f17).
- **Decided** (2026-12-12, in full in ADR 0016): the fallbacks above; no
  shorthand for the private ranges; CONTEXT.md's Client IP is redefined and
  TCP peer is a term of its own (both written).
- **Tests:** table tests of the walk in `pkg/trustedproxy`. On every
  listener stack: `client_ip`, `$remote_addr`, the chain the Backend
  receives, `trusted_proxy`, the 503 line, a Middleware's `ctx.RemoteIP()`,
  an `X-Forwarded-For` from a peer that is not trusted changing nothing, and
  two clients' requests on one kept-alive connection from a Trusted proxy
  getting two Client IPs. ip-hash through `core.NewBalancer`: clients behind
  one Trusted proxy spread, each stays on one Backend, a Retry goes to the
  ring's next owner. One integration scenario: ip-hash with
  `TrustTheScenarioNetwork`.
- **Docs** (done 2026-12-12): docs/configuration.md ("The Client IP stays
  the proxy's" became the section "The Client IP behind a trusted proxy",
  with "What the trusted proxy list has to get right" after it;
  `max_conns_per_ip`; `$remote_addr`; the `X-Forwarded-For` paragraph),
  docs/observability.md (`client_ip`, a `trusted_proxy` row, an example
  line), docs/middleware.md (`ctx.RemoteIP()`),
  docs/deployment/kubernetes.md (finding the proxy's address by `client_ip`
  before it is listed and `trusted_proxy` after), docs/migration-1.0.md,
  examples/README.md (the ip-hash caveat), `examples/advanced.config.yaml`.
  The [FD1](#fd1) line now names only what is left. Three warnings, here
  and for [FD2](#fd2): a list that is too wide (`0.0.0.0/0`) lets any client choose
  its `client_ip` and its ip-hash Backend; every listed proxy has to append
  the address it saw (AWS ALB's `preserve` mode does not); the list has to
  name every address the proxies write into the chain (Google Cloud's
  external Application Load Balancer appends its forwarding rule's address
  after the client's). And `max_conns_per_ip` behind a proxy limits the
  proxy.

<a id="f10"></a>
### F10. WebSockets

Reviewed 2026-11-16: moved from Medium to High, as its last and largest item.
"Connection upgrades" in general and WebSocket over HTTP/2 are cut, and
ending open streams at shutdown becomes a prerequisite. Grilled 2026-12-13:
decided, in full in
[ADR 0017](development/adr/0017-websockets-are-the-one-upgrade-forwarded-as-bytes.md);
the Shape below is as decided. Three departures from the review: the
prerequisite is this feature's first ticket instead of earlier work, a
WebSocket does not count against `max_conn`, and the drain cuts event
streams only, not every Streamed response. Implemented 2026-12-13 on
`feature/websockets` (`.scratch/websockets/`) for 1.2.0, as the ADR decided.
Settled while building: divisor writes the `101` itself on both stacks once
it holds the client connection (fasthttp's no-response hijack, which
shutdown never skips), and the drain's 503 is decided in the step that
decides the switch, so a handshake whose Backend answers anything but `101`
after the drain began passes that answer on. fasthttp and the HTTP/2 stack
turn an empty chunked body into no body before the handshake rule runs, so a
`GET` with an empty chunked body is a handshake (raised with the user, not
yet confirmed).

- **Gap:** unsupported ([README.md:23-26](README.md#L23-L26)). `Upgrade` and
  `Connection` are stripped as hop-by-hop headers
  ([internal/proxy/proxy.go:44-53](internal/proxy/proxy.go#L44-L53)), so the
  Backend sees a plain GET and the WebSocket handshake fails.
- **Why it matters:**
  - There is no workaround inside divisor. An app with even one WebSocket
    endpoint (notifications, live updates, a chat widget) needs a second
    proxy for that path, and then there is little reason to keep divisor.
  - Priority: by this file's rule it changes what divisor is good for more
    than [F2](#f2) or [F4](#f4) do. It is last in High because it is the most
    expensive item reviewed: one to two weeks, in the code that owns
    connection lifetimes.
- **Other proxies** (read on 2026-12-13 in their documentation and source;
  the refs are in ADR 0017): HAProxy, Caddy, Traefik and AWS ALB pass
  WebSockets with no configuration. nginx needs `proxy_set_header` lines for
  `Upgrade` and `Connection`, and Envoy an `upgrade_configs` entry. No
  general HTTP load balancer lacks it. A silent WebSocket is closed after
  60s by nginx (`proxy_read_timeout`) and after 5m by Envoy
  (`stream_idle_timeout`); Caddy and Traefik have no idle timeout on one by
  default. At shutdown HAProxy lets them run until `hard-stop-after`, and
  Caddy closes them at once with a best-effort Close frame (1001).
- **Verified in the code** (2026-11-16 on fasthttp v1.78.0, again on
  2026-12-13 on v1.81.0 and Go 1.27.0):
  - fasthttp's server can hand over the client connection (`Hijack` in
    `server.go`). Its client cannot keep one: `HostClient` closes the
    connection on a `101` (`client.go:3805`). So divisor has to dial the
    Backend itself for a WebSocket, outside `HostClient` and its `max_conn`
    count.
  - fasthttp forgets a hijacked connection: it releases the `concurrency`
    slot, takes the connection out of its open count, and
    `ShutdownWithContext` neither waits for it nor closes it. Only
    `max_conns_per_ip` keeps counting it, until it closes. With
    `CloseOnShutdown`, which divisor sets, it skips the hijack once shutdown
    began.
  - The HTTP/2 stack is net/http, which also answers HTTP/1.1 clients over
    TLS ([README.md:23-26](README.md#L23-L26)). Its `Shutdown` "does not
    attempt to close nor wait for hijacked connections", and its HTTP/2
    server does not offer extended CONNECT unless `GODEBUG=http2xconnect=1`.
  - Nothing ends an open Streamed response at shutdown: one still open at
    `graceful_shutdown_timeout` makes divisor exit 1 (ADR 0007).
  - `max_conn` defaults to 512 and `max_conn_duration` to 10s
    ([pkg/config/config.go:79-81](pkg/config/config.go#L79-L81)).
- **Shape** (as decided, ADR 0017):
  - On by default. `server.disable_websockets` (restart-only) restores what
    1.x did: `Upgrade` stripped, the Backend sees a plain GET.
  - A WebSocket handshake is an HTTP/1.1 GET without a body whose
    `Connection` lists `upgrade` and whose `Upgrade` is `websocket`. Divisor
    judges nothing else. Any other `Upgrade` stays stripped, as today.
  - The handshake is one Attempt, on a new connection divisor dials itself.
    Only the Backend's `101` with `Upgrade: websocket` makes the switch: a
    `101` naming anything else is a 502, any other answer goes back as an
    ordinary response, read whole.
  - `proxy_timeout` bounds it until the `101`. A failed dial is a Connection
    failure and is Retried; once connected nothing is retried.
  - Middleware: `OnRequest` on the handshake, `OnResponse` on the `101`
    under the Streamed response contract. Nothing after the switch.
  - On both stacks: fasthttp's `Hijack`, and net/http's `Hijacker` for the
    HTTP/1.1 requests the HTTP/2 stack serves, which is where browsers send
    WebSockets.
  - An open WebSocket is a Pending request until it closes. It does not
    count against `max_conn`, and there is no cap of its own.
  - `server.websocket_idle_timeout`, 5m by default, with
    `stream_idle_timeout`'s rules: no byte forwarded in either direction for
    that long closes both sides. `read_timeout`, `write_timeout` and
    `max_conn_duration` do not apply after the switch.
  - The first end closes both connections: either side closing or failing,
    the idle timeout, the drain. No WebSocket Close frame is ever written.
  - Graceful shutdown closes open WebSockets and event streams when the
    drain begins. A handshake in flight then gets 503.
  - Access log: one line at close, `status` 101, the whole duration,
    `bytes_out` to the client and a new `bytes_in` to the Backend.
  - Metrics: the `101` counts when it arrives, the duration histogram takes
    the time to it, and `divisor_open_websockets{address, entry, index}` is
    new. `divisor_client_connections` keeps counting a WebSocket.
- **Cut, and why:**
  - *Connection upgrades in general.* Passing any `Upgrade` through allows
    h2c smuggling: a client upgrades to cleartext HTTP/2, and its later
    requests bypass the proxy's rules. An allow-list of one.
  - *WebSocket over HTTP/2 (RFC 8441, extended CONNECT).* Browsers use it
    only when the server offers it, and fall back to HTTP/1.1 by themselves.
  - *A WebSocket Close frame at shutdown.* Writing one safely means knowing
    where the Backend's current frame ends, and divisor reads no frame.
  - *A cap on open WebSockets.* On a real request.
- **First ticket:** ending open event streams when the drain begins
  ([TODO.md](TODO.md#streaming)), shippable on its own. WebSockets use the
  same way to reach every long-lived connection from the drain.
- **Tests:** raw `101` and bytes over `net.Conn` in the main module, with no
  new dependency. The Integration suite uses a real WebSocket library on
  both ends and gives the Echo backend a `/ws` echo endpoint. Six Scenarios:
  echo on each listener stack, the idle timeout, SIGTERM with a WebSocket
  and an event stream open, a killed Backend, `disable_websockets`, and the
  gauge with `bytes_in`.
- **Docs:** README.md:23-26, the [FD1](#fd1) line, docs/configuration.md
  (the two keys, a WebSockets section), docs/observability.md (the gauge,
  `bytes_in`). Stated as a behavior change of the next minor: a handshake
  that reached the Backend as a plain GET now switches, and a restart cuts
  event streams. The Helm chart and the Kubernetes example set neither key.

## Medium

<a id="f8"></a>
### F8. Affinity by header or cookie

Reviewed 2026-11-16 and split in two: the entry mixed two mechanisms with
very different costs. [F8a](#f8a) (hash on a header, Medium) follows.
[F8b](#f8b) (a sticky cookie, Low) waits for a real request. This section
holds what they share.

- **Gap, as the old entry stated it:** ip-hash keys on the Client IP, so
  every client behind one NAT lands on one Backend, and a client changing
  networks moves.
- **What the review found:**
  - The two halves are different mechanisms. A header hash is ip-hash with
    another key: stateless, and the same answer on every replica. A cookie
    that divisor sets is classic sticky sessions: state on the client, and a
    layer over any Balancer.
  - The old question, "a new Balancer, or ip-hash options?", fits only the
    header hash. The cookie is neither.
  - The NAT gap is not what the header hash fixes: it needs a header the
    client already sends. Only the cookie frees affinity from the Client IP,
    and it does so by replacing ip-hash for those users.
  - Sticky cookies are still a common checkbox, mostly for older apps that
    keep sessions in memory. Current practice avoids them: load becomes
    uneven, and adding Backends does not rebalance pinned clients.
- **Other proxies** (recalled on 2026-11-16, not re-read: confirm before an
  ADR cites them):

  | Proxy | Hash on a header | Sticky cookie set by the proxy |
  |---|---|---|
  | nginx | Yes (`hash $key consistent`) | NGINX Plus only (`sticky cookie`) |
  | HAProxy | Yes (`balance hdr(...)`) | Yes (`cookie ... insert`) |
  | Caddy | Yes (`lb_policy header`) | Yes (`lb_policy cookie`) |
  | Traefik | No | Yes (`sticky.cookie`) |
  | Envoy | Yes (hash policy) | Yes (hash policy with a generated cookie) |
  | AWS ALB | No | Yes |

<a id="f8a"></a>
### F8a. ip-hash on a request header

Split from [F8](#f8).

- **Gain:** requests that carry the same key (a tenant ID, an API key) reach
  the same Backend whatever their address, so one tenant's requests hit the
  same warm cache.
- **Shape:** an ip-hash option naming a request header. Its value is hashed
  in place of the Client IP, and a request without the header falls back to
  the Client IP. The ring is the same, so placement stays by config alone
  (ADR 0008) and replicas agree.
- **Cost:** small. `Pick` is one line that hashes the Client IP
  ([core/ip-hash/ip_hash.go:66-69](core/ip-hash/ip_hash.go#L66-L69)); a
  header value instead is a few lines and one config key.
- **Limit, to document:** the key has to exist before the first request.
  Hashing an app's own session cookie does not give sticky sessions: the
  first request has no cookie, the Backend that answers creates the session,
  and the new value hashes to another Backend. That case is [F8b](#f8b).
- **Order:** right after [F7](#f7), which already changes where ip-hash gets
  its key.
- **Decided and implemented** (2026-12-13), for 1.2.0, in one PR with [F1d](#f1d):
  - **Config:** a top-level section `ip_hash:` with `header:`, an option of
    ip-hash, not a Balancer type of its own: the fallback to the Client IP
    keeps it ip-hash, and the section leaves room for a `cookie:`. Under any
    other `type` it is a startup error naming the key. Restart-only, like
    `type`.
  - **The name:** a valid header-name token, else a startup error; empty
    means unset. Any name, `Host` (one virtual host per Backend) and
    hop-by-hop ones included: the Pick reads the request before they are
    stripped.
  - **The key** (the Hash key, CONTEXT.md): the header's first line, byte for
    byte (`Acme` and `acme` are two keys, no splitting on commas). Present
    but empty (or only whitespace) counts as absent: the Client IP.
  - **A cookie's value:** not now. The same limit applies; add `ip_hash.cookie`
    on a real request.
  - **From any client,** not only a Trusted proxy: tenant IDs and API keys
    come from clients, as in HAProxy, nginx and Caddy. The docs say a client
    can choose its key, so it is a spreading rule, not a security boundary.
  - **Retry:** the ring's next owner from the Hash key, as for the Client IP.
    It reads the header again, after divisor and `OnRequest` changed the
    request, so a rewritten key (`X-Forwarded-For`, `Host` under
    `host_header: backend`, a header a Middleware strips) moves the Retry.
    Accepted in the PR #81 review: keeping Pick's key cost an allocation and
    ~17 ns per request, for a case limited to the seconds before a Probe marks
    a Backend Down.
  - **Middleware:** the Pick runs before `OnRequest`, so a header a Middleware
    sets does not decide the Backend. Kept, and stated in the docs.
  - **One hot key** puts all its load on one Backend. Bounded-load hashing is
    not proposed: the docs say so.
  - **Never logged or exported** (Access log, `/metrics`, `/stats`): the
    value may be an API key.
  - **No ADR:** easy to reverse, and ADR 0008's placement is untouched.

<a id="f9"></a>
### F9. Helm chart values for real clusters

Reviewed 2026-11-16: kept at Medium, to do together with [F6](#f6)'s chart
change. It is mostly convenience. The review added the one item that is a
real gap (mounting a Secret) and a rule against a security trap in the old
shape.

- **Gap:** [charts/divisor/values.yaml](charts/divisor/values.yaml) exposes
  `replicaCount`, `image`, `terminationGracePeriodSeconds`, `resources` and
  `config` only. There is no way to set scheduling, annotations, the Service
  type, extra volumes or pull secrets.
- **Why it matters:**
  - Honestly, almost all of it is convenience. A Kubernetes user can patch
    any chart with kustomize, or edit `examples/kubernetes` by hand, and
    nothing on the list makes divisor do something new.
  - Still, a chart without these fails in the first hour on many clusters:
    tainted nodes need `tolerations`, a private registry mirror needs
    `imagePullSecrets`, exposing divisor needs the Service type and a cloud
    load balancer's annotations. Each is minutes of YAML.
  - One item is a capability: mounting a Secret (Verified).
- **Verified in the chart** (2026-11-16):
  - `resources` has shipped
    ([charts/divisor/values.yaml:14](charts/divisor/values.yaml#L14)).
  - The pod security settings are there already: non-root, read-only root
    filesystem, all capabilities dropped, no privilege escalation, seccomp
    `RuntimeDefault`
    ([charts/divisor/templates/deployment.yaml:20-60](charts/divisor/templates/deployment.yaml#L20-L60)).
    Not installed into a restricted namespace to confirm.
  - The only volume is the ConfigMap
    ([charts/divisor/templates/deployment.yaml:61-70](charts/divisor/templates/deployment.yaml#L61-L70)).
    `cert_file` and `key_file` need files, and HTTP/2 requires TLS, so TLS
    and HTTP/2 are impossible with the chart today. A Middleware given as a
    `file` has the same problem (one given as `code` fits in the config).
  - The Service is cluster-internal with the `http` port only
    ([charts/divisor/templates/service.yaml](charts/divisor/templates/service.yaml)).
    The pod has a `monitoring` port, bound to `0.0.0.0` by the chart's config
    for kubelet's probes.
- **Shape:**
  - Essentials: `extraVolumes` and `extraVolumeMounts`, `service.type` and
    `service.annotations`, `nodeSelector`, `tolerations`, `affinity`,
    `podAnnotations`, `podLabels`, `imagePullSecrets`.
  - Monitoring, second and opt-in: a PodMonitor (it needs no Service), or a
    separate Service for monitoring that is always cluster-internal, with a
    ServiceMonitor. An optional PodDisruptionBudget.
  - Rule: the monitoring port never goes on the main Service.
- **Changed from the old shape, and why:**
  - *"A monitoring port on the Service" is dropped.* The old shape proposed
    it next to `service.type`. The Monitoring server has no authentication:
    with the type set to `LoadBalancer`, the dashboard and `/metrics` would
    be on the internet.
  - *`extraVolumes` and `extraVolumeMounts` are added.* The only item that
    adds a capability: certificate Secrets and Middleware files.
  - *`resources` is done.*
- **Constraints:**
  - `examples/kubernetes` must change with it
    (`TestHelmChartConfigMatchesTheKubernetesExample`), and the release
    dry-run runs `helm lint` and kubeconform `-strict` on the rendered chart.
  - A PodMonitor or ServiceMonitor needs the Prometheus Operator's resource
    definitions: off by default, and kubeconform `-strict` fails on those
    kinds unless it is given their schemas.
  - Every value is an interface to keep working and to cover in the dry-run:
    few values and generic pass-throughs, not a long list.
- **Order:** after F6, in a session of its own (decided in F6's grilling,
  2026-12-09). F6 changed only the chart's default config and
  `examples/kubernetes`.
- **Cost:** about a day for the essentials with the dry-run test, half a day
  more for the monitoring objects because of the schemas.
- **Decisions:**
  - A PodMonitor, a monitoring Service with a ServiceMonitor, or both.
  - `image.pullPolicy`: left out of the essentials, since the Kubernetes
    default suits the chart's release tags. Add it?
  - Does `examples/kubernetes` mirror the optional objects, or only the
    defaults?
  - A values example for TLS in the docs: a certificate Secret mounted
    through `extraVolumes` ([F2](#f2) makes its renewal work).

<a id="f16"></a>
### F16. Streaming on by default

Reviewed 2026-11-17: moved from Low to Medium, ordered after ending open
streams at shutdown and before [F10](#f10). The knob stays (decided). The
old entry's precondition is already met, and the large-response problem is
its own entry ([F19](#f19)).

- **Gap:** `server.streaming` is off by default (ADR 0007: "upgrading must
  not change the traffic of anyone who did not opt in", a 1.1 candidate).
  With the default config, a server-sent events endpoint answers 504 at
  `proxy_timeout`, and a response without a declared length is held whole in
  memory until it finishes.
- **Why it matters:** every other proxy streams by default (recalled, not
  re-read). A default divisor breaks an events endpoint in a way that is
  hard to diagnose.
- **Verified** (2026-11-17):
  - [bugs.md B4](bugs.md#b4) and [B5](bugs.md#b5) are fixed, so the two
    values of the knob answer failures the same way. The old entry's "fix
    B4 and B5 first" is met.
  - The streaming rule (`isStreamedResponse`,
    [internal/proxy/streaming.go:68-75](internal/proxy/streaming.go#L68-L75)):
    a response streams when it is `text/event-stream` or declares no
    `Content-Length`. Everything else is read whole, with the knob on too.
  - With the knob on, every response goes through `forwardAllowingStream`
    ([internal/proxy/streaming.go:25-56](internal/proxy/streaming.go#L25-L56)):
    a second response object, and for a response that does not stream, a
    move into the client's response. The Release benchmark runs the default
    config, so it does not measure that path today.
  - ADR 0007's Consequences, which become everyone's with the flip: a
    buffered response whose body breaks mid-read is not retried by fasthttp,
    even for an idempotent request; no Middleware sees a Streamed response's
    body; a non-zero `write_timeout` caps a stream's whole lifetime; a
    stream still open at `graceful_shutdown_timeout` makes divisor exit 1.
- **Decided (2026-11-17):** the knob stays. With streaming on, a Middleware
  that rewrites the body of a response without a declared length stops
  working, and `server.streaming: false` is the explicit "buffer everything"
  mode for it. ADR 0007 planned to delete the knob: amend it.
- **Shape:** `server.streaming` defaults to true. Nothing else changes.
- **Prerequisites:**
  - End open streams when the drain begins ([TODO.md](TODO.md#streaming)).
    Otherwise every user with a live events stream gets exit 1 on every
    restart. [F10](#f10) needs the same work, so it pays twice.
  - An A/B run of the Release benchmark with the knob on and off, before the
    flip: the knob puts every response on a longer path.
  - [F19](#f19), or at least its buffer sizing. Measured on 2026-11-17: one
    300 MB response with a declared length peaked at 1045 MB with the knob
    on, against 320 MB with it off. The flip alone would triple the memory
    of every large response.
- **Accepted with the flip, to state in the docs:**
  - The lost retry. [F1](#f1)'s cut list leans on fasthttp retrying on the
    same Backend: with streaming on, that covers failures before the
    response headers only.
  - A Middleware that rewrites bodies of responses without a declared length
    needs the knob off.
- **Decisions:**
  - The release: 1.1, as planned?
  - If the A/B run shows a cost on small responses: accept it, or shorten
    the path for a response that turns out not to stream?
  - `server.write_timeout` capping a whole stream
    ([TODO.md](TODO.md#streaming), optional item) matters more once
    streaming is the default: do it together?
- **Docs:** docs/configuration.md (the default), the README's Streamed
  responses section, docs/middleware.md (what `OnResponse` sees by default),
  the release notes, and an amendment to ADR 0007 (default on, knob kept).

<a id="f19"></a>
### F19. Large responses are held whole in memory

Added from the [F16](#f16) review and reviewed 2026-11-17, with a
measurement. It stays in Medium and ships together with F16's flip: with
streaming on, the problem is three times worse.

- **Gap:** a response that declares a `Content-Length` is read whole into
  memory before divisor answers, with either value of `server.streaming`:
  the streaming rule covers only event streams and responses without a
  declared length. No limit is set: the Backend client has no
  `MaxResponseBodySize` and the config has no key for one. A Backend that
  answers with a 5 GB file makes divisor hold 5 GB for that request.
  Request bodies have `max_request_body_size`; responses have nothing, and
  no doc says so.
- **Measured** (2026-11-17, on Windows, this checkout, one run each): one
  request for a 300 MB response with a declared length, through a fresh
  divisor, reading the process's peak working set before and after.

  | `server.streaming` | Peak before | Peak after | First byte | Whole request |
  |---|---|---|---|---|
  | `false` (the default) | 18 MB | 320 MB | 0.99s | 1.59s |
  | `true` | 18 MB | 1045 MB | 0.95s | 1.62s |

  - Off: memory equal to the body.
  - On: about 3.4 times the body. `moveWholeResponse` reads the stream into
    a buffer that starts empty and grows by doubling
    ([internal/proxy/streaming.go:84-94](internal/proxy/streaming.go#L84-L94)),
    so the outgrown buffers pile up beside the final one.
  - Either way the client got its first byte only after about one second of
    a 1.6 second request.
- **Why it matters:** downloads, exports and media through divisor cost
  memory equal to their size times their concurrency, and one large response
  can get the process killed. It is the only case in this file where
  ordinary traffic, one large download, can take down a default install.
- **Other proxies** (recalled on 2026-11-17, not re-read): none holds a whole
  response in memory before answering. nginx buffers, but in bounded memory
  with the rest on disk, and forwards while it reads.
- **Shape:**
  - Extend the streaming rule: a response also streams when its declared
    length is above a threshold. The rule is one function
    (`isStreamedResponse`,
    [internal/proxy/streaming.go:68-75](internal/proxy/streaming.go#L68-L75)),
    and everything after it is the existing stream machinery. The length is
    known, so the client still gets a `Content-Length` and no chunking.
  - Separately and at once: size `moveWholeResponse`'s buffer from the
    declared length, so the streaming-on path stops costing three times the
    body. A defect with a one-line fix.
- **Cut, and why:**
  - *A cap alone (fasthttp's `HostClient.MaxResponseBodySize`).* It protects
    memory by breaking large downloads instead of serving them.
- **Cost of the shape:** the same as for any Streamed response. No
  Middleware sees the body of a response above the threshold, and
  `server.streaming: false` is the way out (the knob stays, [F16](#f16)).
- **Order:** with F16, before the flip. Flipping the default alone would
  triple the memory of every large response.
- **Decisions:**
  - The threshold, and whether it is a knob.
  - With `server.streaming: false` nothing streams: a cap there, or nothing?
  - What the Access log and the Score record for such a response: as for a
    Streamed response?
- **Decided (2026-11-17):** the buffer sizing is tracked here, as part of
  this entry, not in [bugs.md](bugs.md).
- **Docs:** [FD1](#fd1) names the limitation until it is fixed, and the
  Streamed responses section of docs/configuration.md gains the threshold.

## Low (or large and later)

<a id="f8b"></a>
### F8b. Sticky sessions by a divisor-set cookie

Split from [F8](#f8) on 2026-11-16 and moved to Low: three to five days plus
the decisions, with no user asking. The design points are kept so a real
request can start from them.

- **Gap:** an app that keeps sessions in memory needs every request of a
  session on one Backend. ip-hash only approximates that by Client IP: every
  client behind one NAT lands on one Backend, and a client changing networks
  moves.
- **Shape:** not a Balancer and not an ip-hash option, but a layer in front
  of `Pick` that works with any Balancer, as in HAProxy and Traefik. The
  Balancer picks for a client without the cookie, and divisor sets the
  cookie on the response. Later requests go to the Backend the cookie names
  while it is Alive; otherwise the Balancer picks again and the cookie is
  replaced.
- **Design points:**
  - The cookie's value must name the same Backend on every replica: derived
    from the Backend's address, as ADR 0008 does for the ring, never from
    the Index ([bugs.md B1](bugs.md#b1)). It should not reveal the address:
    a hash of it.
  - Config surface: the cookie's name, lifetime, `Secure`, `HttpOnly`,
    `SameSite` and path.
  - A client can choose its Backend by forging the cookie. HAProxy and
    Traefik accept that: confirm.
  - Interactions: [F1a](#f1a) (the pinned Backend fails to connect: retry
    elsewhere and pin again?), [F6](#f6) (pod addresses change on every
    rollout, so every rollout breaks the pins), [F11](#f11) (does a draining
    Backend keep its pinned clients?), [F12](#f12).
  - The response gains a `Set-Cookie` header, on both stacks, and before a
    Streamed response's body.
- **Decisions:** whether it is wanted at all: wait for a real request.

<a id="f11"></a>
### F11. Draining a Backend

Reviewed 2026-11-16: moved from Medium to Low and tied to [F8b](#f8b). Its
gain today is cosmetic, and the need behind it is met by a docs page
([FD4](#fd4)).

- **Gap, as the old entry stated it:** taking a Backend out of rotation for a
  deploy means removing its entry, which also drops its stats and Index.
- **What the review found:**
  - The complaint is about a stats row, not about traffic. A Reload that
    removes an entry makes the Backend Leave the rotation and closes only
    its idle connections (`Pool.removeBackend`,
    [core/pool/pool.go:238-244](core/pool/pool.go#L238-L244);
    `ProxyClient.Close`,
    [internal/proxy/proxy.go:542-545](internal/proxy/proxy.go#L542-L545)), so
    in-flight requests finish. Removal already drains gracefully:
    `drain: true` would add only "keep the stats row and the Index".
  - For a deploy even that is doubtful: the Backend comes back as a new
    version, and fresh stats fit it.
  - Planned maintenance has three ways without errors, none of which needs
    this feature:
    1. The Backend fails its own health check before it stops. The Probe
       marks it Down, in-flight requests finish, then it stops. This is the
       standard pattern (Kubernetes readiness, AWS ALB deregistration), and
       [F1c](#f1c) makes it take seconds, not 30.
    2. The Backend shuts down gracefully: it closes its listener and
       finishes its in-flight requests. After [F1a](#f1a) new requests retry
       on another Backend, with nothing to configure in divisor.
    3. Removing the entry and Reloading, which works today.
  - `drain: true` helps only a Backend that can do neither of the first two,
    and removal covers that one.
- **Other proxies** (recalled on 2026-11-16, not re-read): HAProxy (the
  `drain` state) and NGINX Plus (the `drain` parameter) have it for sticky
  sessions: clients already pinned keep their Backend, new clients go
  elsewhere. Without sticky sessions, drain is just "out of rotation", which
  open-source nginx's `down` flag gives. Kubernetes and AWS ALB drain
  through readiness and deregistration.
- **Cost, more than one boolean:**
  - A third dimension in the Pool's state: a Backend is Alive or Down, and
    also drained or not. A successful Probe must not make a drained Backend
    Rejoin.
  - A new kind of Reload change: `PlanReload` knows kept, added and removed
    Backends. A kept Backend with a changed field is new, and
    `ReplaceBackends` leaves survivors untouched.
- **Shape, if it is ever built:** a reloadable `backends[].drain: true`: the
  Backend Leaves the rotation (in-flight requests finish), keeps its stats
  and stays Probed. With F8b, its pinned clients keep it and new clients do
  not get it. No HTTP endpoint for it on the Monitoring server, which is
  unauthenticated.
- **Decisions:** whether it is wanted at all: together with F8b, or on a real
  request.

<a id="f12"></a>
### F12. Slow start

Reviewed 2026-11-17: moved from Medium to Low and narrowed to
least-connection. Low benefit, high cost; the need is met on the app side,
which [FD4](#fd4) documents.

- **Gap:** a Backend that just started is often slow: its caches are empty,
  its connection pools are not open, and on the JVM its code is not compiled
  yet. A Backend that Rejoins, or that a Reload adds, takes its full share at
  once.
- **How bad it is, per Balancer** (the old entry did not say):
  - round-robin, random, w-round-robin: the Backend gets its fair share at
    once. A share, not a flood.
  - least-response-time: handled already. [F5](#f5) scores an unmeasured
    Backend at the median.
  - least-connection: the real case. `Pick` takes the Backend with the
    fewest Pending requests
    ([core/least-connection/least_connection.go:20-38](core/least-connection/least_connection.go#L20-L38)).
    One that just Joined has none, so it takes every new request until its
    count reaches the others'. That is bounded at equal concurrency, which
    can still be too much for a cold Backend.
  - ip-hash: a ramp cannot exist without moving clients between Backends,
    which defeats ip-hash.
- **Other proxies** (recalled on 2026-11-16, not re-read): HAProxy
  (`slowstart`), Envoy (for round-robin and least-request) and AWS ALB have
  it. In nginx it is NGINX Plus only, and not with the hash methods. Caddy
  and Traefik do not have it. It is a feature of mature load balancers, not
  a basic expectation. Most setups solve warm-up on the app side: the
  Backend does not report healthy until it is warm. That works with divisor
  today, since a Backend Rejoins only after a successful Probe.
- **Cost**, hidden in the old shape's "each Balancer implements the ramp in
  its own way":
  - Five implementations, and none possible for ip-hash.
  - A new kind of state. Balancers do selection only and change only on Join
    and Leave; a ramp makes them change with time.
  - w-round-robin rebuilds every Backend's slots on each Join and Leave.
    Weights that change every second mean constant rebuilds.
  - A large test matrix, for something the app can do by itself.
- **Shape, if it is ever built:** least-connection first, where Joining
  really hurts: for a configurable time after a Join the Backend gets a
  growing share. Never ip-hash.
- **Decisions:** whether it is wanted at all: on a real request, with numbers
  from a cold Backend under least-connection.

<a id="f13"></a>
### F13. Routing by host or path to several Pools

Reviewed 2026-11-17: stays in Low, with a decision. One Pool per process is
divisor's design position until the High list is done, and routing by exact
hostname is recorded as the first slice if this is ever built.

- **Gap:** one process is one Pool; different hosts or paths need separate
  divisor instances.
- **What the review found:**
  - This is not one more feature. It is the line between two products: a
    load balancer for one service (one listener, one Pool: divisor today)
    and a front door for many (nginx, Caddy, Traefik, HAProxy, AWS ALB).
    Almost every HTTP load balancer routes; not routing is unusual at
    layer 7 (recalled, not re-read).
  - What the gap costs: most sites have more than one service behind one
    address on port 443, and divisor cannot be their only proxy. They need
    one divisor per service plus something in front that routes by host,
    which is another proxy.
  - By this file's rule it is the biggest item in the file. Low is right
    about its size, not about its weight.
- **Decided (2026-11-17):** one Pool per process is divisor's design
  position for now ("one Pool, done well"). The High list comes first: every
  item on it makes divisor a credible balancer for one service.
- **Why not now:**
  - Routing never comes alone. Once it exists, users ask for path prefix
    stripping and rewrites, redirects (HTTP to HTTPS), a certificate per
    hostname, and timeouts, headers and Middleware per route. Each is small;
    together they are "become nginx".
  - It is two to four weeks by itself: the config's shape, Reload's scope,
    the stats, the metrics, the dashboard, and a host and path match on the
    request path the Release benchmark measures.
- **What helps if it is built:** the Pool and its Balancer are already one
  unit (`core.LoadBalancer`), so several of them behind a router is a
  natural design.
- **Shape, if it is ever built:** first slice, routing by exact hostname to
  named Pools, each with its own Balancer and Probes, and a default Pool. It
  raises no question of prefix stripping or of which rule wins, and it
  covers the most common split. Paths and rewrites later, or never. It
  changes the config's shape and Reload's scope: spec, grilling and an ADR
  first.
- **Hedge, to apply now:** [F4](#f4)'s metric labels and [F6](#f6)'s config
  leave room for a `pool` dimension, so adding it later is not a rename.
- **Decisions:** revisit the position when the High list is done.
- **Docs:** README.md and [FD1](#fd1) state the position as a design choice,
  with the pattern for several services: one divisor per service behind
  whatever routes (on Kubernetes, an Ingress or a Gateway).

<a id="f15"></a>
### F15. TLS to Backends

Reviewed 2026-11-17: stays in Low and unscheduled, to build on a real
request. The entry is expanded so that a request can start from it.

- **Gap:** divisor always speaks plain HTTP/1.1 to Backends, and an
  `https://` Backend URL is a startup error (ADR 0004).
- **Who needs it:**
  - Teams whose compliance rules demand encryption in transit everywhere,
    the private network included. They cannot use divisor at all today.
  - Backends that only speak HTTPS: managed services, apps that force it.
  - Backends across a network that is not trusted.
- **Who does not:** most deployments. TLS ends at the load balancer and the
  Backends sit on a private network. On Kubernetes with a service mesh, the
  mesh encrypts between pods without divisor knowing.
- **Why Low:** a workaround exists, the one ADR 0004 names: a plaintext hop
  to a local sidecar that does the TLS. It is clumsy but real, so unlike
  [F10](#f10) this is not a dead end. And nobody is asking yet.
- **Other proxies** (recalled on 2026-11-17, not re-read): every general
  proxy has it: nginx (`proxy_ssl_*`), HAProxy (`ssl verify` on a server),
  Caddy, Traefik, Envoy, AWS ALB.
- **Verified in the code** (2026-11-17):
  - ADR 0004 rejected it for 1.0 as "a real feature (cert verification
    knobs, SNI, per-backend scheme state threaded through Probes, proxying,
    and stats)", and kept it additive.
  - `max_conn_duration` defaults to 10s
    ([pkg/config/config.go:75](pkg/config/config.go#L75)): every Backend
    connection is replaced every 10 seconds.
  - `prepareClientRequest` sets the request's scheme to `http`
    ([internal/proxy/client_request.go:144](internal/proxy/client_request.go#L144)).
  - A Streamed response finds its Backend connection through the dialed
    connection's `LocalAddr` (`backendConnOf`,
    [internal/proxy/streaming.go:339-344](internal/proxy/streaming.go#L339-L344)).
    A TLS connection passes `LocalAddr` through to the connection under it,
    so this should keep working (read, not run).
- **Shape:**
  - `https://` Backend URLs with port 443 as their default, fasthttp's
    `HostClient.IsTLS` with a TLS config, and the Probe over TLS.
  - Verification on by default, against the system roots or a configured CA
    file.
  - A client certificate pair for Backends that ask for one, reloaded like
    [F2](#f2)'s.
- **Design points the old entry lacked:**
  - A knob to skip verification will be asked for, and it is dangerous. If
    it exists it is loud: a clear name and a warning at startup.
  - Which name is verified: after [F6](#f6) a Backend is an address, but a
    certificate names a host. The entry's hostname is the name checked and
    sent as SNI.
  - Connection lifetime: with the 10s `max_conn_duration`, TLS means a new
    handshake every 10 seconds per connection. A longer default for TLS
    Backends, or session resumption.
  - Are mixed Pools allowed, some Backends over TLS and some plain?
  - The integration suite needs Backends that speak TLS.
- **Cost:** three to five days, moderate risk.
- **Decisions:** whether to build it: on a real request. It is probably
  designed together with [F18](#f18), which needs the same Backend-side
  settings. An ADR superseding ADR 0004, with CONTEXT.md's TLS termination
  and Backend address entries.
- **Docs:** [FD1](#fd1) names "Backends are plaintext only" with the sidecar
  workaround; before this review only ADR 0004 said it.

<a id="f17"></a>
### F17. PROXY protocol on the listener

Added 2026-11-16 from the [F7](#f7) review, to make the limitation a recorded
decision. It is not scheduled.

- **Gap:** a load balancer that works at the TCP level cannot add
  `X-Forwarded-For`, and neither can any balancer in front of a divisor that
  terminates TLS itself. They pass the client's address with PROXY protocol
  (AWS NLB, HAProxy's `send-proxy`; recalled, not re-read). divisor does not
  read it, so in those setups the Client IP is the balancer and [F7](#f7)
  cannot help.
- **Shape:** an opt-in on the listener, accepted only from a peer in
  [F3](#f3)'s `trusted_proxies`. The address it carries becomes the TCP peer
  for everything after it, on both stacks.
- **Decisions:** whether it is wanted at all: wait for a real request.
  Version 1, version 2 or both. A library or divisor's own parser.

<a id="f18"></a>
### F18. gRPC, and HTTP/2 to Backends

Added 2026-11-16 from the [F10](#f10) review, to make the limitation a
recorded decision. It is not scheduled.

- **Gap:** gRPC needs HTTP/2 from end to end, with trailers and both
  directions streaming. divisor always speaks HTTP/1.1 to Backends
  ([README.md:23-26](README.md#L23-L26)) and buffers request bodies, so gRPC
  cannot pass through it. No doc says so.
- **Shape:** HTTP/2 to Backends (cleartext, or over TLS with [F15](#f15)) on
  a second Backend client, since fasthttp's `HostClient` is HTTP/1.1 only;
  request streaming ([TODO.md](TODO.md#streaming)); trailers in both
  directions.
- **Decisions:** whether it is wanted at all: wait for a real request. A
  second Backend client beside fasthttp's makes it large.
- **Docs:** until then the [FD1](#fd1) page names it.

## Not planned

Reviewed and declined. The entries stay so the reasoning is not lost, and so
the idea is not proposed again without something new.

<a id="f1b"></a>
### F1b. A failed Attempt triggers an immediate Probe

Reviewed 2026-12-13: declined. With the defaults [F1c](#f1c) shipped it
gains 0.4s, and it turns quick restarts into Down and Rejoin cycles.
[F1d](#f1d) gains more in a few lines. Split from [F1](#f1) on 2026-11-12 as
the replacement for passive ejection, which this review weighed again.

- **What it was:** a failed Attempt asks the Pool to Probe that Backend now
  instead of waiting for the next Probe round. The result goes through
  `updateLiveness` under `transitionsMu` like a round's, so the Probe stays
  the only judge of liveness. At most one triggered Probe per Backend at a
  time; no threshold, no window.
- **The gap it aimed at:** after [F1a](#f1a) a Backend that died costs no
  errors once its connections are closed, but until a Probe marks it Down
  every request Picked for it pays a failed Attempt first: nothing for a
  refused connection, the 3s dial timeout for a black-holed one.
- **Why it is declined:**
  - *The gain, black-holed.* The round after the Backend dies starts a time
    U later, anywhere in one `health_checker_time`, and its Probe fails at
    `health_checker_timeout` (5s): Down after U + 5s. The first failed
    Attempt returns after the 3s dial timeout and the Probe it triggers
    fails 5s later: Down after 8s, which is sooner only when U is above 3s.
    The mean gain is (interval − 3s)² / (2 × interval), and nothing at 3s or
    less:

    | `health_checker_time` | Down after, today (mean) | With the triggered Probe (mean) | Gain |
    |---|---|---|---|
    | 1s | 5.5s | 5.5s | 0 |
    | 5s (the default) | 7.5s | 7.1s | 0.4s |
    | 10s | 10s | 7.55s | 2.45s |
    | 30s (the default before 1.2.0) | 20s | 7.85s | 12.15s |

    The model matches F1a's measured run: Probes every second put Down 5 to
    6s after the kill, which is two 3s stalls for each of the 16 clients,
    the "32 in every run". So it helps only a config that raised the
    interval, which can lower it again.
  - *The gain, refused.* None: a Retry past a refused connection costs under
    a millisecond.
  - *The cost, refused.* A Backend restarting in place refuses connections
    for a moment. Today that is invisible unless a round's Probe lands
    inside the restart (about 1 in 10 for half a second). With this, the
    first refused Attempt triggers a Probe milliseconds later, it is refused
    too, and the Backend is Down until the next round (2.5s on average):
    pooled connections closed on Rejoin, the Score reset, ip-hash clients
    moved twice. An early Probe after a triggered Down would be a second
    mechanism to fix the first.
  - *The cost in code.* A second path into the Pool beside the round: a
    Probe run outside `transitionsMu` (a round holds it for up to one Probe
    timeout) whose result is applied under it, possibly after a newer
    round's, for a Backend a Reload or a Lookup may have removed meanwhile,
    behind a per-Backend gate.
  - *No precedent* (read 2026-12-13 in each project's documentation and
    source: HAProxy v3.5.0 `doc/configuration.txt` and `src/check.c`, the
    keyword text identical at v3.2.0; Envoy `aa00c7e`, latest release
    v1.40.2; nginx.org; Caddy v2.11.9; Traefik v3.8.2; Finagle `ca472de`).
    No proxy runs an active check because a request failed. HAProxy's
    `observe`, which the old entry cited, is "disabled" by default, acts
    only after `error-limit` consecutive errors ("By default it is set to 10
    consecutive errors"), and its default `on-error fail-check` then
    simulates one failed check, one step of `fall 3`. No mode checks at
    once: `__health_adjust` only wakes the check task to re-time it to
    `fastinter`, and only when `fastinter` is set. Caddy's active checker
    runs only from its ticker. Finagle's Fail Fast starts background
    reconnects on a connection failure, but marks the host down first.
- **Passive ejection, weighed again:** a dial timeout marking the Backend
  Down by itself is the only shape that shrinks the time much (3s flat, one
  stall per client instead of 2 to 4). It stays rejected, as in F1 and ADR
  0011:
  - A blip of 3s or more on divisor's side would take every Backend Down at
    once: 503s for up to one interval after it ends. Today that takes a blip
    covering a whole Probe.
  - Request failures become a second judge of liveness.
  - The gain is latency on one rare event (a dead host, a killed container);
    the cost is errors on another.
  - It is the common answer elsewhere, mostly opt-in (same sources): nginx
    by default (`max_fails` "By default, the number of unsuccessful attempts
    is set to 1", `fail_timeout` "By default, the parameter is set to 10
    seconds"); Caddy once `fail_duration` is above 0 (`max_fails` 1);
    Traefik's `passiveHealthCheck` since v3.6.0 (1 within 10s); Envoy's
    outlier detection (5 consecutive, 30s out, at most 10% of hosts);
    HAProxy's `on-error mark-down` (10 consecutive).
- **What no shape of it reaches:** a host that freezes or loses power keeps
  its pooled connections looking open. A request on one gets 504 at
  `proxy_timeout` and is not Retried, since it reached a connection
  (`TestPausedBackendBoundedFailure` pins the 504). So do requests that
  take one of its idle connections after it went silent, until the first
  failed dial closes the idle ones: reasoned from fasthttp's pool, not from
  a run. The only remedy would be cutting requests in flight when a Backend
  goes Down, which ADR 0011 rules out and which would cut the requests of a
  Backend that only fails its health endpoint.
- **Reopen** only on a report from a deployment that cannot lower
  `health_checker_time`.

<a id="f14"></a>
### F14. Per-Backend proxy_timeout

Reviewed 2026-11-17: declined. It has no use case. The real need is a
timeout per path, which belongs to routing ([F13](#f13)).

- **What it was:** a `backends[].proxy_timeout` override of
  `server.proxy_timeout`, deferred from 1.0 as additive
  ([TODO.md](TODO.md#config-surface-additions); ADR 0003, Considered
  Options).
- **Why it is declined:**
  - A divisor process is one Pool for one service ([F13](#f13), decided
    2026-11-17). Its Backends are copies of the same service, so they share
    one timeout.
  - No case for copies with different timeouts holds. A slower machine calls
    for a lower `weight`, not more patience. A Backend in a farther region
    adds milliseconds, and timeouts are in seconds. Two versions during a
    migration are temporary, and the larger timeout covers both.
  - What people need is a timeout per endpoint: seconds for an API call,
    minutes for a report or an upload. That is per path, so it is routing.
  - No other proxy has a response timeout per server (recalled on
    2026-11-17, not re-read): nginx sets it per location, HAProxy per
    backend group, Envoy per route or cluster, Traefik and Caddy per service
    or handler.
- **The counter-argument, considered:** it is nearly free.
  `Backend.ProxyTimeout` exists and is copied from the server setting
  ([pkg/config/config.go:146](pkg/config/config.go#L146),
  [:404](pkg/config/config.go#L404)), so it is one YAML tag, and `max_conn`
  and its relatives are per Backend already. But cheap is not a reason:
  every knob needs docs and tests and stays forever. "Additive" in ADR 0003
  meant it could be added without breaking anything, not that anyone wanted
  it.
- **Reopen if:** a user shows Backends in one Pool that need different
  timeouts.
- **Docs:** when ADR 0003 is next amended (for [F1a](#f1a)), its "deferred"
  line for this option becomes "declined".

## Docs

<a id="fd1"></a>
### FD1. A known-limitations page

Reviewed 2026-11-17: do it first. It has the best value per hour in this
file: about half a day, and it is the only item that helps users today.

- **Gap:** what divisor does not do is scattered or missing. Nowhere covers
  the 502 window before a Probe notices a Down Backend, the missing retry,
  certificate rotation, the ip-hash and least-response-time caveats, or the
  `Host` rewrite. The review of this file also found limits that no doc
  names at all (PROXY protocol, gRPC, large responses).
- **Shape:** one user-facing page in `docs/`, in two parts. Every limitation
  comes with what to do meanwhile.
  - **By design** (positions, not gaps):
    - One Pool per process ([F13](#f13)): one divisor per service, behind
      whatever routes.
    - Backends are plaintext only ([F15](#f15)): a local sidecar that does
      the TLS.
    - No TCP or UDP balancing and no HTTP/3
      ([README.md:23-26](README.md#L23-L26)).
    - Only a Probe marks a Backend Down ([F1b](#f1b), declined): a request
      already sent on a connection to a Backend that stops gets 502; one
      on a connection to a host that went silent (frozen, powered off) gets
      504 at `proxy_timeout`; and a Backend whose address stops answering
      costs each request routed to it up to 3s (then a Retry) until a Probe
      marks it Down, at most `health_checker_time` plus 3s while the
      round's other Probes answer within 3s ([F1d](#f1d)): a lower
      `health_checker_time`, and [FD4](#fd4)'s way of deploying.
  - **Not yet** (each line goes when its feature ships):
    - No metrics by status code ([F4](#f4)): alert from the Access log.
    - Behind a load balancer that passes TCP through, the Client IP is
      that load balancer ([F17](#f17)), and behind any proxy
      `max_conns_per_ip` limits the proxy, a trusted one included. (Behind
      a proxy that speaks HTTP the Client IP is the client's since
      [F7](#f7): list the proxy in `trusted_proxies`.)
    - ip-hash behind NAT ([F8b](#f8b)).
    - No gRPC ([F18](#f18)).
    - Event streams need `server.streaming: true` ([F16](#f16)).
    - Responses with a declared length are held whole in memory
      ([F19](#f19)), and uploads are buffered
      ([TODO.md](TODO.md#streaming)).
- **Changed from the old shape, and why:**
  - Two parts. A design position reads differently from a gap that will
    close, and the old list mixed them.
  - The list grew: the reviews added F4, F6, F7, F13, F15, F16, F17, F18
    and F19.
  - "What to do meanwhile" has content now: the workarounds the reviews
    found.
- **Keeping it true:** every reviewed entry's Docs bullet names its line
  here.
- **Docs:** move the ip-hash and least-response-time caveats here from
  examples/README.md ([bugs.md D1](bugs.md#d1)), and link the page from the
  README's "What divisor is".

<a id="fd2"></a>
### FD2. A hardening guide

Reviewed 2026-11-17: kept, after [FD1](#fd1), about half a day. It is
shorter than the old shape: a checklist by threat that links to the config
reference.

- **Gap:** production advice exists only implicitly, in
  `examples/production.config.yaml`.
- **Shape:** a short `docs/` page organized by threat. It links to
  docs/configuration.md for each key and does not restate it.
  - A public listener: slow clients, large bodies, connection floods.
    `read_header_timeout` (10s) and `idle_timeout` (120s) are bounded by
    default. `read_timeout` for bodies and `write_timeout` are unlimited on
    purpose, and the guide says when to set them. `max_request_body_size`.
    `max_conns_per_ip`, and that behind a proxy it limits the proxy, a
    trusted one included ([F7](#f7)).
  - The Monitoring server: it has no authentication (the dashboard,
    `/stats`, `/metrics`), so keep it private. The most important line of
    the page.
  - Middleware files: Middleware code may import the whole standard library
    (`os/exec`, `net`, files), so a Middleware file deserves the same
    protection as the binary and the config.
  - TLS: `tls_min_version`.
  - Forged headers: since [F3](#f3), a `trusted_proxies` list that is too
    wide lets a client set the Forwarding headers. Since [F7](#f7), it also
    lets a client choose its `client_ip` and its ip-hash Backend, and so do
    two mistakes a narrow list can still make: a listed proxy that does not
    append the address it saw (AWS ALB's `preserve` mode), and a list that
    misses an address the proxies write into the chain (Google Cloud's
    external Application Load Balancer's forwarding rule address).
    docs/configuration.md warns of all three; the guide links there.
  - Memory: large responses ([F19](#f19)).
- **Changed from the old shape, and why:**
  - "Client timeouts (the defaults are unlimited)" was out of date.
    [bugs.md B11](bugs.md#b11) is fixed: `read_header_timeout` defaults to
    10s and `idle_timeout` to 120s
    ([pkg/config/config.go:93-94](pkg/config/config.go#L93-L94)).
  - A checklist by threat, not a tour of keys: a guide that restates the
    reference goes stale.
- **Keeping it true:** F3, F7 and [F9](#f9) (the rule for the monitoring
  port) add their lines when they ship.

<a id="fd3"></a>
### FD3. The docs site

Reviewed 2026-11-17: kept, as the last of the docs items. Its moment is just
before divisor is announced publicly.

- **What it is:** the mkdocs-material site, "the immediate post-1.0
  follow-up" ([TODO.md](TODO.md#docs)), planned before this review.
- **What it adds:** search, navigation and a more serious first impression.
  Every established proxy has a docs site, and evaluators notice.
- **What it costs:**
  - A build workflow, hosting and upkeep.
  - Links. The docs link out of `docs/` to `examples/` and `charts/`
    ([docs/deployment/kubernetes.md:43](docs/deployment/kubernetes.md#L43)
    is one; not counted). A site serves only what is inside `docs/`, so
    those links need rework.
- **Why last:** the Markdown already renders on GitHub, and there are no
  users yet. Content comes first ([FD1](#fd1), [FD4](#fd4), [FD2](#fd2)),
  and the High list now competes with it.
- **Decisions:** the hosting. Docs per release, or only the latest. How
  links to files outside `docs/` keep working both on GitHub and on the
  site.

<a id="fd4"></a>
### FD4. Deploying your Backends without errors

Added 2026-11-16 from the [F11](#f11) review, extended by the [F12](#f12)
review: what users need in place of a drain switch and of slow start.

- **Gap:** no doc says how to restart or deploy a Backend behind divisor
  without clients seeing 502s, or how to keep traffic off a Backend that is
  still warming up.
- **Shape:** a short section in `docs/`, writable today:
  - Stopping: make the Backend fail its health check first, wait for the
    Probe to mark it Down (up to `health_checker_time` +
    `health_checker_timeout`), let its in-flight requests finish, then stop
    it.
  - Or remove its entry and Reload, and add it back afterwards.
  - Starting: do not answer the health check with success until the Backend
    is warm. divisor sends it nothing before a Probe succeeds.
- **Update when features ship:** [F1c](#f1c) shortens the wait. After
  [F1a](#f1a), a Backend that closes its listener and finishes its in-flight
  requests needs nothing else.
