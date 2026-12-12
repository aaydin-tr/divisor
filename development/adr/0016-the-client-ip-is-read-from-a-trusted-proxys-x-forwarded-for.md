# The Client IP is read from a Trusted proxy's X-Forwarded-For

Behind a **Trusted proxy** (CONTEXT.md) the **Client IP** is no longer that proxy: it is the rightmost entry of the `X-Forwarded-For` chain the proxy sent that is not a Trusted proxy's address. From any other **TCP peer** the Client IP is that peer, whatever `X-Forwarded-For` it sent, so with `server.trusted_proxies` empty, the default, nothing changes. ip-hash, the Access log's `client_ip`, `$remote_addr` and a Middleware's `ctx.RemoteIP()` all read the Client IP.

Before this, every client behind a load balancer or CDN hashed by the proxy's few addresses, so ip-hash sent nearly all traffic to one or two Backends, and `client_ip` named the proxy on every line. ADR 0013 shipped the list and left this as "its own decision".

## The rules

- **The walk.** Divisor reads the chain from the right. An entry that is a Trusted proxy's address is passed over, and the first that is not is the Client IP. When every entry is a Trusted proxy's address, the Client IP is the leftmost. So the Client IP is always the last address the walk reached, and every address it passed was written by a proxy the list trusts.
- **An entry that is not an IP address** (`unknown`, a token, a hostname, an empty element between two commas) stops the walk. The Client IP is the last address before it: the entry to its right, or the TCP peer when it was the rightmost. Nothing is skipped.
- **Without a chain** the Client IP is the TCP peer.
- **Reading the chain.** Every `X-Forwarded-For` line, joined in arrival order as in the chain divisor forwards (an empty line is dropped), split on commas, each entry trimmed of spaces and tabs (RFC 9110's optional whitespace; any other character around an entry, Unicode whitespace included, leaves it not an address). An entry may be `1.2.3.4`, `1.2.3.4:5678`, `2001:db8::1`, `[2001:db8::1]` or `[2001:db8::1]:443`; the port and an IPv6 zone are dropped. There is no cap on the number of entries: the walk ends at the first entry that is not trusted. The chain is read as the request arrived, before hop-by-hop handling: a Trusted proxy that names `X-Forwarded-For` in its `Connection` header still has it read, while the Backend receives only the TCP peer.
- **One spelling per address**, the one a TCP peer's has: an IPv4-mapped address as IPv4, IPv6 lowercase and compressed. A client hashes to the same Backend whether it connects directly or through a proxy.
- **One list, no switch.** `server.trusted_proxies` decides whose Forwarding headers pass and whose `X-Forwarded-For` the Client IP is read from. Only `X-Forwarded-For` is read.
- **The TCP peer keeps three jobs.** It alone decides trust, it is what divisor appends to `X-Forwarded-For` (so the Backend receives `client, proxy`), and it is what `server.max_conns_per_ip` counts.
- **The Access log** gets `trusted_proxy`, the TCP peer, on a line whose TCP peer is a Trusted proxy. Every other line is unchanged. `client_ip` equal to `trusted_proxy` means the proxy sent no usable chain; nothing else reports that case, no log line and no metric.
- **Middleware.** `ctx.RemoteIP()` and `ctx.RemoteAddr()` return the Client IP (fasthttp's per-request `SetRemoteAddr`), without a meaningful port when it came from the chain. The TCP peer is the last `X-Forwarded-For` entry of the request `OnRequest` sees.

## Considered Options

Read on 2026-12-12 in each project's documentation and source: nginx `8da8aff` (1.31.12), Caddy `23ef0d1`, Envoy `eec038d` (1.41.0-dev), Traefik `6b49c6c`, HAProxy `2904727`. The rightmost walk is opt-in in the three that have it: nginx `real_ip_recursive on` ("replaced by the last non-trusted address sent in the request header field"), Caddy `trusted_proxies_strict`, Envoy `xff_trusted_cidrs`.

- **The leftmost entry** (Caddy's default: "the first value that is a valid IP address") — rejected: the client writes it.
- **The TCP peer when every entry is trusted** (Caddy's strict mode, and this feature's first shape) — rejected: with `10.0.0.0/8` listed, an internal service at `10.0.0.7` calling through the load balancer would hash by the load balancer again. nginx and Envoy take the leftmost ("the rightmost address in XFF that is not, or the leftmost address if all of them are").
- **Skipping an entry that is not an address** (Caddy) — rejected: in `1.2.3.4, unknown, 10.0.0.5` it takes `1.2.3.4`, which only the unnamed client supplied. Squid writes `unknown` (`forwarded_for off`).
- **Dropping the whole chain at such an entry** (Envoy) — not done: safe, but it discards hops a Trusted proxy vouched for. nginx stops as divisor does.
- **Rejecting an entry with a port** (Envoy) — rejected: Azure Application Gateway always writes one ("a comma-separated list of IP:port"), and AWS ALB does with `routing.http.xff_client_port.enabled`.
- **A hop count** (Envoy `xff_num_trusted_hops`, Traefik `depth`) — rejected: a second way to say the same thing, and it breaks silently when a hop is added.
- **A second list, or a switch** — rejected: two lists can disagree, and ADR 0013 declined a switch for the two headers. Caddy uses one list for both; Traefik's entry point derives no client address at all.
- **Reading `Forwarded: for=`, `CF-Connecting-IP` or `True-Client-IP`** — not done: ADR 0013 cut `Forwarded`, CDNs send `X-Forwarded-For` too, and a choice of header is a second knob.
- **A `private_ranges` shorthand** (Caddy) — rejected: ADR 0013 declined to trust private ranges by default, and here each address in them also picks its Client IP. Envoy stopped skipping them in 1.33 ("explicitly add them to the `xff_trusted_cidrs` list").
- **Appending the Client IP to `X-Forwarded-For`** (nginx's `$proxy_add_x_forwarded_for` under realip, HAProxy after `set-src`) — rejected: the proxy's address vanishes from the chain, and a Backend walking it the same way loses a hop. Caddy, Traefik and Envoy append the TCP peer.
- **Replacing the chain of a peer that is not trusted** (Caddy, Traefik) — not done: the walk never reaches a forged entry, and appending was settled for 1.0.
- **Leaving `ctx.RemoteIP()` as the TCP peer, with or without a `ClientIP()` on the Middleware context** — rejected: an allow-list or rate-limit Middleware written against `ctx.RemoteIP()` would keep seeing the proxy, and "remote address" would mean two things across `$remote_addr`, the Access log and Middleware.

## Consequences

- A list that is too wide lets a client choose its `client_ip` and its ip-hash Backend, as it already lets it set the Forwarding headers. So does any address inside a listed range that connects to divisor directly.
- Every listed proxy has to append the address it saw. One that passes a chain through untouched hands the Client IP to the client: AWS ALB's `preserve` mode sends `X-Forwarded-For` "without any change". Divisor cannot detect it.
- The list has to name every address the proxies write into the chain, not only the ones they connect from. Google Cloud's external Application Load Balancer appends `CLIENT_IP,LOAD_BALANCER_IP`; until the second is listed, it is the Client IP of every request.
- Behind a proxy `server.max_conns_per_ip` limits the proxy, not its clients.
- A load balancer that passes TCP through sends no header, so its address stays the Client IP.
- A Middleware that needs the TCP peer reads the last `X-Forwarded-For` entry; `ctx.RemoteAddr()` no longer gives it behind a Trusted proxy.
