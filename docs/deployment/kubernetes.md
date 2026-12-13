# Running divisor on Kubernetes

Divisor runs on Kubernetes as a plain Deployment that reads a config file
from a ConfigMap and resolves its Backends through DNS; it never calls the
Kubernetes API. Install it with the Helm chart or with the example manifests;
both deploy the same thing with the same divisor config.

## How divisor fits in

A Kubernetes Service balances across its pods itself, so pointing divisor at
an ordinary Service gives it a single Backend, and Kubernetes, not divisor,
picks the pod. To let divisor choose among pods (least-connection, ip-hash,
least-response-time, ...), each pod must be a Backend of its own. The usual
way is a Deployment behind a **headless Service**, one with
`clusterIP: None`, whose DNS name answers with the address of every ready pod,
and one Backend entry with `resolve: true` for that name. That is the default
config:

```yaml
backends:
  - url: app:8080
    resolve: true
```

The Service must be headless. An ordinary Service's name answers with its one
cluster IP, so divisor would see one Backend. A headless Service `app` for a
Deployment whose pods carry the label `app: app`:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: app
spec:
  clusterIP: None
  selector:
    app: app
  ports:
    - port: 8080
```

Divisor looks `app` up in DNS every `resolve_interval` (5s by default) and
makes every address in the answer a Backend: each pod is health-checked on its
own, has its own row in `/stats` and its own metric series, and the Balancer
picks among pods. Scaling the Deployment needs no config change and no
Reload. Every rule is in
[Configuration](../configuration.md#backends-from-dns).

- **Only ready pods are in the answer.** A pod that fails its readiness probe
  leaves DNS, and divisor removes its Backend at its next lookup; once the pod
  is ready again it comes back as a new Backend. Between lookups, divisor's
  own health checks decide which pods get traffic.
- **Scaling to zero.** With no pod ready, the answer has no address. Divisor
  keeps the Backends for 30 seconds, so a moment when every pod fails
  readiness does not turn into `503`s; after that the entry has no Backends,
  and divisor answers `503` (when it has no other Backend) until a pod is
  ready and the next lookup adds it.
- **When cluster DNS fails** (no answer, or an error), divisor keeps the
  Backends it has, logs `Lookup failed, divisor keeps the entry's Backends`,
  and its health checks decide which pods get traffic.
- **Several divisor replicas under `ip-hash`.** Each replica looks the name up
  on its own schedule, so for a few seconds after the answer changes the
  replicas hold different pods, and a Client IP may reach a different pod
  depending on which replica serves it. Once they hold the same answer and see
  the same pods Alive, they route each Client IP alike again.
- **Pods in another namespace**: the short name resolves within divisor's own
  namespace; use `app.<namespace>.svc.cluster.local:8080` for another.

Divisor can start before its Backends. A `resolve: true` entry whose name has
no ready pod yet starts with no Backends, and the first lookup that finds one
fills it; a Backend that does not answer yet is Down. Divisor answers `503`
while nothing is Alive, and each Backend Rejoins as soon as a Probe succeeds.
Rollout order does not matter.

### Listing StatefulSet pods instead

A StatefulSet behind a headless Service gives each pod a stable DNS name:
StatefulSet `app` with headless Service `app` names its pods `app-0.app`,
`app-1.app` and `app-2.app`. Listing each name as a Backend keeps working:

```yaml
backends:
  - url: app-0.app:8080
  - url: app-1.app:8080
  - url: app-2.app:8080
```

The list does not follow the StatefulSet's scale: edit it, a
[Reload](#reload-by-editing-the-configmap), when you add or remove pods. Set
a short `server.dns_cache_duration` for such names (see
[DNS cache for listed pods](#dns-cache-for-listed-pods)). In another namespace
use `app-0.app.<namespace>.svc.cluster.local:8080`.

## Install with Helm

Every release publishes a chart to GHCR, versioned with the release and
defaulting to that release's image:

```bash
helm install divisor oci://ghcr.io/aaydin-tr/charts/divisor --version 1.2.0 -f values.yaml
```

The chart deploys a Deployment, a ConfigMap holding the divisor config, and a
Service on port `80` in front of divisor's `port`. Its values
([`charts/divisor/values.yaml`](../../charts/divisor/values.yaml)):

| Value | Default | Meaning |
| --- | --- | --- |
| `replicaCount` | `2` | divisor pods |
| `image.repository` | `ghcr.io/aaydin-tr/divisor` | image to run |
| `image.tag` | the chart's own release, e.g. `v1.2.0` | image tag |
| `terminationGracePeriodSeconds` | `40` | see [Rolling updates and shutdown](#rolling-updates-and-shutdown) |
| `resources` | none | the container's CPU and memory requests and limits, see [CPU and memory](#cpu-and-memory) |
| `config` | the config shown in [`examples/kubernetes/configmap.yaml`](../../examples/kubernetes/configmap.yaml) | the divisor config, written out as `config.yaml` |

A minimal `values.yaml` only replaces the Backend list, here with the
headless Service `api` of your app:

```yaml
config:
  backends:
    - url: api:8080
      resolve: true
```

Helm merges your `config` into the default one key by key, so
`server.dns_cache_duration`, `monitoring.host` and the ports stay as they are
unless you set them. Lists are not merged: your `backends` replaces the default
list whole. The chart reads `config.port` and `config.monitoring.port` for the
container ports, and its probes need `config.monitoring.host: 0.0.0.0`, so keep
that one. Every config key is in [Configuration](../configuration.md).

Resources are named after the release: a release whose name contains `divisor`
gets that name (`divisor`, `divisor-config` for the command above), any other
release `<release>-divisor` (`<release>-divisor-config`). The `kubectl`
commands on this page use `deployment/divisor` and `divisor-config`, the names
from the command above and from the example manifests; substitute yours if you
named the release differently. The chart has
no Ingress, HorizontalPodAutoscaler or PodDisruptionBudget; add your own around
it if you need them.

`helm upgrade` with new `config` values updates the ConfigMap only, so the pods
keep running and pick it up as a Reload (see
[Reload by editing the ConfigMap](#reload-by-editing-the-configmap)). A change
outside the reloadable keys needs a restart afterwards:

```bash
kubectl rollout restart deployment/divisor
```

## Install with plain manifests

[`examples/kubernetes/`](../../examples/kubernetes/) holds the same deployment
as three manifests:

- [`configmap.yaml`](../../examples/kubernetes/configmap.yaml): ConfigMap
  `divisor-config` with the divisor config under the key `config.yaml`. Its
  one Backend entry is `app:8080` with `resolve: true`, for your app's
  headless Service `app`; it binds the Monitoring server on `0.0.0.0` for the
  kubelet's probes, and sets `server.dns_cache_duration: 5s` for pods you
  list by name instead.
- [`deployment.yaml`](../../examples/kubernetes/deployment.yaml): two divisor
  replicas running as the image's nonroot user with a read-only root
  filesystem and no service account token, the ConfigMap mounted as the
  directory `/etc/divisor`, the probes, and the shutdown settings below.
- [`service.yaml`](../../examples/kubernetes/service.yaml): Service `divisor`,
  port `80` to the container's `http` port (`8080`).

The manifests deploy divisor only: your app and its headless Service are
yours. The Deployment runs `ghcr.io/aaydin-tr/divisor:latest`; pin a release
tag in production, `v1.2.0` or later (`resolve` needs 1.2.0). Edit the
Backend entry in `configmap.yaml` to name your Service, then:

```bash
kubectl apply -f examples/kubernetes/
```

Clients inside the cluster reach divisor at `http://divisor` (or
`divisor.<namespace>.svc.cluster.local`); expose it outside the cluster with an
Ingress or a `LoadBalancer` Service of your own (see
[Behind an Ingress or a load balancer](#behind-an-ingress-or-a-load-balancer)).

## Behind an Ingress or a load balancer

An Ingress controller, or a cloud load balancer that terminates TLS, is a
proxy in front of divisor: the client's connection ends there, and the proxy
opens its own connection to divisor, in plain HTTP. Divisor forwards the
`Host` it receives, and sets `X-Forwarded-Proto` and `X-Forwarded-Host`
itself, replacing what the proxy sent, unless the proxy is a
**trusted proxy**: one whose address is in `server.trusted_proxies`. Until
you list it, every Backend receives `X-Forwarded-Proto: http`, also for a
client that used HTTPS, and an app that redirects plain HTTP to HTTPS answers
every request with a redirect to HTTPS. Divisor also takes the proxy for the
client until then: every request has the proxy's address as its Client IP,
the address the Access log writes as `client_ip` and the `ip-hash` Balancer
picks a Backend by. See [Forwarding](../configuration.md#forwarding).

List the addresses the proxy's connections come from. To see them, turn on
the Access log (`logging.access_log: true`), send a request through the proxy,
and read `client_ip` in a divisor pod's log line: while the proxy is not
listed, it is the address the connection came from. For an Ingress controller
that is a controller pod's address, from the cluster's pod network, and it
changes whenever the pod is replaced, so list the range the controller's pods
get their addresses from (`kubectl get pods -o wide` in the controller's
namespace shows them). With the chart:

```yaml
config:
  server:
    trusted_proxies:
      - 10.244.0.0/16 # the pod network; replace with your cluster's
```

Once the proxy is listed, the same log line reads differently: `client_ip`
is the client's address, and a new field, `trusted_proxy`, has the address
the connection came from. So to check the list later, read `trusted_proxy`:
a line without it came from an address the list does not cover, and that
address is its `client_ip`.

```json
{"time":"2026-12-12T10:15:02.118Z","client_ip":"203.0.113.9","trusted_proxy":"10.244.1.17","method":"GET","path":"/","status":200,"backend":"10.244.2.8:8080","request_seq":3,"backend_entry":"app:8080","duration_ms":0.512,"bytes_out":198}
```

Divisor reads the client's address from the `X-Forwarded-For` header the
trusted proxy sent: the rightmost address in it that is not a trusted
proxy's. The Access log's `client_ip`, `$remote_addr` and the `ip-hash`
Balancer all use it, so behind an Ingress controller `ip-hash` spreads clients
by their own addresses. Divisor can only read what the proxy wrote: a
`client_ip` that is a node's or a cloud load balancer's address means the
proxy itself did not see the client. The rules, and the proxy setups that
need care, are in
[The Client IP behind a trusted proxy](../configuration.md#the-client-ip-behind-a-trusted-proxy).

Every address in the list may set the forwarding headers (every
`X-Forwarded-*` header but `X-Forwarded-For`, plus `Forwarded`,
`Front-End-Https` and `X-Url-Scheme`) and, with `X-Forwarded-For`, name the
client its requests come from, so a pod-network range lets every pod in the
cluster do both. Keep the range as narrow as your setup allows, and never
list the networks your clients come from.

A load balancer that passes TCP connections through without reading them (a
network load balancer, no TLS termination) sets no headers, so the Client IP
stays the address its connections come from: leave `trusted_proxies` empty
for it.

## Probes

The Monitoring server answers the kubelet's probes on its port (named
`monitoring`, `8001`):

- **liveness**: `/healthz`, `200` whenever the process runs.
- **readiness**: `/ready`, `200` once the listeners are bound, `503` from the
  moment graceful shutdown begins.

Neither depends on Backend liveness. With every Backend Down, divisor stays
live and ready and answers `503`: the kubelet never restarts it for an outage
it did not cause, and the Service keeps sending traffic to it, so the `503`s
stay visible.

The Monitoring server binds `localhost` by default and the kubelet probes the
pod IP, so the config must set `monitoring.host: 0.0.0.0`; both the chart and
the example do.

## Rolling updates and shutdown

On `SIGTERM` divisor flips `/ready` to `503`, then at once stops accepting
connections and drains in-flight
requests for up to `server.graceful_shutdown_timeout` (default `30s`). The
Service only stops routing to a terminating pod a moment later, so the
Deployment delays `SIGTERM` with a 5-second `preStop` sleep, and
`terminationGracePeriodSeconds: 40` leaves room for the sleep plus the full
drain before the kubelet sends `SIGKILL`. If you raise
`graceful_shutdown_timeout`, raise the grace period with it (`terminationGracePeriodSeconds`
in the chart's values).

During the drain, every request divisor forwards to a Backend gets its full
response, unless `graceful_shutdown_timeout` runs out first. The exceptions
are the connections that never end by themselves: open WebSockets and open
event streams (Server-Sent Events, `text/event-stream`) are closed the moment
the drain begins, so a rollout never waits out the timeout for them, and
their clients reconnect through the Service to another divisor pod. A
WebSocket handshake (the request a client sends to open a WebSocket) whose
Backend accepts it after that is answered `503`, and its client reconnects
the same way. A download without a declared length is not cut: it is waited
for like any request. divisor also tells
clients to stop reusing their connections: each HTTP/1.1 response written
during shutdown carries `Connection: close`, and an HTTP/2 client gets a
`GOAWAY`. A client can still see a request fail, for example one sent on a
keep-alive connection that divisor closes at that moment. A request that fails
because divisor is shutting down never reached a Backend.

WebSockets need no setting: divisor forwards them by default, and neither the
chart nor the example manifests set a WebSocket key. A proxy in front of
divisor has to forward them too. See
[WebSockets](../configuration.md#websockets) for how long one stays open and
what it counts against.

Your Backends' pods come and go too. When divisor cannot connect to a Backend
pod that was deleted or crashed, it sends the request to another Alive Backend
itself (a [Retry](../configuration.md#retry)), so a Backend rollout costs
clients no errors for that, only time. What still fails is a request divisor
had already sent to a Backend pod that stopped with it: that pod may have
acted on it, so divisor answers `502` instead of sending it again. A client
can't tell that `502` from a failure during divisor's own shutdown, so retry a
failed request only if repeating it is safe.

With a `resolve: true` entry, a pod that is being deleted leaves the DNS
answer as soon as it starts shutting down, and divisor removes its Backend at
its next lookup: up to `resolve_interval` later, plus however long your
cluster DNS caches the answer. Requests in progress on it finish, and its open
WebSockets stay open until the pod closes them; none is sent to it after that.
A pod that keeps serving for that long after it receives `SIGTERM` (a
`preStop` sleep in your app's pods, as divisor's own Deployment has) is out of
divisor's rotation before it stops, so a scale-down or a rollout costs no
`502`. A pod that stops at once, or crashes, is the case
above.

## CPU and memory

Neither the chart nor the example manifest sets CPU or memory requests or
limits. Set them for your load: in the chart's `resources` value, or in a
`resources` block in [`deployment.yaml`](../../examples/kubernetes/deployment.yaml),
which has a commented one to start from.

Go's `GOMAXPROCS` is how many CPUs run divisor's code at the same time. Go sets
it from the CPUs the pod may use and from its CPU limit, and counts a limit
under 2 CPUs as 2. That number matters to divisor:

- **2 CPUs or fewer** (no limit on a node with 2 CPUs or fewer, or
  `limits.cpu` of `2` or less): divisor batches its responses: it sends
  the responses that are ready at the same time together. This raises the
  requests per second one pod serves. See
  [`server.disable_response_batching`](../configuration.md#connections).
- **3 CPUs or more:** divisor never batches.

A CPU limit is a time budget: with `limits.cpu: 1` the container may use one
CPU's worth of time in every 100 ms. When divisor uses up its budget, Linux
pauses it until the next 100 ms starts, and every request waits for that
pause. In a test at full load with `limits.cpu: 1`, the slowest 1% of requests
took about 50 ms; below the limit they take a few milliseconds. Keep divisor below its CPU limit: add
pods, or scale them with a HorizontalPodAutoscaler, before it reaches it.

For memory, watch what divisor uses under your load on the
[Monitoring server](#monitoring-and-logs) and set the limit with room above it.

## Reload by editing the ConfigMap

Divisor applies an edited config without a restart when only `backends`,
`resolve_interval`, `health_checker_time` or `health_checker_timeout` change.
Scaling your app is no edit: a `resolve: true` entry follows its pods by
itself. Edit the ConfigMap
(`kubectl edit configmap divisor-config`, `kubectl apply`, or `helm upgrade`),
and:

1. The kubelet updates the mounted file, which can take about a minute
   (its sync period plus its ConfigMap cache).
2. Each divisor pod notices the change and Reloads about a second later:
   added Backends are Probed and join if Alive, removed ones finish their
   in-flight requests and leave, and unchanged ones keep their liveness and
   stats.

An edit that touches any other key, or that does not validate, is rejected as a
whole: divisor keeps serving the running config and logs which keys need a
restart. Apply those with `kubectl rollout restart deployment/divisor`. The
rules are in [Configuration](../configuration.md#reload).

Check the outcome in each pod's logs:

```bash
kubectl logs -l app.kubernetes.io/name=divisor --prefix --tail=-1 | grep Reload
```

Each Reload logs `Reload applied` with the added and removed Backends, or
`Reload rejected, divisor keeps serving the running config` with the reason.

Mount the ConfigMap as a directory, as both the chart and the example do. A
`subPath` mount is never updated by the kubelet, so no Reload would ever
happen. The image has no shell, so `SIGHUP` cannot be sent from inside the pod;
on Kubernetes the ConfigMap edit is the Reload trigger.

## DNS cache for listed pods

This section matters only for pods listed by name, such as the
[StatefulSet pods](#listing-statefulset-pods-instead): a `resolve: true`
entry's Backends are pod addresses, which divisor never resolves again, so
`server.dns_cache_duration` does nothing for it.

Divisor reuses the IP address of a Backend listed by hostname for
`server.dns_cache_duration` (default
`60s`), both for traffic and for Probes. Pod IPs change whenever a pod is
replaced: with the default, divisor could keep dialing the old pod's IP for up
to a minute after `app-0` comes back with a new one. The old IP usually no
longer answers at all, so each request routed there waits up to 3 seconds for
a connection before divisor Retries it on another Backend, until a Probe marks
`app-0` Down. Both the chart and the example set `5s`, so a replaced pod is
reached within seconds. See
[Configuration](../configuration.md#server-settings).

## Monitoring and logs

Reach a pod's Monitoring server with a port-forward:

```bash
kubectl port-forward deployment/divisor 8001:8001
# http://localhost:8001/ for the dashboard, /stats, /metrics
```

Each pod serves its own `/metrics`; point Prometheus at the container port
named `monitoring`.

Application logs go to stderr and the Access log (`logging.access_log: true`)
to stdout. `kubectl logs` shows both together, but the container runtime
records each line's stream in the node's log files, so a node log agent
(Promtail, Grafana Alloy, Fluent Bit) can route the Access log and Application
logs apart. See [Observability](../observability.md).
