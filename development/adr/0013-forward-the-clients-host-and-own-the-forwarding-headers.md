# Divisor forwards the client's Host and owns the Forwarding headers

A Backend receives the `Host` the client sent, not the Backend address 1.0 wrote there. `server.host_header: backend` (restart-only; the default is `client`) brings the rewrite back for a Backend that routes by its own name. A request without a `Host` (HTTP/1.0) still goes out with the Backend address.

Divisor also owns the **Forwarding headers** (CONTEXT.md). On every request it sets `X-Forwarded-Proto` (`https` when divisor was started with a certificate, else `http`: a startup constant) and `X-Forwarded-Host` (the client's `Host`, under either `host_header` value; not set when the client sent none), replacing whatever the client sent, and it deletes every other Forwarding header a client sent: any `X-Forwarded-*` but `X-Forwarded-For`, plus `Forwarded`, `Front-End-Https` and `X-Url-Scheme`, also spelled with underscores (`X_Forwarded_Proto`). (Amended 2026-12-07, reviews of #75: Rack reads `X-Forwarded-Ssl: on` ahead of `X-Forwarded-Proto`, ungated; Spring and Werkzeug read `X-Forwarded-Prefix`; a CGI-style Backend reads an underscore spelling as the same header. Naming headers one at a time kept leaving one of the class open, so the set is every `X-Forwarded-*` header; an underscore spelling of `X-Forwarded-For` goes too, since it could stand in for divisor's chain.) It does none of that to what a **Trusted proxy** sent: when the TCP peer is in `server.trusted_proxies`, its Forwarding headers pass through byte for byte, and divisor sets its own `X-Forwarded-Proto` or `X-Forwarded-Host` only where the peer sent none, each header on its own. The list is empty by default.

Before this, a Backend behind divisor's TLS could not tell the request was HTTPS (force-HTTPS apps answered with a redirect loop), saw the wrong hostname (virtual hosts, absolute URLs, host allow-lists), and believed any `X-Forwarded-Host` a client cared to send.

## The rules

- **`server.trusted_proxies`** is a list of CIDRs and bare addresses, IPv4 and IPv6, restart-only. An entry that does not parse is a startup error naming its index. Only the TCP peer is matched, and an IPv4-mapped IPv6 peer (`::ffff:10.0.0.5`) matches an IPv4 entry.
- **`custom_headers` stay last and win**, as documented: an operator who maps one of these names there overrides divisor.
- **Middleware.** Under `host_header: client`, `OnRequest` sees the client's `Host` and the `Host` it sets is what the Backend receives; the Backend address is no longer in the request. `Host` is then set once per client request, so ADR 0011's per-Attempt `Host` rewrite applies only under `host_header: backend`.
- **Probes** are divisor's own requests and keep the Backend address as `Host`, under both values. (Amended 2026-12-10, ADR 0015: a Backend of a Resolved entry is dialed at its resolved address but sent the entry's `host:port` as `Host`, in Probes and under `host_header: backend`.)
- **No switch turns the two headers off**, and `X-Forwarded-Host` is set under `host_header: backend` too, where it is the Backend's only way to learn the hostname.

## Considered Options

- **Keep the rewrite as the default and add `X-Forwarded-Host`** — rejected: every framework has to be told to trust that header (Django `USE_X_FORWARDED_HOST`, Express `trust proxy`), where a forwarded `Host` needs nothing. The rewrite suits only a Backend that routes by its own name, rare for plaintext Backends on a private network. Caddy and Traefik forward `Host` by default ("By default, Caddy passes through incoming headers—including `Host`—to the backend without modifications"; "By default, `passHostHeader` is true": their documentation, read 2026-12-03).
- **Set the headers always, with no trust list** — rejected: behind a load balancer that terminates TLS divisor's listener is plain HTTP, so it would write `http` over the load balancer's correct `https` with no way out.
- **Trust private address ranges by default** — rejected: every client inside the network could then spoof the scheme and hostname. The price is the upgrade break below. Caddy takes the same line: "by default, the proxy will ignore their values from incoming requests, to prevent spoofing".
- **Leave `X-Forwarded-Port` and `Forwarded` alone** — rejected: a Backend told to trust its proxy may read them, so replacing two headers and passing two would leave the spoofing half open. Divisor does not set them either: the forwarded `Host` carries the port, and a `Forwarded` beside `X-Forwarded-*` gives a Backend two sources that can disagree.
- **A per-Backend `host_header`** — not done: no use case yet for Backends that differ. An enum, not a `disable_*` boolean, so a later value (a resolved entry's hostname) has a place.
- **A reloadable `trusted_proxies`** — not done: ranges change rarely, a new key is restart-only by default (ADR 0006), and making it reloadable later breaks nobody.

## Consequences

- Upgrading from 1.0 behind a TLS-terminating load balancer breaks until `trusted_proxies` names it: its `X-Forwarded-Proto: https` passed through before and is now replaced by `http`. The release notes and docs/configuration.md say so first.
- A Backend that matched on `Host: <its own address>` needs `host_header: backend`.
- A Middleware that read the picked Backend from `Host` no longer can; the contract offers no other source yet.
- An app with a host allow-list accepts proxied requests but still rejects the Probe, unless its health path is exempt.
- A list that is too wide (`0.0.0.0/0`) hands the Forwarding headers back to every client.
- The Client IP is still the TCP peer: setting `trusted_proxies` does not change it until the Client IP learns to read `X-Forwarded-For` from a Trusted proxy, which is its own decision. (Amended 2026-12-12, ADR 0016: it now does, by the same list.)
