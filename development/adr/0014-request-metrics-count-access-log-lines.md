# Request metrics count Access log lines, and are read at scrape time

`/metrics` gains three request series, and one rule decides what each counts: **`divisor_requests_total` counts one per Access log line**, with that line's `status` as `code` and its `backend` as `address` and `index`. `divisor_request_duration_seconds` observes the same requests, and `divisor_backend_failures_total` counts failed **Attempts**. Nothing calls Prometheus while a request is served: a collector reads atomic counters when `/metrics` is scraped. (Amended 2026-12-09, ADR 0015: every series labeled `address` and `index` below also carries `entry`, the Backend entry's `url`, which is what to group by when a Resolved entry's addresses change with every rollout. Amended 2026-12-13, ADR 0017: a WebSocket's `101` is counted and observed when it arrives, while its Access log line is written when the WebSocket ends; `divisor_open_websockets{address, entry, index}` gauges each Backend's open WebSockets.)

Before this, `/metrics` had gauges only: no status code anywhere, and a lifetime average for latency. It could not answer "is divisor returning errors right now?". The existing series are renamed in the same release, because metric names are an API and one break is cheaper than two.

## The rules

- **`divisor_requests_total{address, index, code}`** (counter). `code` is the exact status the client got: after `OnResponse`, and after divisor's own 502 or 504. A Short-circuit or a Middleware 500 counts under the picked Backend, as the Access log names it. With a Retry (ADR 0011), the request counts once, under the last Attempt's Backend. A status outside 100–599, which only a Middleware can set, counts as `code="other"`.
- **No Backend.** The 503 for no Alive Backend counts with `address` and `index` empty. A Backend's own 503 carries its labels, so `{code="503", address=""}` is exactly "no Alive Backend" and needs no counter of its own. The answers fasthttp's `ErrorHandler` makes (413, 431, 408, 400) are not counted: they get no Access log line, and on the HTTP/2 stack net/http answers such requests itself, where divisor cannot count them.
- **`divisor_request_duration_seconds{address, index}`** (histogram). One observation for every request `divisor_requests_total` counts with a Backend, so its `_count` equals that Backend's request count: failures and Short-circuits are in. It runs from the handler's start until divisor has the response in hand, covering `OnRequest` and every Attempt: the Access log's `duration`, except for a Streamed response, where it ends at the response headers. Fixed bounds, in seconds: 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60.
- **`divisor_backend_failures_total{address, index, reason}`** (counter). One per Attempt that produced no response, at the Backend it failed on, whatever the client got in the end (a Retry or an `OnResponse` Short-circuit may have turned it into a 200). `reason` is one of:
  - `connect`: a Connection failure (CONTEXT.md), the Retry's condition;
  - `timeout`: the `proxy_timeout` budget expired, so exactly the 504s divisor made, even when it expired during a dial;
  - `no_free_connection`: the Backend's `max_conn` stayed full for `max_conn_timeout` (`fasthttp.ErrNoFreeConns`);
  - `other`: everything else, such as a reset on an open connection or a malformed response.
- **A Streamed response** counts when its headers arrive, not when its stream ends: the one place a count and its Access log line differ in time. A stream cut after its headers is not a failed Attempt and is not counted as one.
- **From 0 at start:** every Backend's four `reason` series and histogram, and the no-Backend 503 series. Other `code` values appear when first seen. A Backend a Reload removes takes its series with it.
- **The series that stay:** `divisor_backend_alive`, `divisor_backend_connections`, and `divisor_client_connections`, which is absent with `server.http_version: http2` (not measured there) instead of 0.
- **The series that go:** `backend_total_request_count` and `backend_average_response_time` (both stay in `/stats`), divisor's own process and goroutine gauges (client_golang's `process_*` and `go_*` cover them), and the host-wide `total_cpu_percent` and `total_memory_percent`, which have no replacement here.
- **Collection.** The 5s poller goes. One collector on the default registry reads the Pool's stats and each Backend's counters at scrape time. gopsutil serves `/stats` and the dashboard only. Graceful shutdown keeps stopping the Monitoring server before the Pool, so no scrape reads a closed Pool.

## Considered Options

- **`code_class` (`2xx`, `5xx`)** — rejected: ADR 0003 separates 502, 503 and 504, and a class merges them again. A Backend answers with a handful of codes, so the exact code costs few series.
- **The Backend's status as `code`** — rejected: an error rate is about what clients got. The failures counter says which errors divisor made.
- **A separate counter for answers with no Backend** — rejected: the whole error rate would need two metrics in every query.
- **Counting `ErrorHandler`'s answers** — rejected: only the HTTP/1.1 stack could, so the number would mean different things per stack.
- **The histogram per Attempt (the Backend's answer time, as the Score)** — rejected: a latency objective is about what the client waited, and a Retry's dial timeout is part of that. The cost: a Retried request's wait is recorded under the Backend that answered, not the one that caused it.
- **A `code` label on the histogram, or leaving failed requests out** — rejected: the first multiplies every bucket by every code; the second hides the 504s from the high percentiles. The cost: fast 502s lower the low percentiles during an outage, so latency is read next to the error rate.
- **Configurable buckets** — rejected: one more knob, and changing the bounds later breaks no query.
- **Fine failure reasons (refused, reset)** — rejected: they need matching on error text. Each of the four is a sentinel error or a term CONTEXT.md already defines.
- **`no_free_connection` inside `other`** — rejected: it is saturation with its own remedy (raise `max_conn`), and splitting it out later would move counts under existing alerts.
- **A `stream` reason for a stream cut mid-body** — not done now: it can be added with the stream work without changing any existing count.
- **`WithLabelValues` per request** — rejected: a hash and a lock on the path the Release benchmark measures.
- **Keeping the poller** — rejected: scrape-time reads are current, and one goroutine and its shutdown step go.
- **Exporting both old and new names for a release** — rejected: divisor has no compatibility periods; it changes 1.0 behavior in one step, with the docs stating it.
- **A Pending requests gauge, an open-streams gauge, a `pool` label** — not done now: a series or label added later is not a rename.

## Consequences

- One breaking rename of `/metrics`, with an old-to-new table in the docs and the release notes. Dashboards on host-wide CPU and memory need node_exporter.
- `divisor_requests_total` and `divisor_backend_failures_total` do not add up: one is per client request and about the answer, the other per Attempt and about the Backend.
- `/stats` keeps a per-Attempt request count (it is the Request sequence number), which differs from `divisor_requests_total` by the Retries and is no longer on `/metrics`.
- A malformed-request flood is invisible on `/metrics`.
- `/metrics` is current, no longer up to 5s old.
- Each Backend costs 20 histogram series, 4 failure series, and one request series per status code it has answered with.
