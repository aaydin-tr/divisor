# A request is retried on another Backend only after a Connection failure

When an **Attempt** ends in a **Connection failure** (CONTEXT.md: refused, reset during the dial, or dial timeout), divisor **Retries** the client request on another Alive Backend, whatever its method: no byte of the request has reached the failed Backend, so nothing can run twice. A request gets at most 2 Retries (3 Attempts), all inside the one `server.proxy_timeout` budget of ADR 0003. On by default; `server.disable_retry: true` (restart-only) turns it off. Nothing else is retried on another Backend, and a failed Attempt never changes liveness: only a Probe moves a Backend to Down.

Before this, a stopped Backend's share of requests got 502 until a Probe noticed it, on every crash, restart and deploy. This amends ADR 0003's "never retries the request on another Backend".

## The rules

- **The answer when Retries run out** is the last Attempt's, by ADR 0003's rule: 502 when every Attempt failed to connect or no untried Alive Backend is left (never 503: a Backend was tried), 504 only when the `proxy_timeout` budget expired.
- **Dead pooled connections.** A Backend that stops leaves divisor holding pooled connections fasthttp only finds dead when it uses one, and that failure is not a Connection failure: a POST gets 502 (fasthttp v1.78.0 retries only idempotent methods, on the same Backend), and a GET's 5 same-Backend attempts can each take another dead connection and run out before any dial. So an Attempt that ends with a closed or reset connection, or a failed dial, closes that Backend's idle connections (`HostClient.CloseIdleConnections`, which leaves connections in use alone). Later requests dial, fail as a Connection failure and are Retried. The requests already holding a dead connection still fail.
- **The next Backend** comes from a second `pool.Balancer` method that takes the tried Backends; `Pick(ctx)` and the success path are unchanged. round-robin, random and least-connection Pick as usual over the untried Alive Backends; w-round-robin takes the next slot of an untried Backend; ip-hash takes the ring's next untried owner, where that Client IP lands anyway once the failed Backend is Down; least-response-time compares two untried Backends and never claims a Trial request.
- **Once per client request:** `OnRequest` (after the first Backend is prepared, so it sees that Backend as `Host`, as before), `OnResponse` (after the last Attempt; it sees an error only when every Attempt failed), hop-by-hop headers, trailers, URI credentials, `X-Forwarded-For`, and the `custom_headers` values `$remote_addr`, `$time` and `$uuid`.
- **Per Attempt:** `Host`, rewritten for a Retry only while it still names the failed Backend, so a Middleware's own `Host` survives; and `$incremental`. (ADR 0013: this `Host` rule holds only under `server.host_header: backend`; by default `Host` is the client's, set once per client request.) Every Attempt counts in its own Backend's request count and consumes a Request sequence number there. A failed Attempt feeds that Backend's Score, a Trial request included.
- **Access log:** still one line per client request. `backend` and `request_sequence` are the last Attempt's, `failed_backends` lists the earlier failed Backend addresses (omitted when none), `duration` covers every Attempt. Metrics count a failure per Attempt at the failed Backend and a request once, under the last Attempt's Backend.

## Considered Options

- **Retry after the request was sent (idempotent methods)** — rejected: every Attempt shares one `proxy_timeout` budget, so a 504 can never be retried; what is left is a reset mid-request, which fasthttp already retries on the same Backend, and a Retry elsewhere risks running a PUT twice. Reopen only with the failure counters' numbers.
- **Retry when a reused connection fails before any response byte** — rejected for the same reason: a POST may have run. Closing the idle connections reaches most of the gain without that risk.
- **"No free connection" as retryable** — rejected: it is saturation, not failure. It arrives after `max_conn_timeout` (30s by default), and a Retry moves the overload to the next Backend.
- **Passive ejection (N failed Attempts mark a Backend Down)** — rejected: with the Retry it prevents no error, only the 3s a black-holed Backend costs per Attempt, and it makes request failures a second judge of liveness beside the Probe.
- **Opt-in** — rejected: the case is safe for every method, and the 502 window is the first thing an evaluator sees. nginx does it by default (`proxy_next_upstream error timeout`); Caddy and Traefik are opt-in, and Caddy states the same rule: "If the connection to the upstream failed, a retry is always allowed" (their documentation, read 2026-12-03).
- **A knob for the cap** — rejected: one more number to explain. 2 covers a rolling deploy with two Backends unreachable at once; a refused dial costs under a millisecond.
- **Excluding tried Backends by calling `Pick` again** — rejected: ip-hash returns the same Backend every time.
- **`OnRequest` per Attempt** — rejected: Middleware is about the client's request (auth, rate limits, rewrites), which happens once.

## Consequences

- A Backend that refuses connections costs clients nothing visible; a black-holed one costs the 3s dial timeout per Attempt, up to 9s, until a Probe marks it Down.
- A Middleware that reads `Host` in `OnRequest` sees the first picked Backend, which may not be the one that answers (under `server.host_header: backend`; ADR 0013).
- The failed Backend's request count and Request sequence number advance for a request it never saw, as they already do for a Short-circuit.
- With ip-hash, a Retry sends the client to another Backend for that one request before the Pool has marked its usual Backend Down.
- A Backend's request count (per Attempt) and the per-request metrics differ by the Retries.
