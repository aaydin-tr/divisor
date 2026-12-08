# A Certificate reload is its own event, triggered by SIGHUP and a one-minute check

A **Certificate reload** (CONTEXT.md) re-reads the pair at `server.cert_file` / `server.key_file` and serves it to the TLS handshakes that follow; connections already open are untouched. It is not a **Reload**: a renewed certificate at the same path changes no config key, so `config.PlanReload` has nothing to compare. It lives in its own package (`internal/certificate`), outside the `Reloader`, with its own log lines, and the two never gate each other: on SIGHUP both run, a rejected Reload still swaps in a renewed certificate, and a pair that does not load still lets a Backend change through. To keep that true, a Reload judges the config text only: `PlanReload` no longer checks that the certificate files exist or load (boot still does), only the pure rules (both keys or neither, HTTP/2 needs TLS). A changed `cert_file` or `key_file` path stays restart-only (ADR 0006), so a Certificate reload always reads the paths divisor booted with.

Two triggers: SIGHUP, and divisor's own check once a minute (fixed, no knob). Each reads both files and compares their bytes with the last pair it read; a check that finds the same bytes does nothing. A changed pair is served if `tls.LoadX509KeyPair` accepts it, the rule boot uses: the key must match the certificate, expiry is not judged (a pair already expired is served, with a warning). A pair that does not load is not served: divisor keeps the running certificate and logs the error once for those bytes, not every minute. The next check tries again, which is what completes a renewal caught half-written (new certificate, old key). The same loader does the first load at boot, where a failure is fatal, and both stacks serve through `tls.Config.GetCertificate` (`ServeTLS(ln, "", "")`). Both triggers stop with the Reload triggers, right after `/ready` turns 503.

Every load logs the certificate's `NotAfter`, and `/metrics` exports it as `divisor_tls_certificate_expiry_timestamp_seconds` (the leaf's `NotAfter` as Unix time, absent without TLS). That gauge is the alert: a Certificate reload that keeps failing shows as an expiry that does not move.

## Considered Options

- **Make it part of a Reload** — rejected: a Reload is all-or-nothing over config keys, so a stale restart-only edit in the config file would silently block a renewal fired from certbot's deploy hook, the trap this feature removes. And a certificate caught mid-renewal would reject a Backend change.
- **SIGHUP only**, the nginx and HAProxy baseline (a reload re-reads; HAProxy can also swap a certificate over its Runtime API) — rejected as the only trigger: a SIGHUP that lands on a half-written pair leaves divisor on the old certificate with nothing to retry, Windows has no SIGHUP, and a container needs a sidecar to send one.
- **Watch the files with fsnotify**, as the config file is (Envoy's SDS watches the directory for moves, with a poll interval as its fallback) — rejected: certbot's `live/` directory is symlinks into `archive/`, a Secret volume swaps `..data`, and a single-file Docker bind mount raises no event (ADR 0006), so the watch would need the config watch's symlink logic and still miss cases. certbot renews with a third of the lifetime left, so a minute's delay costs nothing.
- **Compare modification time and size** — rejected: fragile through symlink swaps, and a renewed certificate can have the same size. Two small files a minute cost nothing to read, and the remembered bytes are also what keeps a failing pair from logging every minute.
- **Refuse a pair that has expired** — rejected: a second validity rule next to boot's, and it would leave divisor on a certificate that is probably expiring too. The files are what runs.
- **A failure metric (a counter, or a last-success timestamp)** — not done: the expiry gauge fires the same alert, and metric names are an API.
- **Wait for the `divisor_` prefix rename of the existing metrics** — rejected: a new metric with its final name is never renamed.

## Consequences

- A renewed certificate is served at most about a minute after the files are complete, with no signal; SIGHUP makes it immediate.
- `systemctl reload divisor` in certbot's `--deploy-hook` works as it does for nginx. A SIGHUP that finds the same bytes logs that it looked and found no change.
- A Reload is accepted while the certificate files are missing or mismatched; only the Certificate reload reports them.
- TLS session resumption can keep a returning client off the new certificate until its session expires; a full handshake always gets the current one.
- The gauge follows every divisor series' `divisor_` prefix (ADR 0014), so it never needs a rename.
