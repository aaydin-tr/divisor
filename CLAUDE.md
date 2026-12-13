# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

### Build
```bash
go build -o divisor
```

### Regenerate yaegi symbols
```bash
# After any change to the middleware/ package (the author-facing contract):
# rewrites pkg/middleware/middleware_symbols.go
go generate ./pkg/middleware/
```

### Run
```bash
# Default config (config.yaml in current directory)
./divisor

# With specific config file (use absolute path)
./divisor --config /absolute/path/to/config.yaml
```

### Testing
```bash
# Run all tests (CI runs them with -race; data races are build failures)
go test -race ./...

# Run tests with verbose output
go test -v ./...

# Run tests for specific package
go test ./core/pool
go test ./core/round-robin
go test ./internal/proxy

# Run single test
go test -run TestFunctionName ./package/path

# Run the black-box integration suite (requires a running Docker daemon;
# opt-in via env var; its own Go module, so plain `go test ./...` never
# touches it)
DIVISOR_INTEGRATION=1 go -C integration-test test -v -timeout 20m .
```

### Release benchmark
```bash
# Full local Release benchmark of this checkout (Docker; ~4 min per Contender;
# never publishes). Prints the Markdown section, results in benchmark/results/
make benchmark

# Smoke run (1 round, no warm-up, 3s per Workload): exits non-zero when a
# Contender is not in the Equivalent setup. The "Benchmark smoke" PR check runs it
make benchmark-smoke

# Full benchmark of the current branch on GitHub (the Benchmark workflow, run from main's
# tool; never publishes). Needs gh; refuses uncommitted changes or a branch not pushed as is
make benchmark-ci

# The benchmark module's own tests (its own Go module, like integration-test;
# CI runs them with -race)
go -C benchmark test -race ./...

# Re-render section.md and benchmark.json from a saved results directory
go -C benchmark run ./cmd/release-benchmark report --results results
```
`benchmark/` (see its README): `plan` (pure: Contenders, Workloads, schedule,
resources), `run` (Docker + oha, records `recording.json` and `raw/`;
`peakmemory.go` reads the Contender's `memory.peak` after Throughput, n/a if unreadable;
`warmPageCache` starts each Contender once, unmeasured, before round 1 so its files are cached),
`report` (pure: medians, spread, failed rows, Markdown in `markdown.go`,
`benchmark.json` in `benchmarkjson.go`; one golden built from Go data,
`report/testdata/expected-section.md` and `expected-benchmark.json`, which `-update` rewrites,
plus table tests for the special cases; the "Benchmark smoke" PR check covers real runs), `oha` (oha's flags and JSON fields),
`backend` (the Benchmark backend), `contenders/<name>/` (Dockerfile + config
per Contender: divisor, caddy, nginx, traefik; an upstream Dockerfile's `FROM`
tag is its only version pin and, embedded by `contenders.PinnedUpstreamImage`,
the Version column), `loadgenerator/Dockerfile` (the oha pin), `equivalentsetup`
(smoke mode's checks: `Check`/`Verify` pure, `Collect` sends the requests from
the `cmd/equivalent-setup-sampler` container on the host network),
`releasenotes` (Splice: the section between the `release-benchmark:begin`/`end`
markers of a release's notes; `release-benchmark splice` runs it).

### Go toolchain bump
A bump moves the `go` line of every module (`go.mod`, `integration-test/`,
`integration-test/echobackend/`, `benchmark/`) and `.golangci.yml`, the
workflows' `go-version`, and the `golang:` base images
(`integration-test/divisor.Dockerfile`, `integration-test/echobackend/Dockerfile`,
`benchmark/backend/Dockerfile`, `benchmark/equivalentsetup/Dockerfile`). Dependabot's
monthly docker entry (`.github/dependabot.yml`) bumps only the upstream Contender and oha
pins, in one grouped PR: never these bases, nor `contenders/divisor` (the image under test).

### Install
```bash
go install github.com/aaydin-tr/divisor@latest

# Docker image (config read from /etc/divisor/config.yaml)
docker run -p 8080:8080 -v "$PWD/config.yaml:/etc/divisor/config.yaml:ro" ghcr.io/aaydin-tr/divisor:latest

# Helm chart (divisor config under `config:` in values.yaml)
helm install divisor oci://ghcr.io/aaydin-tr/charts/divisor -f values.yaml
```

## Architecture

### Core Load Balancing System

`core/` has two halves (vocabulary in `CONTEXT.md`):

- **Pool** (`core/pool`: `pool.go`, `backend.go`, `rotation.go`) — owns every
  configured `Backend` (Index, address, weight, Probe URL, proxy
  client, Alive flag), runs the Probe loop every `config.HealthCheckerTime`,
  moves Backends between Alive and Down, calls `ProbeRoundStarted()` before
  each round's Probes on a `pool.ProbeRoundBalancer`, builds `Stats()` rows
  in Backend list order (`BackendHash` is the Backend's Index: its position in the Backend list
  at boot, a never-used-before number for a Backend a Reload or a Lookup added; `entry` its entry's `url`), and closes every proxy on
  `Shutdown()`. Its liveness and removal lines name a Resolved entry's Backend `Addr: ip:port, Entry: url` (`loggedName`). A round Probes every Backend concurrently
  (`probeConcurrently`, the helper a Reload's added Backends use too), then
  applies the transitions one at a time in Backend list order, none once shutdown
  began; it lasts as long as its slowest Probe. `NewPool` runs one such round
  synchronously and does not start the loop; `StartHealthChecker()` does.
  `ProbeAllBackends()` is the one Probe round, shared by the loop and by
  tests, so unit tests never race the loop. A Reload goes through `SetProbeSettings()` (only when it changes them: it restarts the loop timer) and
  `ReplaceBackends()` (added Backends Probed concurrently and Joined, removed ones Leave
  and close, survivors untouched except that a `pool.RingBalancer` re-places one whose
  `AddressOccurrence` shifted), and so does a Lookup pass that changed the Backend list; `transitionsMu` makes Probe rounds,
  Reloads and Lookup passes the Balancer's one writer. It never imports a balancer package.
- **Balancers** (one package each: `core/round-robin`, `core/w-round-robin`,
  `core/random`, `core/least-connection`, `core/least-response-time`,
  `core/ip-hash`) — selection only. Each exports `New(cfg)
  pool.Balancer`; `pool.Balancer` is `Join(*Backend)` / `Leave(*Backend)`,
  called by the Pool (single writer) on liveness transitions and Reloads, and
  `Pick(ctx)`, which runs on request goroutines and returns nil when nothing
  is Alive. `PickUntried(ctx, triedBackends)` is the Retry's pick: by the
  Balancer's own rule among the Alive Backends not in `triedBackends`
  (identity, never address), nil when none is left; the success path never
  calls it. round-robin, random and least-connection Pick as usual over the
  untried (`Rotation.UntriedAliveBackends`); w-round-robin takes turns over the
  untried Backends' slots only; ip-hash takes the ring's next untried owner
  (`ConsistentHash.OwnerOfSkipping`: where that Hash key lands once the tried
  ones Leave); least-response-time compares two untried Backends (the median
  taken over them), never claims a Trial request and skips a suspect Backend
  (`IProxyClient.ScoreExpired()`: its Trial request due or in flight), nil when
  only suspect ones are left. round-robin, random, least-connection and least-response-time
  embed `pool.Rotation` (copy-on-write Alive slice); w-round-robin keeps its
  own copy-on-write slot slice, rebuilt on every Join/Leave; ip-hash (a `pool.RingBalancer`) places each Backend on the ring
  (`pkg/consistent`, generic over the position's owner) by its address and
  `AddressOccurrence`, never its Index, so divisor instances sharing a config
  agree whatever their Reload history (ADR 0008); a Backend Joining under a
  ring key takes over the positions of the entry it replaces.
  least-response-time (a `pool.ProbeRoundBalancer`) owns its Score
  lifecycle: `Join` resets a Backend to unmeasured, and `ProbeRoundStarted`
  expires the Score of one traffic bypassed for 3 rounds (requests went to
  other Backends, none to it; a round with no requests at all counts for
  nobody), so `Pick` sends it one Trial request (`ClaimTrialRequest`).
  Otherwise `Pick` is power of two choices without replacement over Score ×
  (Pending requests + 1), an unmeasured Backend scored at the median.

The Backend entries (`core/backend_entries.go`, ADR 0015): `backendEntries` holds the
running config's Backend entries in config order and, per entry, its config and the Backends it
yielded: one at the entry's `url` for an ordinary entry; for a Resolved entry (`resolve: true`)
one per address its Lookup answered, on the entry's port, deduplicated and by ascending
address (`netip.Addr.Compare`, so `10.0.0.9` before `10.0.0.10`), none when the Lookup failed
or found no address (a warning names the entry). `newEntries` runs the Lookups of the Resolved
entries it builds concurrently (`lookUpResolvedEntriesConcurrently`), before any Backend exists,
so at boot the first Probe round covers the resolved Backends; an entry added by a Reload is
looked up the same way by `newAddedEntries`, before `applyReload`. After that the Lookup loop keeps it following DNS (below). It is the one place that knows which Backends
belong to which entry: `bootBackendList()` builds the Backend list (entries in config
order, each entry's Backends in its own order: the order of `/stats`, the boot Indexes
`0..n-1` and the Pool's Address occurrence count), `applyReload(plan)` moves a kept entry
with its Backends (the same `backendEntry`, Lookup state included, and no Lookup), builds an added
entry's, and returns the next Backend list plus the `types.AppliedReload` (the Backend addresses it
added and removed, so a Resolved entry's resolved ones, and the kept Backend count). The
Pool gets both lists through `NewPool` and `ReplaceBackends` and knows nothing of entries.
`loadBalancer.newBackend(entryConfig, dialedAddress)` builds each Backend: `Addr` and the
proxy client's dialed address are the entry's `url` or `ip:port` (IPv6 bracketed; both dialers go through
`http.DialReachingIPv6Addresses` in `pkg/http`, since fasthttp's `DialTimeout` keeps IPv4 addresses only), the Probe asks
`entryConfig.ProbeURLAt(dialedAddress)`, and `ProbeHost` and the `Host` per Attempt are the entry's `url`.

The Lookup (`types.Lookup(hostname) types.LookupOutcome`: addresses, no address found = empty
with nil `Err`, or failed = `Err`) is a function the prepared config carries (`Config.LookupFunc`,
`yaml:"-"`), as `HealthCheckerFunc` is the Probe: `prepareConfig` sets `lookup.NewSystemLookup()`
(`pkg/lookup`, `net.DefaultResolver`), tests replace it. `lookup.New(resolver)` asks `ip4`, and `ip6`
only when the name has no IPv4 address, as two `LookupNetIP` queries under one `lookup.Timeout`
(5s); any error but a `*net.DNSError` with `IsNotFound` is a failed Lookup, so a failed IPv4 query
never falls back to IPv6. Tests: `pkg/lookup/lookup_test.go` (a stub resolver under `testing/synctest`,
plus `localhost` on the system resolver) and `core/resolved_entry_test.go` (`lookupTable`, an outcome per
hostname, through `NewBalancer`).

The Lookup loop (`core/lookup_loop.go`): one ticker for every Resolved entry, every top-level
`resolve_interval` (`Config.ResolveInterval`: 5s when unset or zero, negative is
`ErrInvalidResolveInterval`; reloadable: `ApplyReload` calls `setLookupInterval` only when the plan's
`ResolveIntervalChanged`, which restarts the ticker through a size-1 `lookupIntervalChanged` signal as
`Pool.SetProbeSettings` does, so frequent Reloads leaving it alone never starve the passes), started by
`NewBalancer`. Each tick runs one pass,
`LoadBalancer.LookUpResolvedEntries()`, callable on its own as `Pool.ProbeAllBackends` is, so tests never
race the loop. A pass holds `lookupPassMu` (one pass at a time: an entry's Lookups never overlap, and a
tick that comes while one blocks is dropped), snapshots the entries and the Lookup under
`backendSetChangesMu`, looks every Resolved entry up concurrently with no lock held (a blocked Lookup holds
up no Probe round, request or Reload), then takes `backendSetChangesMu` again to apply the answers
(`backendEntries.applyLookupOutcomes`, skipping an entry a Reload removed meanwhile) and, when the list
changed, hands it to `Pool.ReplaceBackends`, which Probes and Joins the added Backends with never-used
Indexes before the removed ones Leave (their requests in flight finish). `backendSetChangesMu` is the
one-at-a-time lock between a Lookup pass's apply and `ApplyReload`'s apply: `ApplyReload` looks its added
entries up first with no lock held (`backendEntries.newAddedEntries`, which logs nothing), then takes it for
`applyReload` and the Pool's replace. Under the lock, an added Resolved entry whose Lookup failed or found no address
starts with the Backends' addresses of the removed Resolved entry at the same `url` as it stands then
(`keepTheReplacedEntrysAddresses`; "no address" continues that entry's `noAddressSince`), else logs its empty start. `applyLookupOutcome` is where an outcome meets an entry: an answer with addresses
makes the entry's Backends that set (an address already there keeps its Backend, a new one gets one, a
returning one is a new Backend) and logs info `Lookup applied` (`entry`, `added`, `removed` addresses) only
when the set changed; a failed one or one finding no address follows the next paragraph. The Lookup used is the last
applied config's (`backendEntries.lookup`, replaced by `applyReload`). `StopLookupLoop()` closes the loop under
`backendSetChangesMu` (so it waits for any pass applying, one called directly included) and waits for the loop's
pass in flight; no pass applies its answers once the stop began (each checks under the lock before applying).
Tests: `core/lookup_loop_test.go` (`lookUpResolvedEntries(b)`, `blockingLookup`, `testing/synctest` for the
interval and the stop).

DNS trouble (`applyLookupOutcome`, per-entry state on `backendEntry`): a failed Lookup keeps the entry's
Backends as they are however long it keeps failing (Probes still decide liveness); one finding no address keeps
them too until an unbroken run of such outcomes has lasted `noAddressRunThatEmptiesTheEntry` (30s, a constant,
timed by `time.Now()` at apply, `noAddressSince`), then the entry has no Backends (removed through
`ReplaceBackends` as a Reload removes them). Any other outcome ends the run, so a failure inside it restarts the
30s. The log tells each state once: warn `Lookup failed, divisor keeps the entry's Backends` (`entry`, `error`)
when a failure starts or changes (`lookup.FailureOf`: a `*net.DNSError` compares its name, server, flags and
error text after its last `": "`, since Go's resolver writes the query's source port into the text; any other error
its text; the line logs the full text), info `Lookup succeeded again` (`entry`) on the first outcome that
is not a failure (no address found counts: the DNS answered), warn `Lookup found no address for 30 seconds, the
entry has no Backends` (`entry`, `removed`) once when it empties an entry that had Backends. A failed boot (or
Reload) Lookup already counts as failing, so the same error after it logs nothing new. Tests:
`core/lookup_failure_test.go` (`testing/synctest`, direct passes with `time.Sleep` between them).

`core.NewBalancer(cfg, middlewareExecutor, proxyFunc)` is the only wiring:
it turns `cfg.Backends` into Backend entries and their Backends, picks the balancer by `cfg.Type`,
builds the Pool with `cfg.HealthCheckerFunc`, returns nil only if the type is
unknown, starts the Probe loop and the Lookup loop and returns a `core.LoadBalancer`
(`types.IBalancer`'s `Serve`/`Stats`/`Shutdown` plus `ApplyReload`, `Metrics`, `LookUpResolvedEntries` and
`StopLookupLoop`; `Shutdown` stops the Lookup loop too) — the
Pool plus the balancer as the rest of the process sees them. Zero Alive Backends at boot is a served state (a warning
is logged, requests get 503, Backends Rejoin via Probes), so divisor can
start before its Backends. `Serve` first reads the Client IP
(`ClientRequestHandler.MakeClientIPTheRemoteAddress`, ADR 0016, see Proxy Layer: once per request, before `Pick`, so the
Balancer, the 503 answer and both listener stacks see it), then answers 503 (`proxy.NoAliveBackends(ctx, tcpPeer)`)
when `Pick` returns nil, else hands the request, the TCP peer and the picked Backend's proxy
client to `proxy.ClientRequestHandler.Serve` with the Attempt loop (ADR 0011),
which returns the last Attempt: forward the first; only when it ended in a
Connection failure (`EndedInConnectionFailure`, the success path's one extra
branch) and `server.disable_retry` is off, `retryOnUntriedBackends` asks
`PickUntried` with every Backend tried so far and runs a Retry
(`Attempt.RetryAt`), at most `maxRetries` (2). nil from `PickUntried` ends it
with the last failure (502, never 503). All Attempts share one
`server.proxy_timeout` budget from the first Attempt's forward
(`Attempt.Forward` starts each Attempt's clock, its Score's too, so `OnRequest`
is outside both): the first Attempt keeps its Backend's whole `proxy_timeout`
(`DoTimeout`), a Retry gets what is left (`DoDeadline`), and `RetryAt` returns
nil with nothing left, so the client gets 504 without another Attempt. A Retry
(`IProxyClient.PrepareRetry`) rewrites `Host` (only when `Host` is per Attempt:
`!req.UseHostHeader`, see Proxy Layer) and the `$incremental` headers only while
they still hold the failed Attempt's values (a Middleware's own survive); each Retry links the Attempt it follows
(`Attempt.retryLink.failedAttempt`, allocated on the failure path so the first
Attempt stays one pointer bigger), so the failed ones are listed in order.

### Proxy Layer

`internal/proxy` handles the actual HTTP proxying, split in two:
- The client request, once (`ClientRequestHandler`, `client_request.go`; one per process, built by `core.NewBalancer`
  from a `ClientRequestPreparation` (`custom_headers`, `server.host_header`, `ServesTLS`, the Trusted proxy list)
  and the Middleware executor; belongs to no Backend): the Client IP (`MakeClientIPTheRemoteAddress`, below), the Access log entry, the once-only
  preparation (`prepareClientRequest(req, addresses)`: hop-by-hop and Connection-nominated headers, trailers, `Host` mode, URI
  credentials, `X-Forwarded-For`, the Forwarding headers, `$remote_addr`/`$time`/`$uuid`), `OnRequest` (after the
  first Attempt is prepared; a Short-circuit or error hands back its Trial request), `OnResponse`, the 502/504/500
  answer, the Streamed response hand-over, and the answered-request metrics under the last Attempt's Backend
- The Client IP (ADR 0016): `ClientRequestHandler.MakeClientIPTheRemoteAddress(ctx) TCPPeer` (`TCPPeer{IP, IsTrustedProxy, IsNotTheClientIP}`) runs first in
  `loadBalancer.Serve`. It decides trust by the TCP peer alone (`ctx.RemoteIP()`, unmapped; an empty list returns before
  touching the address or a header, and a peer that is not trusted before the header: no allocation either way) and, for a
  Trusted proxy, runs the walk `trustedproxy.List.ClientIP(tcpPeer, forwardedForLines)` (`pkg/trustedproxy/client_ip.go`,
  pure) on `PeekAll("X-Forwarded-For")`: the request as it arrived, before hop-by-hop handling. The walk reads the lines
  from the last to the first and each from the right (`cutRightmostEntry`; an empty or whitespace line is dropped by
  `trustedproxy.IsAForwardedForLineWithoutEntries`, the rule `appendForwardedFor` drops it by too, while an entry is trimmed of spaces and tabs only, RFC 9110's optional
  whitespace (`trimOptionalWhitespace`), so one set off by any other whitespace is not an address; no cap on entries): a Trusted proxy's address is passed over, the first entry that is not
  one is the Client IP, the leftmost when all are, and an entry that is not an address (an empty element included) returns
  the last address reached, the TCP peer at the right end. `addressOfEntry` is the one place that decides what an address is
  (`cutBracketsAndPort`: `IPv4:port`, `[IPv6]`, `[IPv6]:port`; without brackets a port needs exactly one colon, so an
  unbracketed IPv6 entry is read whole; brackets and a zone are IPv6's; the zone is sliced off before `netip.ParseAddr`,
  which would intern client text in `unique`; the result is unmapped, as a peer is matched). A Client IP that differs from
  the TCP peer becomes the request's remote address (`ctx.SetRemoteAddr(&net.TCPAddr{IP})`, no port; fasthttp clears the
  override before a kept-alive connection's next request: on the fasthttp recheck list), so ip-hash, the Access log,
  `$remote_addr` and a Middleware's `ctx.RemoteIP()` read it where they always did, rendered by `net.IP.String()` as a TCP
  peer's is (one spelling per address); the ip-hash package and the Middleware contract did not change. The TCP peer is
  handed on explicitly (`Serve(ctx, tcpPeer, ...)`, `NoAliveBackends(ctx, tcpPeer)`), never read back from ctx: it alone
  decides trust, it is what `appendForwardedFor` appends, and `server.max_conns_per_ip` counts it (fasthttp, before a
  request is read). `renderClientRequestAddresses(ctx, tcpPeer)` is the one place that writes the two addresses as strings
  (`clientRequestAddresses`, for `Serve`, `prepareClientRequest` and `NoAliveBackends`): one string for both unless
  `TCPPeer.IsNotTheClientIP`, so a Trusted proxy that is itself the Client IP allocates what any other peer does, and its
  `accessLogTrustedProxy()` is the TCP peer's address only when that peer is a Trusted proxy. A chain that gave nothing writes
  no Application log line and no metric
- `Host` (ADR 0013): `prepareClientRequest` sets `req.UseHostHeader` (fasthttp writes the Host header, else the
  URI's host) when the client sent a `Host` under `server.host_header: client` (the default), or when a
  `custom_headers` key names `Host` (`customHeadersSetHost`); then `Host` is once per client request. Otherwise it is
  per Attempt: `PrepareAttempt`/`PrepareRetry` set the URI's host to the Backend's `Host` (`IProxyClient.HostPerAttempt()`, below) only while
  `!req.UseHostHeader` (`backend`, or a request without `Host`). Under `client`, `runOnRequest` snapshots the URI's
  host and, after `OnRequest`, `sendTheHostOnRequestSet` copies a changed one into the Host header and recomputes
  `UseHostHeader`, so `Request.SetHost` and `Header.SetHost` both reach the Backend; under `backend` (no custom
  `Host`) OnRequest keeps 1.x's contract. Probes are built in `pkg/http` (`types.IsHostAlive(url, host, expectedStatus)`): one connects where its URL
  says and always sends the `Host` it is given, the Backend's `pool.Backend.ProbeHost` (its `Host` per Attempt). Every Probe
  opens a new connection (`Connection: close`), and its dial ends as an Attempt's does (`DialTimeoutWithin`, applied in
  `newProbeClient` around the injected dial); `health_checker_timeout` stays one deadline over dial, write and read
- Forwarding headers (`setForwardingHeaders`, after `appendForwardedFor`, before custom headers so those win):
  from a peer that is not a Trusted proxy, every Forwarding header is deleted (`deleteForwardingHeaders`, one
  name scan, no allocation): `isAForwardingHeader` matches any `X-Forwarded-*` but `X-Forwarded-For`, plus `Forwarded`,
  `Front-End-Https` and `X-Url-Scheme`, reading `_` as `-` in any case (a CGI-style Backend reads `X_Forwarded_Proto`
  as the same, so an underscore `X_Forwarded_For` goes too), then `X-Forwarded-Proto` is set to the
  startup constant (`https` iff `config.Server.ServesTLS()`, never `ctx.IsTLS()`: the HTTP/2 adapter's ctx has no
  TLS conn) and `X-Forwarded-Host` to the client's Host header (skipped when empty). From a Trusted proxy
  (`TCPPeer.IsTrustedProxy`, decided once in `MakeClientIPTheRemoteAddress`, `pkg/trustedproxy`) they all
  pass byte for byte and divisor sets each of its two only when no line of it has a value (`sentWithAValue`)
- One Attempt at one Backend (`Attempt`, `attempt.go`, through `IProxyClient.PrepareAttempt`/`ForwardAttempt`):
  count the request and consume its Request sequence number, set `$incremental` (and `Host` when per Attempt), forward, record the
  Score, count a failure by reason. `ForwardAttempts` (`core`'s Attempt loop) runs them; the first Attempt
  shares the Middleware context's allocation (`clientRequestState`), so the success path allocates as before.
  `Attempt.EndedInConnectionFailure()` is the Retry's condition (`classifyBackendFailure`: the pinned dialer marks
  its errors, `boundDialByRequestTimeLeft`, all but divisor's own exhausted descriptors, buffers or local ports:
  `localResourceExhaustionErrnos`, per OS, stay `other`, not Retried, no idle-connection close). An Attempt that
  reached a connection is never a Connection failure, whatever its last error: fasthttp's Repeat of an idempotent
  request on the same Backend may end with a failed dial, so the pinned `RetryIfErr`
  (`repeatIdempotentRequestNotingItReachedAConnection`, fasthttp's own rule; fasthttp calls it only after a send that
  took a connection) notes it on the request, and the failure path takes the note
  (`takeReachedAConnectionNote`): `other`, 502, not Retried, idle connections still closed. The proxy client pins `DialTimeout`, not `Dial` (fasthttp passes only
  `DialTimeout` what is left of the request's timeout), so each dial ends by min(3s `DefaultDialTimeout`, the
  Attempt's share of the `proxy_timeout` budget), the rule a Probe's dial shares (`http.DialTimeoutWithin` in `pkg/http`): a dial the budget cut short is a timeout (504, never Retried), a
  dial that timed out on its own 3s a Connection failure. Tests inject a black-holed dial through
  `proxy.NewProxyClientDialing` (`core/dial_bound_test.go`). A Connection failure, or a connection the Backend closed
  (`fasthttp.ErrConnectionClosed`) or reset (errno, `connection_reset_*.go`), closes that Backend's idle pooled
  connections (`HostClient.CloseIdleConnections`, never those in use; ADR 0011); a timeout closes nothing
- `ProxyClient` wraps `fasthttp.HostClient` for each backend
- A Backend's dialed address and its `Host` are two values (ADR 0015): `proxy.ProxyFunc(entryConfig, dialedAddress, customHeaders)`
  builds a proxy client that opens its connections to `dialedAddress` (`Address()`: the name in `/stats`, `/metrics`, the
  Access log's `backend`/`failed_backends` and the failure log lines; Request sequence number and Score belong to it)
  and sends `entryConfig.Url` as `Host` when `Host` is per Attempt (`HostPerAttempt()`; a Retry compares against the failed
  Backend's `HostPerAttempt()`, never its address). They are equal for an ordinary entry's Backend; a Resolved entry's
  Backend is dialed at its resolved `ip:port` and sends the entry's `url`. `internal/proxy/dialed_address_and_host_test.go` builds clients where they differ.
  `Stat()`/`Metrics()` carry the entry's `url` as `Entry`; `ResolvedEntry()` is that `url` only for a Resolved entry's
  Backend (the Access log's `backend_entry`, the Pool's log lines), else empty
- Removes hop-by-hop headers (Connection, Keep-Alive, Upgrade, etc.); a WebSocket handshake gets `Connection: Upgrade` and
  `Upgrade: websocket` written back (below)
- Appends the TCP peer, never the Client IP, to `X-Forwarded-For` (a chain, not a Forwarding header; `appendForwardedFor`), whoever sent the chain: behind a Trusted proxy the Backend receives `client, proxy`
- Forwards headers as the client sent them: no default `Content-Type` or `User-Agent`; URI userinfo becomes `Authorization: Basic` in `prepareClientRequest` (a client Authorization header wins)
- Supports custom headers with special variables: `$remote_addr` (the Client IP), `$time`, `$uuid`, `$incremental`
- Tracks metrics: total requests, average response time, last use time, Pending requests (an open stream counts until it ends,
  a WebSocket handshake from its Attempt until its WebSocket ends: `webSocketPendingRequestCount`) for `/stats`;
  for `/metrics` (ADR 0014), fixed arrays of atomics read by `ProxyClient.Metrics()`: status-code counts
  (`answered_requests.go`) and the duration histogram (`request_durations.go`), both fed once per client request
  where the Access log entry completes, and failed-Attempt counts by `types.BackendFailureReason` (its `String()`
  is the `reason` label; `backend_failures.go`, `classifyBackendFailure`, the dialer marking its own errors)
- Response batching (`server.disable_response_batching`, on by default; ADR 0010 holds the measurements): `NewFasthttpHandler` calls
  `runtime.Gosched()` before fasthttp writes a response that isn't streamed, so one netpoll batch's responses
  go out back-to-back (measured +41-48% req/s on one core, +19-28% at GOMAXPROCS 2 with a 2-core cpuset or a
  1- or 2-CPU quota). The config owns the CPU rule: `prepareServer` sets `DisableResponseBatching` to true
  whenever GOMAXPROCS at startup (`startupGOMAXPROCS`, read once so a Reload compares like with like) is above
  2, where the yield only delays the write (-7% at 4 cores); the handler just takes the flag. The tests'
  "fasthttp with response batching" listener stack covers it. Go rounds a CPU quota under 2 up to GOMAXPROCS 2, so a
  `limits.cpu: 1` pod batches at GOMAXPROCS 2
- Keeps least-response-time's Score (`RecentResponseTime`, a lock-free moving average) and its
  Trial request state (`noTrialRequest` → `trialRequestDue` on `ExpireRecentResponseTime`, which
  leaves a due or claimed one alone → `trialRequestClaimed` on `ClaimTrialRequest`): the next sample replaces the Score instead of
  averaging in (`consumeScoreExpiry`), and an `OnRequest` Middleware answering the claimed
  request hands it back (`HandBackTrialRequest`)
- Streamed responses (`server.streaming`, ADR 0007) live in `streaming.go`:
  `forwardAllowingStream` applies the streaming rule; a `streamedBody` is
  attached to the response and pumped by the server after
  `ClientRequestHandler.Serve` returns, re-arming the idle deadline before every
  Read through the dialer-wrapped `backendConn`, and the client write
  deadline after it (`boundClientWrites`: fasthttp `ctx.SetWriteDeadline`,
  net/http `ResponseController.SetWriteDeadline`, never past
  `write_timeout`), so a client that stops reading is reaped too. A Read's
  bytes count as forwarded once the stack asks for more, which both stacks
  do only after writing them. `endWith` ends a stream
  once (first cause wins): Pending count, debug `Streamed response ended`
  with its `cause`, and the stream's Access log line. A client watch ends
  it from its own goroutine — `NewFasthttpHandler` (the HTTP/1.1 server's
  Handler) reads `ctx.Conn()`, the net/http adapter uses
  `context.AfterFunc(r.Context())` — so anything `endWith` reads is atomic
  and copied out of ctx
- WebSockets (ADR 0017; `websocket_handshake.go`, `websocket.go`, `websocket_idle_timeout.go`,
  `websocket_access_log.go`). The rule `isWebSocketHandshake` (GET, `IsHTTP11()`, exactly one `Upgrade` line
  equal-folding `websocket`, `Connection` listing `upgrade` over every line, no declared body: `ContentLength() > 0`,
  `-1` or any `Transfer-Encoding`; fasthttp and the net/http adapter turn an empty chunked body into none first, so
  such a GET is a handshake) runs once in `Serve` (`recognizeWebSocketHandshake`, before `prepareClientRequest` strips
  the headers; never with `DisableWebSockets`) and marks the request with a user value (`markAsWebSocketHandshake`: a
  field on `Attempt` would move `clientRequestState` up a size class). The adapter deletes `Upgrade` from a request
  received over HTTP/2 first (`arrivedOverHTTP2`). `runOnRequest` shows OnRequest both headers on a
  handshake (`setTheWebSocketUpgradeHeaders`, which `switchTo` uses on the 101 too) and deletes an `Upgrade` OnRequest set on any other request.
  `ForwardAttempt` sends a handshake through `forwardWebSocketHandshake`: its own connection from
  `ProxyClient.dialBackend` (the pool's `boundDialByRequestTimeLeft(dialTCP)`: `HostClient` closes the connection
  on a 101), the Attempt's deadline on it until the answer, both headers written again right before `req.Write`,
  the answer read whole by `ReadLimitBody(br, 0)` (`handshakeFailure` maps a deadline to `fasthttp.ErrTimeout` and an
  early EOF to `ErrConnectionClosed`, so `classifyBackendFailure` is shared). A 101 not naming websocket is
  `errSwitchToAnotherProtocol` (`other`, 502); any other status closes the connection and is an ordinary response;
  the Score samples the time to the answer. A 101 leaves a `webSocket` on the handshake. After OnResponse `Serve`
  calls `switchUnlessTheDrainBegan`: still a 101 → `switchTo(res)` (renders the 101 head, attaches the webSocket as
  the body stream: `webSocketOf(res)`), else `closeBeforeTheSwitch`. The stack takes the client connection over
  after `Serve` returns: `takeOverClientConn` (fasthttp `HijackSetNoResponse(true)` + `Hijack`, never skipped
  during shutdown; closes through `UnsafeConn()`, `connectionUnder`, as the hijacked conn's `Close` is a no-op; counts
  it in `HandedOverClientConnections`, whose `EndTheWebSocketOfAConnectionClosedBeforeTheTakeover`, the fasthttp
  server's `ConnState`, ends with `client failed` a switched WebSocket whose hijack fasthttp dropped after a failed flush
  or deadline reset: fasthttp then closes the conn and never releases the ctx, so no body-stream `Close` comes) or `takeOverHTTP1ClientConn` (net/http `ResponseController.Hijack`; a failure
  is `notCarried` + `ErrAbortHandler`). `carryBytes` writes the 101 head itself (the same bytes on every stack),
  copies both ways (`copyBytes`: what was read is written before the read's error ends it) on the stack's own
  goroutine plus one, and returns once both copies stopped; `reportEnd` (once) then runs `onEnd`
  (`ProxyClient.webSocketEnded`: open and Pending counts down, debug `WebSocket closed` with `backend`, `cause`,
  `bytes_to_client`, `bytes_to_backend`, `error` on a failed cause; wrapped by `logAccessAtEnd` for the Access log line
  in `Serve`'s deferred step, before the takeover) and leaves the drain. `endWith` ends once (first cause wins:
  `client closed`, `backend closed`, `client failed`, `backend failed`, `idle timeout`, `shutdown`) and closes both
  connections at once, never a half-close; nothing after the switch is a failed Attempt or a Score sample. The idle
  rule (`webSocketIdleWatch`) is one `time.AfterFunc` timer per WebSocket, no deadline: no byte written either way
  for `websocket_idle_timeout`, or a write in flight that long, ends it (closing under a Write in flight makes
  `tls.Conn.Close` skip close_notify). Both stacks clear the client conn's deadlines at the takeover, so the server
  timeouts stop applying; `max_conn_duration` never touches the dialed connection. A Backend that goes Down or is
  removed keeps its WebSockets: closing a proxy client closes pooled connections only
- The drain (`drain.go`, ADR 0017 amending ADR 0007): `ClientRequestHandler` owns `openEventStreamsAndWebSockets`,
  the registry of what Graceful shutdown ends instead of waiting for. A member is an `endedByTheDrain`
  (`endBecauseTheDrainBegan()`: end with the cause `shutdown`, return once its Access log line is written).
  An event stream (`streamedBody.isEventStream`, the Backend's media type) joins in `Serve`'s deferred step after
  its Access log entry is set up (`completeDrainRegistration` → `opened`) and leaves from `endWith` (`ended`). A WebSocket
  registers in the step that decides its switch (`switchUnlessTheDrainBegan` → `openUnlessTheDrainBegan`): once the
  drain began its 101 becomes a 503 (`refuseBecauseTheDrainBegan`, Backend connection closed), so no client gets a 101
  without a WebSocket; `completeDrainRegistration` closes its `drainRegistration.endSetUp` (`webSocketDrainRegistration`) after the Access log wrap, and it leaves from
  `reportEnd` (`leaveTheDrainReportingTheEnd`). Its `endBecauseTheDrainBegan` reports the end itself when no listener stack took it
  over. `BeginDrain()` (`LoadBalancer.BeginDrain` →
  `ClientRequestHandler.BeginDrain`) marks the registry, ends every member outside the lock, all at once (Go's TLS
  gives each closing client conn up to 5s of close_notify), and returns after the last; from then on `opened` ends a
  member at once, so an event stream whose headers arrive later is cut as it opens (headers sent, then the cut). `errCutByTheDrain` wraps
  `io.ErrUnexpectedEOF` so fasthttp does not log it; a cut on the `shutdown` cause also sets the client write
  deadline in the past (`interruptClientWrites`, after `ended` is stored; `Read` checks `ended` after arming),
  so a client that stopped reading cannot hold the drain until `stream_idle_timeout` (net/http over TLS still
  spends up to Go's 5s `close_notify` write on it). Any other Streamed response is not a member and runs
  through the drain like a buffered request

### Configuration System

`pkg/config`:
- YAML-based configuration with validation in `PrepareConfig()`; decoding is strict (`KnownFields`), so an unknown or removed key is a startup error
- Auto-sets defaults if not specified (e.g., `health_checker_time: 5s`, `resolve_interval: 5s`, `type: round-robin`)
- Backend `url` is normalized to a dialable Backend address (`host:port`): optional `http://` and bare trailing slash stripped, missing port defaults to 80; path/query/userinfo and `https://` are rejected at startup (ADR 0004: backends are plaintext-only)
- Backend `resolve` (bool, ADR 0015) makes the entry a Resolved entry (see Core); on a `url` whose host is an IP address it is `ErrResolveOnAnIPAddress`, naming the entry's index. Every other key of the entry applies to each Backend it yields, `weight` included (weights count per Backend under w-round-robin)
- HTTP/2 requires TLS (cert_file + key_file must be provided); on any `http_version`, one of the two set without the other is a startup error naming the missing key
- Backend `health_check_path` must start with `/` (startup error naming the Backend's index)
- Weighted round-robin with a single Backend stays `w-round-robin` (its unset `weight` defaults to 1), so a Reload can cross one Backend in either direction
- Under w-round-robin, a Backend `weight` above 1000 once divided by the gcd of every configured weight is a startup error naming the Backend's index (that bounds its slots under any Alive subset); other Balancers ignore `weight`, so it is not bounded there
- w-round-robin gives each Alive Backend weight/gcd slots (gcd over the Alive weights), so every Join/Leave rebuilds every Backend's slots
- `server.host_header` (`client` | `backend`, default `client`, `HostHeaderClient`/`HostHeaderBackend`; any other value is `ErrInvalidHostHeader`) and `server.trusted_proxies` (list of CIDRs or bare IPv4/IPv6 addresses, default empty = trusts nobody), both restart-only (ADR 0013). `prepareServer` parses the list into `Server.TrustedProxyList` (`yaml:"-"`, `trustedproxy.Parse`; `PlanReload` compares the strings): a CIDR with host bits set is masked, an IPv4-mapped entry matches as the IPv4 range it names, one wider than `::ffff:0:0/96` is `trustedproxy.ErrIPv4MappedEntryWiderThanTheMappedRange`; an empty string, hostname, port, brackets, zone, range or surrounding whitespace is a startup error naming the entry's index (`trustedproxy.ErrInvalidEntry`). `Server.ServesTLS()` (cert_file and key_file both set) decides `X-Forwarded-Proto` once at startup. The one list also decides whose `X-Forwarded-For` the Client IP is read from (ADR 0016: no key, second list or switch was added, and a Reload still rejects a changed list). The Helm chart and the Kubernetes example set neither key
- `ip_hash.header` (`Config.IPHash.Header`, restart-only): the header whose value is ip-hash's Hash key;
  `checkIPHashOptions` makes it a startup error under any other `type` (`ErrIPHashOptionWithoutIPHash`) or when it
  is not an RFC 9110 token (`ErrInvalidIPHashHeader`, `isHeaderNameToken`); empty is unset
- `server.disable_websockets` (bool, `ClientRequestPreparation.DisableWebSockets`) and `server.websocket_idle_timeout`
  (default `DefaultWebSocketIdleTimeout` 5m, `0` = default, negative = `ErrInvalidWebSocketIdleTimeout`, no unlimited
  setting; copied onto every `config.Backend.WebSocketIdleTimeout`, `yaml:"-"`, in `prepareBackends`, as
  `StreamIdleTimeout` is, and from there onto the proxy client), both restart-only (ADR 0017). The Helm chart and the
  Kubernetes example set neither key
- `PlanReload(running, newYAML)` is the pure Reload classifier (ADR 0006): it
  parses and prepares the new config, rejects it as invalid
  (`ErrReloadInvalidConfig`) or for changed restart-only keys
  (`*RestartRequiredError`, every key named, found by reflecting over yaml
  tags), else returns a `ReloadPlan` naming Backend entries, not Backends
  (`KeptEntries`, `AddedEntryNextPositions`, `RemovedEntryRunningPositions`, by
  position in `backends`; an entry differing in any key, `resolve` included, is a
  removal plus an addition), plus `ProbeSettingsChanged` and `ResolveIntervalChanged`.
  Only `backends`, `health_checker_time`, `health_checker_timeout` and
  `resolve_interval` are reloadable; a new key is restart-only by default.
  It prepares with `skipCertificateFiles` (ADR 0012): a Reload never reads the
  certificate files (no existence check, no pair load), so one landing mid-renewal
  is still applied; boot's `PrepareConfig` reads them (`readCertificateFiles`).
  The pure rules (both keys or neither, HTTP/2 needs TLS) hold on both paths, and
  `cert_file`/`key_file` stay restart-only
- `logging:` section: `logging.format` (`json` | `console`, default `json`),
  `logging.level` (zap levels, default `info`) and `logging.access_log`
  (default `false`). Application logs go to stderr only; the Access log (one
  JSON line per answered request, always JSON) is the only thing on stdout.
  There is no file logging. `main.go` installs a default json/info logger
  before the config parses and re-initializes it (plus the access logger)
  from the validated config after `PrepareConfig`. The access logger lives in
  `pkg/logger/access.go`; `internal/proxy` emits at request completion
  (`ClientRequestHandler.Serve` and the `NoAliveBackends` 503 path; a Streamed
  response's line at stream end, `streamedBody.logAccessAtEnd`; a WebSocket's at its end, `webSocket.logAccessAtEnd`
  through `logger.LogWebSocketAccess`, the only line with `bytes_in`, written last; `AccessLogEntry` gained no field,
  being 160 bytes, a size class), gated by
  `logger.AccessLogEnabled()`. One line per client request: `backend` and
  `request_seq` are the last Attempt's, `failed_backends` (`AccessLogEntry.FailedBackends`,
  omitted when empty, so a line without a Retry is unchanged) the earlier ones in Attempt order
  (`Attempt.earlierFailedAttempts`), all addresses; `backend_entry` (`AccessLogEntry.BackendEntry`) is written only
  when the last Attempt's Backend came from a Resolved entry, so every other line is unchanged; `client_ip` is the Client IP
  (`ctx.RemoteIP()` after `MakeClientIPTheRemoteAddress`), and `trusted_proxy` (`AccessLogEntry.TrustedProxy`, right after `client_ip`) is the TCP
  peer's address, written only when that peer is a Trusted proxy, on all three kinds of line (answered, Streamed at its end, the
  no-Alive-Backend 503), so a line from any other peer is unchanged; `client_ip` equal to `trusted_proxy` is the only report of a
  chain that gave nothing. `accessLogFieldCapacity` stays 11 although a line with every optional field has 12: a twelfth slot
  moves every line's field slice up a size class. `short_circuit` and `bytes_in` never share a line (a Short-circuit
  replaces the 101), so 12 holds for a WebSocket's line too. The Application log gets one Info line per failed Attempt
  (`logAttemptFailure`), the last one included, written in Attempt order once the last Attempt
  returns and before `OnResponse`, whatever `OnResponse` then does

### Monitoring

`internal/monitoring`:
- Separate HTTP server for metrics (default: localhost:8001); the dashboard (`index.go`) loads only what it serves itself: Chart.js is vendored at `assets/chart.umd.js` (`go:embed`, served at `/assets/chart.umd.js`), system fonts; `monitoring.disabled: true` (restart-only) never starts it: `main.go` keeps a nil `*monitoring.Server` and graceful shutdown skips its steps
- `/stats` and the dashboard: CPU, RAM, goroutines, open connections (`statsCollector`, gopsutil) and `Stats()` rows;
  the dashboard keeps one card per row (keyed by `backend_hash`, in row order, the `entry` under the address when they
  differ) and at each poll removes a card whose row is gone, destroying its chart. No automated test: checked by hand (each with `entry`)
- `/metrics` (`prometheus.go`): one `metricsCollector` builds every `divisor_*` series but the certificate gauge (below) as constant metrics at
  scrape time from `LoadBalancer.Metrics()` (read through `monitoring.StatsAndMetricsSource`; the read beside `Stats()`: per Backend its address, entry, Index,
  liveness, connections, status-code counts, histogram and failure counts, plus the no-Alive-Backend 503
  count) and the listener's `ClientConnectionsCount()` (`measured` false on the HTTP/2 stack, so
  `divisor_client_connections` is absent there). No poller: a removed Backend's series just stop. Each
  server has its own registry, gathered beside the default one (`go_*`, `process_*`, `promhttp_*`), so
  more than one Monitoring server runs in a test process. Every per-Backend series is labeled `address`, `entry`
  (the entry's `url`: `address` itself for an entry that is not resolved, empty on the no-Alive-Backend 503 series)
  and `index`. Names and rules: ADR 0014 (`entry`: ADR 0015); the old-to-new table: `docs/observability.md`.
  Neither the Client IP nor the Trusted proxy is a label or a series, here or in `/stats` (ADR 0016): the Access log's
  `client_ip` and `trusted_proxy` are their only report
- WebSockets (ADR 0017): `divisor_open_websockets{address, entry, index}` reads `BackendMetrics.OpenWebSockets`
  (`ProxyClient.OpenWebSocketCount()`), every Backend at 0 included, so a removed Backend's series stops while its
  WebSocket runs on. `divisor_requests_total{code="101"}` and the histogram are fed at the switch, by `Serve`'s
  deferred `RecordAnsweredRequest` like any request, never at the WebSocket's end. On fasthttp,
  `ClientConnectionsCount()` (so `divisor_client_connections` and the dashboard's `open_conn_count`) adds
  `proxy.HandedOverClientConnections`, the client conns handed to WebSockets, which fasthttp stops counting; the
  HTTP/2 stack stays unmeasured. A WebSocket's own Backend connection is in neither `conns_count` nor
  `divisor_backend_connections` (both read `HostClient`). `/stats` rows gain nothing: Pending requests already include
  open WebSockets
- `divisor_tls_certificate_expiry_timestamp_seconds` (ADR 0012): a `GaugeFunc` reading
  `ServedCertificate.NotAfter()` at scrape time, so it follows every Certificate reload; registered only
  when main hands `monitoring.Start` a non-nil `*certificate.ServedCertificate` (TLS on)
- Probe endpoints for orchestrators: `/healthz` (liveness) answers 200
  whenever the process runs; `/ready` answers 200 once the listeners are
  bound and 503 from the moment graceful shutdown begins
  (`Server.MarkNotReady`, called first in `performGracefulShutdown`).
  Backend health never gates either — zero Alive Backends is divisor
  working, answering 503s
- Per-backend stats: average response time, request count, last use time
- A failed gopsutil read keeps the last good CPU/memory values (logged); Backend rows never depend on it, and a scrape never calls gopsutil

### Main Server Flow

1. Start watching the config file → `reload.WatchConfigFile()` (before the read, so an edit during startup is queued, not missed; a watch failure is logged, not fatal)
2. Parse config file → `config.ParseConfigFile()`
3. Prepare/validate config → `config.PrepareConfig()`
4. Create the Pool + balancer → `core.NewBalancer()` (every Resolved entry's first Lookup, then the first Probe round, run synchronously here; a Lookup can add up to 5s)
5. The Probe loop and the Lookup loop start inside `NewBalancer` (`Pool.StartHealthChecker()`, `startLookupLoop`)
6. With TLS on, the first load of the served certificate → `certificate.LoadServedCertificate()` (`loadServedCertificate` in `main.go`; a pair that does not load is fatal), which starts the Certificate file check and the Certificate reload's SIGHUP consumer (`reloadCertificateOnEverySignal`, its own `notifyOnSIGHUP` channel)
7. Bind the client-facing address via `internal/server.Listen()` (the Monitoring server binds through it too: a port in use is fatal, never shared; an IPv4 `host` binds `tcp4`, so `0.0.0.0` stays IPv4-only; `config.GetAddr()` brackets an IPv6 `host`) and start the server via `internal/server.Start()` (fasthttp serving `proxy.NewFasthttpHandler` for HTTP/1.1, net/http serving `proxy.NetHttpAdapter` for HTTP/2; with TLS on, both get a `tls.Config` whose `GetCertificate` is the `server.GetCertificateFunc` main passes, nil with TLS off, and `ServeTLS(ln, "", "")`, so they read no certificate file); it returns a stack-agnostic `Server` plus a channel that reports a Serve failure
8. Unless `monitoring.disabled`, start the monitoring server via `monitoring.Start()` (binds synchronously; a bind failure is fatal; `/metrics` is built at scrape time from `LoadBalancer.Metrics()`, no poller)
9. Create the `reload.Reloader` (`internal/reload`), route SIGHUP to it on its own channel (`reloadOnEverySignal`; the Certificate reload got its own in step 6) and hand the Reloader to the config file watch (`ConfigFileWatch.StartReloading`)
10. Select on SIGINT/SIGTERM (graceful shutdown, `server.graceful_shutdown_timeout`, default 30s) vs a Serve failure (fatal, non-zero exit)

### Reload

`internal/reload.Reloader.Reload(trigger)` is the one entry point every
Reload trigger calls (SIGHUP and the config file watch): it re-reads the config file, runs
`config.PlanReload` against the last applied config, applies an accepted plan
via `LoadBalancer.ApplyReload` (the Backend entries turn it into the next Backend list for
`Pool.ReplaceBackends`; an added Resolved entry is looked up there first, a failed Lookup leaving it
empty for the loop to fill, never rejecting the Reload; a changed `resolve_interval` restarts the Lookup
timer), and logs `Reload applied` with the `types.AppliedReload` `ApplyReload` returns (the Backend
addresses actually added and removed, a Resolved entry's resolved ones, and `kept_backends`, a Backend
count; `reload.Target` reports it because only the load balancer knows the addresses) or `Reload rejected, divisor keeps serving the running
config` (with the error naming the keys). Calls are serialized; `Close()`
(graceful shutdown calls it right after `/ready` flips) waits for one in flight and refuses later
ones. `/metrics` labels each Backend's series by `address`, `entry` and `index` (its Index) and drops a removed Backend's series.

`reload.ConfigFileWatch` (fsnotify) watches the config file's directory, not
the file: an event naming the config path (Chmod-only ignored), or the config
path now resolving to a different file (kubelet renames the ConfigMap
`..data` symlink and never writes `config.yaml`), counts as a change. A burst
of changes Reloads once, after `ConfigFileQuietPeriod` (1s) without one
(trigger `config file change`). Edits through a symlink into another
directory, or to a single-file Docker bind mount from the host, raise no
event there: SIGHUP covers them (ADR 0006).

### Certificate reload

`internal/certificate.ServedCertificate` (ADR 0012) owns the pair at `server.cert_file` /
`server.key_file` being served; it exists only with TLS on. `LoadServedCertificate` is the first
load (logs `Serving the TLS certificate` with `not_after`); `GetCertificate` is one atomic load
per handshake, never a lock; `NotAfter()` is the served leaf's expiry. `Reload(trigger)` reads both
files and compares their bytes (or a read error, by its text) with the last pair read, served or
rejected: a changed pair is loaded by `pairRead.load` (`tls.X509KeyPair`: the key must match,
expiry is not judged; the one loader of the served certificate's first load and every Certificate
reload, while config preparation at boot checks the pair separately in `prepareTLS`) and swapped in,
else the running one stays. It logs
`Certificate reload applied` (`trigger`, `not_after`; plus a warning when already expired),
`Certificate reload rejected, divisor keeps serving the running certificate` (`trigger`, `error`,
the running `not_after`; on every SIGHUP, the same broken bytes included) or `Certificate reload
found no change`. The Certificate file check (`StartCertificateFileCheck`, every
`CertificateFileCheckInterval`, one minute, a constant, not a config key) runs the same step with
trigger `certificate file check` (`checkCertificateFiles`) but logs only a changed pair, so unchanged
bytes log nothing and a pair that stays broken (or a file that stays missing) logs once per content;
its retry is what completes a renewal caught half-written, and it needs no signal (Windows has no
SIGHUP). Calls are serialized; `Close()` waits for one in flight, refuses later ones
(`ErrCertificateReloadClosed`) and stops the check's goroutine, waiting for it. It is not a Reload:
SIGHUP reaches each through its own `signal.Notify` channel and goroutine (`reloadCertificateOnEverySignal`,
`reloadOnEverySignal`), so a slow Reload never delays a Certificate reload and neither reads the other's
result; with TLS off SIGHUP runs only the Reload. The config file watch never triggers it. User docs:
`docs/configuration.md#certificate-reload`, the certbot deploy hook in `docs/deployment/systemd.md`.

### Graceful Shutdown

Implemented in `performGracefulShutdown()`:
- Flips the monitoring server's `/ready` to 503 first, before anything waits,
  so orchestrators stop routing new traffic during the drain
- Closes the `ServedCertificate` first (cheap), then stops the Lookup loop (`LoadBalancer.StopLookupLoop`,
  waiting for its pass in flight, whose answers are dropped), then the config file watch and the Reloader
  (`stopReloading`), waiting for a Reload in flight (it may be Probing the Backends it adds), so no
  Reload or Lookup touches the Pool and no Certificate reload swaps the certificate during shutdown
- Begins the drain (`LoadBalancer.BeginDrain`, `internal/proxy/drain.go`): every open event stream is cut and every
  open WebSocket closed (both connections, no Close frame), all at once, each with its Access log line and the cause
  `shutdown`; it returns once every line is written. Later an event stream is cut as it opens and a handshake whose
  Backend answered `101` gets 503 (its Backend connection closed): a WebSocket registers in the step that decides its
  switch (`switchUnlessTheDrainBegan`), so the drain either ends it or the handshake is refused. The drain reports the
  end of a WebSocket no listener stack took over. Neither server's own
  shutdown waits for or closes a handed-over connection, so this is what ends WebSockets
- Stops accepting new connections; every response written during the drain carries `Connection: close`
  (fasthttp's `CloseOnShutdown` in `internal/server`; net/http does it by itself)
- Waits for in-flight requests to complete
- Stops the monitoring server (a scrape in flight finishes first) so nothing reads Pool stats after the next step
- Stops the Probe loop and waits for a round in flight (capped by `types.HealthCheckerStopTimeout`)
- Closes idle connections via `balancer.Shutdown()` → `Pool.Shutdown()`
- Timeout from `server.graceful_shutdown_timeout` enforced (default 30s);
  hitting it exits 1. A Streamed response that is not an event stream (a
  download without a declared length) is waited for, so one still open at the
  timeout does exactly that (ADR 0007, ADR 0017). `main_graceful_shutdown_test.go`
  runs `performGracefulShutdown` with only event streams open, `main_websocket_shutdown_test.go` with only WebSockets

## Release / distribution

A `v*` tag runs `.github/workflows/goreleaser.yml`:
- goreleaser (`.goreleaser.yaml`) builds the binaries (ldflags set `main.version`/`main.commit`)
  and, via `dockers_v2`, a `linux/amd64`+`linux/arm64` image pushed to `aaydintr/divisor` and
  `ghcr.io/aaydin-tr/divisor`, tagged `vX.Y.Z`, plus `vX.Y` and `latest` unless a prerelease;
  a prerelease tag (`vX.Y.Z-rc.N`) also becomes a GitHub prerelease, never the "Latest" release
- The root `Dockerfile` is that release image: it copies goreleaser's prebuilt binary onto
  distroless `static-debian13:nonroot` (no shell). The integration suite builds its own Alpine
  image from `integration-test/divisor.Dockerfile`; never point the suite at the root one
- `charts/divisor` is packaged by `.github/scripts/helm-package-chart.sh` (version = tag
  without `v`, appVersion = tag, so it defaults to that release's image) and pushed to
  `oci://ghcr.io/aaydin-tr/charts`
- The chart and `examples/kubernetes` ship the same divisor config and manifests; change both.
  `TestHelmChartConfigMatchesTheKubernetesExample` (`pkg/config/config_strict_test.go`)
  guards the config
- `.github/workflows/benchmark.yml` runs the Release benchmark (ADR 0009), its own workflow so
  a benchmark failure never touches the release. Triggers: `workflow_run` of `goreleaser`
  completing successfully (ref = that run's `head_branch`, the tag; `--trigger release`: Plan
  skips a prerelease tag and the summary says so) and `workflow_dispatch` with a `ref` input
  (any tag or branch; `--trigger manual`, an rc runs). The tool and Contender definitions come
  from the workflow's own commit; the measured ref is a second checkout in `measured/` (full
  history plus `git fetch --force --tags`, for tag messages and the release tag check). A tag runs its
  published `ghcr.io/aaydin-tr/divisor:<tag>`; a branch is built into the release image shape,
  so no `setup-buildx-action` (the default `docker` driver must see that local image).
  The run job is read-only, one concurrency group per ref, 60-minute timeout. The tool appends the
  section, or the skip/failure reason, to `$GITHUB_STEP_SUMMARY` (`--summary`), closed by the
  publish verdict line; a failed row exits non-zero after everything is written;
  `benchmark/results` is always uploaded as the `release-benchmark-results` artifact
- Publishing (ADR 0009): Plan requests it when a release run's annotated tag message has the line
  `benchmark: publish` (`make tag ... BENCHMARK=publish`), or a manual run on a release tag with a
  GitHub release ticks the `publish` input (ticked on a branch: an error before anything runs).
  Report's verdict is requested and no failed row; the tool writes `publish=true|false` to
  `$GITHUB_OUTPUT` (`--publish-verdict`). Only then does the `publish` job run, the only job with
  `contents: write`: it splices `section.md` into the notes (`release-benchmark splice`, between
  the markers `.goreleaser.yaml`'s footer writes, else above GoReleaser's footer) with `gh release
  edit` and uploads `benchmark.json` with `--clobber`, so publishing again replaces both

PRs touching release files (`.goreleaser.yaml`, `Dockerfile`, `main.go`, `charts/`,
`.github/scripts/`, the release workflows) run the "Release dry-run" job
(`.github/workflows/release-dry-run.yml`): a goreleaser snapshot, the snapshot image's
`--version` against `dist/metadata.json`, and `.github/scripts/helm-chart-smoke-test.sh`
(helm lint, kubeconform `-strict` on the default render and on one with `resources` set, the default
image tag).

## Code style

Code explains itself: put the meaning in names and structure. A comment earns
its place only for a constraint the code cannot show (a non-obvious library
behavior, a spec decision, a pointer to an ADR) and stays to one or two lines.

Names are explanatory, written out in full: say what the thing is or does,
using the CONTEXT.md vocabulary, so a reader needs no comment and no jump to
the definition. `StartHealthChecker` not `Start`, `runHealthCheckLoop` not
`run`, `updateLiveness(backend, isAlive)` not `apply(b, ok)`,
`AliveBackends()` not `Alive()`, `aliveBackendCount` not `n`. Idiomatic
one-letter receivers and loop indices are the only short names.

## Git

Never run `git commit` — the user makes every commit themselves. This overrides
any skill or slash command that tells you to commit (e.g.
`/mattpocock-skills:implement`). Finish the task, leave the changes in the
working tree, and end by suggesting a short commit message: a subject line, plus
at most two body lines when the change genuinely needs them.

## Key Implementation Details

### Balancer Selection
All balancers are registered in `core/balancer.go`:
```go
var balancers = map[string]func(*config.Config) pool.Balancer{
    "round-robin":   round_robin.New,
    "w-round-robin": w_round_robin.New,
    // ...
}
```
A new balancer is one package implementing `Join`/`Leave`/`Pick`/`PickUntried` plus a map entry; it never touches liveness.

### Backend Health Checking
The Pool owns it: one Probe loop per process, stopped by closing a channel and drained on `Shutdown`. A Down Backend stays registered (and in `Stats()`) and Rejoins when a Probe succeeds, its pooled connections closed first (it may have restarted while Down).

### Consistent Hashing (IP-Hash)
Uses `pkg/consistent` package implementing consistent hashing ring for stable IP-to-backend mapping. `Pick` and `PickUntried` hash the Hash key (`hashKeyOf`): the first line of the header `ip_hash.header` names (`Header.Peek`, byte for byte) when the request carries it non-empty, else `ctx.RemoteIP()`: the Client IP, which `MakeClientIPTheRemoteAddress` has already put there behind a Trusted proxy (ADR 0016), so a client reaches the same Backend directly or through a proxy and the Balancer never reads `X-Forwarded-For`. `Pick` runs before `OnRequest`, so a Middleware never changes the Hash key; it is never logged or exported. `PickUntried` reads the header again, after `prepareClientRequest` and `OnRequest` rewrote the request, so a key divisor or a Middleware changed (`X-Forwarded-For`, `Host` under `host_header: backend`, a stripped API key) moves a Retry: accepted (PR #81 review), since keeping the key costs an allocation per request. Tests: `core/ip-hash/ip_hash_test.go` (`requestFrom` parses a raw request, so values are trimmed as on the wire) and `core/hash_key_test.go` through `NewBalancer`.

### HTTP/2 Support
When `server.http_version: http2`, divisor serves via `net/http` (its built-in HTTP/2 server, enabled through `http.Server.Protocols`) instead of fasthttp; `internal/proxy/nethttp_adapter.go` bridges each request into a synthetic `fasthttp.RequestCtx` (via `fasthttpadaptor.ConvertNetHTTPRequestToFastHTTPRequest`) so the balancer/proxy path stays shared. A Streamed response leaves that synthetic buffered write: `forwardStreamedBody` flushes the headers, then every write (`flushingWriter`), and any error ends in `panic(http.ErrAbortHandler)` so a cut stream never ends cleanly. A WebSocket handshake reaches this path as an HTTP/1.1 request over TLS (a browser that is not offered extended CONNECT, which Go's HTTP/2 server offers only under `GODEBUG=http2xconnect=1`, opens its WebSocket over HTTP/1.1): after the handler the adapter hijacks the connection through `http.ResponseController` (`takeOverHTTP1ClientConn`; Go clears its deadlines, and `Server.Shutdown` neither waits for nor closes it) and runs `carryBytes` on the connection's goroutine; a request received over HTTP/2 is never a handshake. TLS is mandatory on this path (no h2c). Backends always speak HTTP/1.1 over plain HTTP.

## Testing Notes

- Tests use the test doubles in `mocks/mocks.go`: `MockProxy` (counts the requests routed to it in `PrepareAttempt`, as `TotalRequestCount`/`Stat` report them; every Attempt it forwards succeeds), `MockBalancer`, `NewBackends(n)`, `RecordingBalancer` (records Join/Leave), `ProbeTable` (per-Backend Probe answers), `RequestFrom(ip)`
- `core/pool/pool_test.go` drives the Pool through `NewPool` + `ProbeAllBackends` with a `RecordingBalancer` (the real ip-hash Balancer where ring placement after a Reload is the point); each balancer package has a selection-only `*_test.go` that feeds `Join`/`Leave` and asserts `Pick`; `core/balancer_test.go` covers `NewBalancer`, `Serve` (forward vs 503) and `Pick` and `PickUntried` racing a Probe round for every balancer
- Config validation tested in `pkg/config/config_test.go`; the Reload classifier in `pkg/config/reload_test.go` (YAML tables through `PlanReload`), with Resolved entries in `reload_resolved_entries_test.go`
- Resolved entries are tested through `NewBalancer` with an injected Lookup (`lookupTable` in `core/resolved_entry_test.go`) and direct passes (`lookUpResolvedEntries(b)`): `resolved_entry_test.go` (boot), `lookup_loop_test.go`, `lookup_failure_test.go`, `reload_resolved_entries_test.go` (`heldProbes`, `applyReloadWhileServing`: requests served throughout a Reload) and `entry_names_test.go` (Access log `backend_entry`, the Pool's lines); `MockProxy.ResolvedEntryURL` is set for a Resolved entry's Backend. `internal/monitoring/entry_label_test.go` scrapes the `entry` label and `/stats` `entry` (`answeredLookup`), `internal/reload/reload_resolved_entries_test.go` the `Reload applied` addresses
- `internal/certificate/served_certificate_test.go` drives the `ServedCertificate` through real temp files
  (`testcert.Generate` makes a pair with a chosen expiry) and an observed zap logger, asserting the
  certificate `GetCertificate` returns and the log lines; the Certificate file check's step is called
  directly, its loop runs once at a short interval, and `testing/synctest` proves `Close` stops it; `internal/server/tls_test.go` swaps it under every TLS
  client of a listener stack (`everyTLSClientOfAListenerStack`) and checks `tls_min_version`; `main_test.go`
  checks the SIGHUP consumers run the Reload and the Certificate reload independently (a Reload held in
  `ApplyReload` delays neither the next SIGHUP's Certificate reload nor `stopReloading`'s close of the certificate);
  `testcert.WritePair` writes a new pair to given paths
- `internal/reload/reload_test.go` drives the Reloader against a temp config file with a recording Target and an observed zap logger; `watch_test.go` drives the config file watch through real file edits (in place, bursts, a ConfigMap `..data` swap — skipped where symlinks need privileges, e.g. Windows) with a short quiet period and a channel Target
- Proxy behavior tested in `internal/proxy/proxy_test.go` through `testProxy` (a `ProxyClient` served by a `ClientRequestHandler` as the only Backend, one Attempt per request: `serveClientRequest`, which calls `MakeClientIPTheRemoteAddress` first as the load balancer does; `answerNoAliveBackends` does the same for the 503); `core/serve_test.go` drives `core.NewBalancer` + the real proxy client with recording `httptest` Backends, and `core/retry_test.go` the Retry through it (refused Backends are closed listeners, `refusedAddress`; a slowly refused Backend is `slowlyRefusedAt`, a black-holed one `blackHolingAt` in `dial_bound_test.go`; every listener stack and `server.streaming` value via `onEveryListenerStackAndStreamingValue` from `dead_connections_test.go`); Streamed responses in `streaming_test.go` and `access_log_test.go`, each test run on every listener stack (`onEveryListenerStack`: fasthttp, net/http HTTP/2, net/http HTTP/1.1) against `httptest` Backends that emit delayed frames (or flood a client that stops reading), asserting what reaches the client and what the Backend sees
- The Client IP (ADR 0016) is tested at two seams. The walk: `pkg/trustedproxy/client_ip_test.go` (the table `TestClientIPIsReadFromATrustedProxysXForwardedFor` with `forwardedForLines(lines...)`, every accepted and malformed entry form, one spelling, no cap, no allocation). Through `core.NewBalancer` + the real proxy client on every listener stack and `server.streaming` value: `core/client_ip_test.go` (the test client connects from loopback, so `trustingTheLoopbackClient` makes it a Trusted proxy and `trustingThe10Network` or an empty list does not (`listsUnderWhichTheLoopbackClientIsNotATrustedProxy`), set by `withTrustedProxies`; `startDivisorTrusting` serves a config under a list behind a listener stack with the Access log observed; `newBalancerRecordingTheClientIP` serves one recording Backend that sees `$remote_addr` as `X-Client` and what a yaegi `OnRequest` read from `ctx.RemoteIP()`, and `startDivisorRecordingTheClientIP` puts it behind a listener stack; `getWithForwardedFor`, `getWithForwardedForOnAConnection` (reports httptrace `Reused`), `loggedClientIPs`, `newEventStreamBackend`, `requestFromATrustedProxy` (a synthetic ctx: Go's HTTP/2 client refuses a `Connection` request header), `newIPHashBalancer`, `backendsServingEachChainClient`): `client_ip`, `$remote_addr`, the chain the Backend receives, the 503 and the Streamed lines, no header but `X-Forwarded-For` naming the Client IP, ip-hash spreading chain clients as direct ones and Retrying at the ring's next owner, and `TestEachRequestOfAKeptAliveConnectionGetsTheClientIPOfItsOwnXForwardedFor`, the test that fails if fasthttp's remote address override outlives its request; `TestMaxConnsPerIPStillCountsTheTCPPeerBehindATrustedProxy` reads the over-the-limit 429 off a bare connection (fasthttp answers before reading a request, which net/http's client takes for an unsolicited response). `core/client_ip_entry_forms_test.go` sends the entry forms and spellings through the same seam. `core/trusted_proxy_access_log_test.go` covers `trusted_proxy` on every kind of line (`kindsOfAccessLogLine`, `fieldNamesOf`, `onlyAccessLogLine`, `forbiddingMiddleware`) and its cost (`allocationsTheAccessLogCostsARequest` with `lineDroppingCore`: an enabled Access log whose core takes no line, so zap's pooled encoder, unstable under `-race`, is never reached; `TestARequestFromATrustedProxyThatIsItselfTheClientIPAllocatesWhatOneFromAnyOtherPeerDoes` compares absolute counts, Access log on and off); `pkg/logger/access_test.go` pins the field's place, and `pkg/logger/access_docs_test.go` (`TestObservabilityGuideDocumentsEveryAccessLogField`) that `docs/observability.md` lists exactly the fields a full line has. `TestReadingTheClientIPAllocatesNothingUnlessTheTCPPeerIsATrustedProxy` (`internal/proxy/forwarding_test.go`) guards the default path
- `/metrics` is tested as requests in, scraped text out: `internal/monitoring/scraped_divisor_test.go`'s `startScrapedDivisor` runs `core.NewBalancer` + the real proxy client on a listener stack (`onEveryListenerStack`) with the Monitoring server, and tests assert parsed series (`requests_total_test.go`, `request_duration_test.go`, `backend_failures_total_test.go`, `prometheus_test.go`; `certificate_expiry_test.go` swaps the pair on the net/http HTTP/2 stack and checks the gauge is absent on plain fasthttp)
- `internal/server/graceful_shutdown_test.go` guards the Graceful shutdown guarantee through the real proxy path (`core.NewBalancer` + `proxy.NewProxyClient` in front of an `httptest` Backend that records the requests it served): keep-alive POST clients and a few shutdowns on every listener stack (fasthttp plain and over TLS; net/http with HTTP/1.1 and HTTP/2 clients), and no served request may go unanswered; the same for pipelining clients on the fasthttp stacks. Statistical, not deterministic: red on fasthttp v1.77.0 (before its idle-claim fix) on nearly every run
- WebSockets (ADR 0017) are tested at the started server, speaking a raw `101` and plain bytes over `net.Conn` (no
  WebSocket library in the main module): `internal/server/websocket_test.go`'s `startDivisorInFrontOf(t, stack,
  configure, backendAddresses...)` runs the real `Start` + `core.NewBalancer` + recorded real proxy clients
  (`proxyClientOf`) with Probes stubbed (`backendsAlive`) and the Application log observed at Debug; every case runs
  on `listenerStacksCarryingAHandshake` (fasthttp plain, fasthttp over TLS, net/http with an HTTP/1.1 client: a
  `tls.Dial` with no ALPN) through `onEveryListenerStackCarryingAHandshake`. The Backend is `startRawBackend`
  (`receiveRequest`, `switchEveryHandshake`, `switchingProtocolsToWebSocket`); the client `sendRequest`,
  `webSocketHandshake(extraHeaderLines...)`, `openWebSocket`, `requireCarriesBytesBothWays`, `resetByPeer`. Files:
  `websocket_test.go` (the switch, what the Backend receives, refusals, not-a-handshake, HTTP/2 never a handshake via
  a synthetic request, Retry, Pending, end causes, `max_conn`/`max_conn_duration`, Down and removed Backends, the
  servers' own shutdown, a hijack fasthttp drops: `startDivisorListeningOn` with
  `listenerWhoseConnectionsKeepTheirDeadlines`), `websocket_idle_timeout_test.go`, `websocket_middleware_test.go` (`handshakeMiddleware`, a
  yaegi Middleware configured per hook; `withHandshakeMiddleware`), `websocket_access_log_test.go`
  (`observeAccessLog`, `requireAccessLogLines`, filtered by `backend` since a WebSocket of an earlier subtest may end
  late), `websocket_drain_test.go` (the drain, the 503 after its mark, the mixed WebSocket + event stream + download
  shutdown, 40 handshakes interleaved with a drain); event streams at the drain in `internal/server/drain_test.go`
  (`startStreamsBackend`, `startStreamingDivisor`, `streamingDivisor.shutDown`) and `internal/proxy/drain_test.go`;
  `internal/proxy/websocket_drain_test.go` a WebSocket no stack took over. `/metrics`:
  `internal/monitoring/websockets_test.go` on the scraped divisor (Go's own client gets the switched connection as
  `res.Body`; `answerWebSocketHandshakes`). `pkg/logger/websocket_access_test.go` pins `bytes_in`'s place and
  absence elsewhere; `main_websocket_shutdown_test.go` and `main_graceful_shutdown_test.go` run `performGracefulShutdown`
  with only WebSockets, or only event streams, open. Config: `pkg/config/config_knobs_test.go` and `reload_test.go`
- The benchmark module (`benchmark/`, its own Go module) runs its unit tests with `-race` and its own golangci-lint step in the Test and Linter workflows. The "Benchmark smoke" PR check (`.github/workflows/benchmark-smoke.yml`, wired into `pr.yml` like the Release dry-run: a detect job runs it only when `benchmark/`, `.github/workflows/benchmark*.yml`, or the release image inputs it rebuilds — `Dockerfile`, `main.go`, `.goreleaser.yaml` — changed) builds the PR's divisor and runs `release-benchmark --smoke`: every Contender must be ready, answer only 2xx, spread evenly over the 4 Benchmark backends, forward `X-Forwarded-For` and keep its Backend connections alive (`benchmark/equivalentsetup`), else the job fails naming the Contender and the check
- `integration-test/` is a black-box Docker suite (dockertest): divisor and
  purpose-built echo backends run as containers (divisor from the suite's own
  Alpine `integration-test/divisor.Dockerfile`, since scenarios need
  `/bin/sh`; the root `Dockerfile` is the distroless release image goreleaser
  builds), driven over real HTTP/1.1,
  HTTP/2, and TLS (see `development/adr/0001-black-box-integration-suite.md` and
  `CONTEXT.md` for its vocabulary). Gated by `DIVISOR_INTEGRATION=1`; runs in
  CI via `.github/workflows/integration.yml`. Scenarios run with `t.Parallel()`,
  each on its own docker network — on a shared network a killed backend's
  freed IP could be claimed by another scenario's container while divisor's
  dialer still held the DNS-cached IP. Spec-red gating (see
  `development/adr/0002-spec-red-gating.md` and CONTEXT.md): a test asserting agreed
  1.0 spec behavior that has not shipped yet calls `specRed(t, ...)` and skips
  unless `DIVISOR_INTEGRATION_SPEC_RED=1`, so the blocking CI job stays green
  while an advisory job runs just the spec-red set. The set is currently
  empty — the advisory job is removed from the workflow and the `specRed`
  helper is dormant until the next spec-red test lands. CI pre-builds the
  suite images with buildx layer caching and sets `DIVISOR_IT_PREBUILT=1` so
  `TestMain` skips its own `docker build`; local runs build as before.
  (Shipped and green: startup-down backends rejoining, 502 (not 500) for
  unreachable backends, staying up with 503 when all backends are down,
  non-zero exit on missing/invalid config, bounded failure with 504 for
  hanging backends via `server.proxy_timeout`, 413 for oversized bodies via
  `server.max_request_body_size`, Reload via SIGHUP and via a ConfigMap
  update adding a Backend and rejecting a restart-only key, `/ready` flipping at once even while a Reload Probes an added Backend (`BackendSpec.HealthCheckPath` makes that Probe hang) —
  `reload_test.go`; `ScenarioSpec.ConfigMapVolume` boots divisor on
  kubelet's ConfigMap volume layout and `publishConfigMapUpdate` swaps
  `..data` the way kubelet does; response streaming on HTTP/1.1 and HTTP/2 —
  `streaming_test.go`, on `ScenarioSpec.Streaming` and the Echo backend's
  `/stream` SSE endpoint: frames arrive incrementally, knob off keeps the
  504, idle streams reaped, a client disconnect closes the Backend stream,
  the Access log line at stream end; response batching — `responsebatching*_test.go`
  runs each scenario on a one-CPU divisor (`ScenarioSpec.CPULimit: 1` adds `GOMAXPROCS=1`:
  Go rounds a quota under 2 up to 2) with batching on and off, under the loads in `load_test.go`;
  keep-alive and pipelining also run on two CPUs, and keep-alive on three, where it never batches;
  the Retry — `retry_test.go` kills one of three Echo backends under mixed GET and POST load
  on HTTP/1.1 and HTTP/2: until the Probe marks it Down only a request that took a dead pooled
  connection fails (a 502, GETs and POSTs together within `maxFailedRequestsAfterAKill`), and no request is served
  twice (the Echo backend's `/counters/all`); with `ScenarioSpec.DisableRetry` the killed
  Backend's third gets 502, and `TestUnreachableBackendGets502` kills every Backend;
  the Forwarding headers — `forwarding_test.go`, asserting the Echo backend's echoed `host`
  (the `Host` it received; `Scenario.Request` sends a `Host` entry of its headers as the request's
  Host): with TLS at the edge a public hostname arrives as `Host` and `X-Forwarded-Host` with
  `X-Forwarded-Proto: https`, a client's Forwarding headers replaced by divisor's two; behind a Trusted
  proxy (`ScenarioSpec.TrustTheScenarioNetwork` lists the Scenario network's subnets in
  `server.trusted_proxies`; published ports hand divisor a peer inside it, which the test checks
  first) the client's pass through and a missing `X-Forwarded-Proto` is divisor's `http`;
  `ScenarioSpec.HostHeader: backend` sends the Echo backend its own address as `Host`;
  the Client IP — `client_ip_test.go` (`TestIPHashBehindATrustedProxyBalancesByTheClientIP`): ip-hash over three
  Echo backends behind a Trusted proxy (`TrustTheScenarioNetwork`, the peer taken from
  `requireThePeerDivisorSeesInTheScenarioNetwork`); 24 clients, each named in its requests' `X-Forwarded-For`, spread
  over the Echo backends and each stays on one, the echoed chain is the client then the address divisor saw, the
  Access log line (`accessLogLinesOfEveryRequest`) has the client as `client_ip` and that address as `trusted_proxy`,
  and without a chain the two are equal;
  the Certificate reload — `certificate_reload_test.go` replaces the pair inside the container with
  a second one from the Scenario's CA (`certBundle.issueServerCertificate`) and sends SIGHUP: a fresh
  TLS client (no session to resume) is handed the new certificate and proxied, and
  `divisor_tls_certificate_expiry_timestamp_seconds` reports its expiry;
  the Resolved entry — `resolved_entry_test.go`: `ScenarioSpec.ResolvedEntryName` starts every Echo
  backend on Docker's default bridge (dockertest joins a network with no alias) and connects it to the
  Scenario network under that one network alias (`joinTheScenarioNetworkUnderTheName`, which records
  `Echo.ScenarioNetworkIP`), and renders `backends` as one `resolve: true` entry at it, with
  `ScenarioSpec.ResolveInterval` as `resolve_interval`; Docker's DNS answers the alias with every
  connected container's address. Under `host_header: backend`: every Echo backend serves, `/stats` lists
  them by address in ascending order, one started later (`addBackend`) joins with no Reload, one killed
  leaves `/stats` while a load whose answers carry `Connection: close` (no pooled connection to the
  killed one, so every request to it fails to connect and is Retried) gets only 200s, and the echoed
  `host` is the entry's name and port;
  WebSockets — `websocket_test.go`, with `github.com/coder/websocket` on both ends (the suite's module and the
  Echo backend's, nowhere else): the Echo backend's `/ws` switches a handshake to a WebSocket that echoes every
  message and answers Pings, its 101 carrying `X-Backend-Id`, and gives any other request the echo JSON.
  `Scenario.dialWebSocket`/`openWebSocket` return a `webSocketClient` (`servedBy` is the 101's `X-Backend-Id`;
  one goroutine reads every message into `received`, so Pings get their Pongs and `requireClosedWithin` sees the
  close); a wss client offers only `http/1.1`. Scenarios: messages echoed on plain HTTP/1.1, TLS on fasthttp and
  the HTTP/2 stack (`webSocketListenerStacks`); `ScenarioSpec.WebSocketIdleTimeout` closes a silent WebSocket
  while a pinging one outlives four timeouts; SIGTERM with a WebSocket and an event stream open ends both at once,
  exits 0 and writes both Access log lines; a killed one of three Echo backends closes its WebSockets, the others
  carry on, and every reconnecting handshake gets a 101 from a live one (no Probe runs, so round-robin keeps picking
  the killed one and the Retry is asserted through its `connect` failures); `ScenarioSpec.DisableWebSockets` gives
  the handshake the Echo backend's plain answer, without `Upgrade`; `divisor_open_websockets` follows the open
  WebSockets and a closed one's Access log line has the exact `bytes_in`/`bytes_out` of its frames (`CloseNow`
  sends no Close frame; `clientFrameOverhead`, `serverFrameOverhead`). Where divisor ends a WebSocket (idle
  timeout, SIGTERM) `requireAbnormalClosure` checks the client got no Close frame.)

## Agent skills

### Issue tracker

Issues live as local markdown files under `.scratch/<feature>/` in this repo. See `development/agents/issue-tracker.md`.

### Domain docs

Single-context: one `CONTEXT.md` at the repo root, ADRs in `development/adr/`. See `development/agents/domain.md`.

### Docs by audience

`docs/` (plus `README.md`, `examples/`) is for people who use divisor: it never links ADRs,
`CONTEXT.md`, test names or CI internals, and explains a term where it first uses it.
Development material lives in `development/` and `CONTRIBUTING.md`.
