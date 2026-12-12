# A Resolved entry yields one Backend per resolved address

A Backend entry with `resolve: true` is a **Resolved entry** (CONTEXT.md): divisor looks its hostname up in DNS, and every address in the answer is a Backend on the entry's port, with its own Probe, liveness, connection pool, stats row and metric series. Before this, a hostname with several records was one Backend: fasthttp's dialer spread that Backend's connections over the addresses, with one Probe and one liveness for all of them. A Deployment behind a headless Service could not be balanced per pod, so the docs required a StatefulSet with one entry per pod, and autoscaling could not work.

Divisor finds the addresses through DNS and never calls the Kubernetes API. DNS needs no client library and no cluster permissions, and it works for Docker Compose and Consul too. Its cost is speed: a stopped pod stays in the answer for some seconds. Probes and the Retry (ADR 0011) cover that gap.

## The rules

- **Opt-in per entry.** `resolve: true` next to `url`; on a `url` whose host is an IP address it is a startup error naming the entry's index. Every key of the entry (`weight`, the connection keys, the Probe settings) applies to each Backend it yields.
- **One address family.** A Resolved entry takes the name's IPv4 addresses, and its IPv6 addresses only when it has no IPv4 one. The two families are looked up separately, so a failed IPv4 query is a failed Lookup, never a silent switch to IPv6.
- **The Lookup has its own timer.** Every `resolve_interval` (top-level, default 5s, reloadable; a Reload that changes it restarts the timer), each Lookup bounded by 5s (a constant), one entry's Lookups never overlapping. The DNS query runs outside every lock, never inside a Probe round. Only applying a changed answer takes the Pool's lock.
- **A Lookup that fails keeps the entry's Backends**, however long it keeps failing: every address is Probed, so a stale one goes Down. **A Lookup that finds no address** (the name does not exist, or has no records: Go reports both as one error) keeps them too, until an unbroken run of such answers has lasted 30s (a constant). Then the entry has no Backends.
- **An address the latest answer no longer holds is removed at once**, as a Reload removes a Backend: requests on it finish. One that comes back later is a new Backend, with a new Index, fresh stats and an unmeasured Score. One address listed twice in an answer is one Backend; the same address from two entries is two.
- **Boot.** The first Lookup of every Resolved entry runs concurrently before the first Probe round. An entry whose Lookup fails starts with no Backends (zero Alive Backends is a served state), logs a warning, and the timer keeps trying.
- **Reload** (amends ADR 0006). An unchanged Resolved entry keeps its Backends and its last answer, wherever it moved; the Reload does no Lookup for it. A changed one (any key, `resolve` included) is a new entry: its first Lookup runs inside the Reload, its Backends are Probed and Join, and only then do the old entry's Backends Leave. A Lookup that fails or finds no address there does not reject the Reload: the entry starts empty, unless it replaces a Resolved entry with the same `url`, whose addresses it then starts with (new Backends under the new settings; a run of "no address" goes on from the replaced entry's), so editing an entry during a DNS problem does not empty it.
- **Order, Index and Address occurrence** (amends ADR 0008). The Backend list is the entries in config order, a Resolved entry's Backends by ascending IP address. `/stats` lists it; at boot the Backends are numbered `0..n-1` in it, and one that a Lookup or a Reload adds later gets a never-used Index. Address occurrence counts the earlier Backends in that list sharing an address. The list is a function of the config and the answers, so divisor instances holding the same answers still agree under ip-hash.
- **`Host`.** To a Backend of a Resolved entry, the `Host` under `server.host_header: backend`, and in every Probe, is the entry's `host:port`, not the resolved address.
- **Names** (amends ADR 0014). Every per-Backend `/metrics` series gains the label `entry`: the entry's normalized `url`, equal to `address` for an entry that is not resolved, empty on the no-Alive-Backend 503 series. Every `/stats` row gains `entry`. The Access log keeps `backend` and `failed_backends` as Backend addresses and adds `backend_entry` only for a Backend of a Resolved entry, so every other line is unchanged.
- **Where it lives.** The Pool stays a flat list of Backends with one way to change it (`ReplaceBackends`). `core` owns the entries and the Backends each yielded, and applies a Lookup's answer and a Reload one at a time. The Lookup loop stops with the Reloader as graceful shutdown begins, before the Probe loop, waiting for a Lookup in flight.

## Considered Options

- **Watching the Kubernetes API (EndpointSlices)** — rejected for now: faster than DNS, but it needs a Kubernetes client and cluster permissions, and helps nowhere else.
- **Resolving every hostname by default** — rejected: `localhost:8080` would become two Backends (`127.0.0.1` and `::1`), one of them usually Down.
- **A URL scheme (`dns://app:8080`) or a key replacing `url`** — rejected: a boolean beside `url` keeps one way to write an address, and turning it on changes nothing else in the entry.
- **Every A and AAAA record** — rejected: on a dual-stack headless Service each pod publishes both, so every pod would be two Backends, and nothing pairs a pod's IPv4 address with its IPv6 one.
- **One lookup for both families** — rejected: when the A query times out and the AAAA one succeeds, Go returns the IPv6 addresses with no error.
- **A Lookup in every Probe round** — rejected: a lookup can hang for seconds, and a Probe round holds the Pool's lock.
- **A fixed Lookup interval** — rejected: it bounds how fast a scale-up is seen, and the right value differs outside Kubernetes.
- **Keeping the last set for ever when no address is found** — rejected: after a Service is scaled to zero, Kubernetes can give a stale pod IP to another app's pod, and if that pod answers the Probe divisor routes to the wrong app. The Down rows and their series would also never go.
- **Emptying the entry on the first answer with no address** — rejected: when every pod fails readiness for a moment, one such answer would take the Pool to zero while the pods still serve.
- **A hold before a single vanished address is removed** — rejected: more state for a DNS service that answers with a rotating subset of its records, which Kubernetes and Compose do not do.
- **Remembering a departed address, to restore its Index and stats** — rejected: state with no clear expiry, and a pod IP that returns may be another pod.
- **The resolved address as `Host`** — rejected: turning `resolve` on would change what the Backend receives, and an IP address is useless to a Backend that routes by virtual host.
- **Metric series per entry only** — rejected: seeing each pod is the point. `entry` is there to group by.
- **A weight per entry, split over its Backends** — rejected: it needs a second level of balancing, which is another feature.
- **Entries inside the Pool** — rejected: the Pool would hold two notions of what it lists, and `core` already builds Backends from the config.
- **SRV records** — not done now: A and AAAA with the entry's port cover Kubernetes and Compose. SRV is for dynamic ports; it waits for a request.

## Consequences

- Divisor instances run their Lookups at different moments, so for a few seconds after an answer changes they hold different Backend sets, and ip-hash places some Client IPs differently. Their separate Probe rounds already do the same when a Backend goes Down.
- Pod addresses change on every rollout, so per-Backend series are short-lived: each Backend costs at least 24 (ADR 0014), started when it appears and dropped when it goes.
- Under w-round-robin an entry's share grows with the number of addresses it resolves to. Weights between two Resolved entries are per Backend, not per entry.
- One address missing from an answer is removed at once, while an answer with no address at all is held for 30s: one unready pod of three goes immediately, three of three stay for half a minute.
- While Lookups fail for a long time, a stale address stays, guarded only by its Probe.
- A Lookup that adds an address Probes it under the Pool's lock, as a Reload does, so the next Probe round can wait up to one Probe timeout. A Reload that adds a Resolved entry can take 5s longer.
- A DNS service that returns a different subset of its records in each answer makes Backends come and go on every Lookup. It is not supported.
- On Kubernetes the Service must be headless: an ordinary Service resolves to its one cluster IP, so one Backend.
- `server.dns_cache_duration` does nothing for a Resolved entry, whose Backends are addresses.
