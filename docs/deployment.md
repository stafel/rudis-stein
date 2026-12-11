# Deploying the lab

One file, one namespace, one chart.

```bash
make bootstrap                 # Argo CD (if missing) + kubectl apply of the one Application
# or, without Argo CD at all:
make helm-install
```

Everything lands in `otel-lab`. `kubectl -n otel-lab get pods` is the whole lab,
and every endpoint is a short service name (`prometheus-server:80`,
`loki:3100`, `tempo:4318`, `otel-collector:4317`).

## What is deployed

| Component | Image | Why it is there |
|---|---|---|
| `otel-collector` | opentelemetry-collector-contrib | the only OTLP ingress; fans out to the three backends |
| `prometheus` | prom/prometheus | metrics: scrapes the collector's `:8889` exposition (keeps HELP/TYPE) |
| `loki` | grafana/loki | logs, via OTLP/HTTP to `/otlp` |
| `tempo` | grafana/tempo | traces, via OTLP/HTTP |
| `grafana` | grafana/grafana | dashboards, datasources wired to all three, alert rules |
| `alert-sink` | python:3.12-alpine | what alerts are delivered to; no mail account needed |
| `shop-sim` | ghcr.io/stafel/rudis-stein | the incident: a PostSync load Job + a live `serve` Deployment |

## The structure, and why it is a chart

The first version of this lab was an **app-of-apps**: one Argo CD Application
pointing at seven more, each with its Helm values embedded as a string inside
the Application manifest. It worked, and it taught Argo CD, but for a student
whose goal is *reading telemetry* it had a real cost: to answer "what is the
collector actually configured to do?" you had to render yaml that was itself
nested inside a yaml string, in a file whose purpose is scheduling.

`charts/otel-lab` collapses that into one Helm chart:

- **one `values.yaml`** — every component's configuration, commented, in one
  file that reads top to bottom;
- **one namespace** — no `otelo11y-<component>` prefix to memorise, no
  `*.svc.cluster.local` in any endpoint;
- **one Application** — the sync status that matters is one row;
- **`helm install` works without Argo CD**, so the chart is also the emergency
  and offline path;
- **dashboards are plain JSON** in `charts/otel-lab/dashboards/`, not JSON
  escaped inside a ConfigMap inside a template, so a student edits a dashboard
  and re-syncs.

The subcharts are **vendored** in `charts/otel-lab/charts/*.tgz` (464 KB) and
`Chart.lock` is committed. A sync therefore never contacts a chart repository: a
class does not fail because `grafana-community.github.io` is slow, and
`helm template` in CI is hermetic. Refresh them with `make deps` when bumping a
version on purpose.

### What was considered and rejected

**A plain-manifest deployment with the OpenTelemetry Operator**
(the shape of `kubernetes/grafana_standalone`). This makes every object visible
in the repository, which is genuinely good for reading, but it costs more than
it buys here:

- the operator is a ~20,000-line CRD plus a controller Deployment and its RBAC,
  which is a second control loop to explain before the first dashboard;
- Prometheus, Loki, Tempo and Grafana have to be hand-maintained as
  Deployments, ConfigMaps and Services — that is the maintenance burden the
  upstream charts exist to absorb, and it drifts from upstream defaults;
- it needs cluster-scoped RBAC (a `ClusterRole` to read nodes/pods), so a
  student with namespace-scoped rights cannot install it. The chart renders
  **zero** cluster-scoped objects, and `make verify` fails if one reappears.

The one thing worth keeping from that style is the operator's *readability*, and
the chart recovers it where it matters: the collector config, the datasources,
the alert rules and the dashboards are all plain, commented configuration.

**Separate values files per component** (`valueFiles` via Argo CD multi-source).
That is more moving parts than one file, and it makes "what is running" a
question across five documents again.

**Keeping per-component Argo Applications but with values in files.** This keeps
sync-wave ordering, which is the one real thing the app-of-apps did better: it
guaranteed backends before collector before Grafana. In the chart, ordering is
handled differently and deliberately:

- the collector's exporters have `sending_queue` and `retry_on_failure`, so an
  exporter whose backend is not ready yet retries instead of dropping data;
- the load Job is a `post-install`/`PostSync` hook, so it runs after the rest;
- Grafana only needs its datasources when someone opens the UI.

That is the correct Kubernetes answer (controllers converge) rather than a
scheduling order that only holds on a cold install.

## Grafana's URL

k3s installs **Traefik as its default ingress controller**, so every student
cluster already has something to route through. The ingress is therefore on by
default, and the only thing to choose is the hostname - one value at the top of
`charts/otel-lab/values.yaml`:

```yaml
global:
  ingress:
    host: ""            # catch-all: http://<node-ip>/, no DNS needed
    # host: lab.local   # a name, which must resolve to a node IP
```

| `global.ingress.host` | Grafana is at | Needs |
|---|---|---|
| `""` (default) | `http://<node-ip>/` | nothing |
| `lab.local` | `http://lab.local/` | the name resolves (DNS or `/etc/hosts`) |

k3s publishes Traefik as a `LoadBalancer` on the node addresses, so with the
default empty host any request arriving at a node reaches Grafana with no DNS
configuration at all. `make ui` (port-forward to `localhost:3000`) always works
too, and is the fallback if the ingress is disabled.

That single value drives **both** the Ingress rule and Grafana's
`server.root_url`:

```yaml
  ingress:
    hosts:
      - '{{ .Values.global.ingress.host }}'
  grafana.ini:
    server:
      root_url: '{{ with .Values.global.ingress.host }}http://{{ . }}/{{ end }}'
```

Two details make that work, and both are easy to lose:

- `grafana.ini` is a **literal key containing a dot**, the grafana chart's own
  naming - not a nested `grafana: {ini: ...}`, which is silently ignored.
- `root_url` must be set *somehow*. The chart derives `server.domain` from the
  ingress host but leaves `root_url` unset, so Grafana falls back to
  `http://<domain>:3000/`, a port no ingress serves. Login still works because
  the login POST is relative, so the damage shows up later, in share links,
  snapshots, embeds and public dashboards.

The value is `tpl`'d by the chart, so `root_url` follows the host automatically
instead of being a second thing to keep in sync. `make verify` renders the chart
**twice** - once hostless, once with a hostname - and fails if `root_url` names a
host the ingress does not route, or a port other than 80/443.

Confirm it took:

```bash
curl -s -u admin:admin http://<host>/api/frontend/settings | jq -r .appUrl
# http://<host>/      <- not http://<host>:3000/
```

To remove the ingress entirely, set `grafana.ingress.enabled: false`; then
`make ui` is the only way in.

## Course timing

The simulated story is **16h27m of active time** (idle nights and weekends are
collapsed). A pass therefore takes `987 minutes / speed` of wall time, and the
chart ships `shop-sim.serve.speed: 10`:

| Speed | One full pass | Use |
|---|---|---|
| `10` (default) | **98m45s** | fits a 100-minute teaching slot |
| `20` | 49m | a half-day workshop |
| `50` | 19m45s | a quick demo, too fast to investigate in |
| `1` | 16h27m | real time, take-home |

At 10x the phases land where a class can work with them:

| Story time | Phase | Wall time at 10x |
|---|---|---|
| Fri 18:00 | healthy baseline before the deploy | 9m |
| Fri 19:30 | newsletter deploy | 1m |
| Sat 09:00 | campaign to 12400 recipients | 6m |
| Sat 10:00 | 550s retried, spool fills | 18m |
| Mon 08:00 | IMAP slow, helpdesk tickets ramp | 15m |
| Wed 07:00 | disclosure report, CAB declares an incident | 4m30s |
| Wed 07:45 | MTA restart hides the queue for four minutes | 3m |
| Wed 08:15 | the DELETE that takes the shop down | 12s |
| Wed 08:17 | 100% 5xx, nobody has noticed | 6m |
| Wed 09:17 | helpdesk flood, failed rebuild | 12m |
| Wed 11:17 | no artifact history, restore the backup | 6m |
| Wed 12:17 | shop returns, three and a half days of orders lost | 12m |
| Wed 14:17 | burn-rate review, data-loss investigation | 6m |

`./bin/shop-sim plan --speed 10` prints that table with the live numbers.

For a **260-minute course** (100 minutes of simulation, the rest for setup,
discussion and closing), the default needs no change:

```bash
make bootstrap        # ~2-3 min: Argo CD + the whole lab
make smoke            # ~1 min: prove telemetry flows
# 100 minutes of incident
make ui               # investigate
```

Things worth knowing about the run:

- **The run is not spoiled by a backfill.** `shop-sim.load.enabled` is `false` by
  default. The load Job compresses all 16h27m - outage, destructive DELETE and
  restore included - into the 45 minutes *before* the live run starts, so a
  student on "last 1 hour" would see the ending before the replay reaches it. The
  live run emits the healthy baseline from its first tick, so dashboards fill
  within a minute without it. Set `shop-sim.load.enabled: true` for the other
  briefing: a finished incident to investigate, with the whole story present.
- **A pass that ends restarts.** `serve` exits when the story completes and
  Kubernetes starts it again, so an overrun gets a fresh pass instead of a dead
  simulator. Prometheus keeps 7 days, so narrow Grafana to the last hour to see
  only the current run.
- **Pause and resume** through the control API, e.g. to stop on the `db-command`
  phase and ask what just happened:
  ```bash
  kubectl -n otel-lab port-forward svc/shop-sim 8081:8081
  curl localhost:8081/status
  curl -X POST localhost:8081/control/pause
  curl -X POST localhost:8081/control/resume
  ```
- **A shorter slot**: set `shop-sim.serve.speed` (20 for 49m, 50 for 19m45s), or
  start mid-story with `--phase` - see `shop-sim help`.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Grafana rejects `admin`/`admin` | the admin password is written **only when Grafana initialises its database**; a pod that came up before the secret had its final value keeps the old one | `kubectl -n otel-lab rollout restart deploy/grafana` - persistence is off, so the new pod re-initialises from the secret. `make login` prints what the secret really holds |
| `too many consecutive incorrect login attempts` | Grafana's brute-force protection, after a handful of failed logins | wait ~5 minutes, or restart the pod as above; then log in once with the correct credentials |
| `http://<host>/` returns `404 page not found` from Traefik | the ingress is disabled, or the host in the request does not match the ingress rule | `kubectl -n otel-lab get ingress grafana`; check `global.ingress.host` matches the URL you typed |
| share/snapshot/embed links point at `:3000` | `root_url` is not set, so Grafana falls back to `http://<domain>:3000/` | set `global.ingress.host`; it derives `root_url`. `make verify` fails on the mismatch |
| a dashboard panel is empty | the query or the time range, not necessarily the stack | `make smoke` proves delivery; if it passes, the data arrived and the query is wrong (`docs/contract.md`) |
| `ImagePullBackOff` on a Pi or Apple Silicon host | the image has no `arm64` build | `make arch` names it |
| a fresh install creates nothing and the Application says `Missing` | the previous `otel-lab` namespace is stuck `Terminating`, so nothing can be created in it | see below |
| `kubectl delete namespace otel-lab` never finishes | an Argo hook finalizer outlived the Application | see below |

### A namespace that will not terminate

The load Job is an Argo CD hook, and Argo marks hook objects with the finalizer
`argocd.argoproj.io/hook-finalizer`. If the Application is deleted while that Job
still exists - typically after a failed load - nothing is left to remove the
finalizer, so the namespace hangs in `Terminating` and every later install
silently creates nothing. It looks like `kubectl apply` did nothing, because it
did.

```bash
kubectl get ns otel-lab                       # Terminating, and stays that way
```

Clear it:

```bash
kubectl -n otel-lab patch job shop-sim-load \
  --type merge -p '{"metadata":{"finalizers":null}}'
kubectl get ns otel-lab -w                    # gone within seconds
```

`make uninstall` now does this for you before deleting the namespace, and the
chart deletes a *successful* load Job immediately (`HookSucceeded`), so only the
failed case needs the manual step.

## Verified without a cluster

`make verify` renders the chart and asserts the things Argo CD would happily
report as `Synced / Healthy` while the pipeline is dead:

| Check | Failure it catches |
|---|---|
| chart exists, subcharts vendored | a sync that cannot fetch a chart repo |
| render is deterministic | `randAlphaNum` / `lookup` generating a new Grafana password every sync |
| no PVC without a storage class | a `Pending` PVC that blocks a pod forever on a fresh cluster |
| **every collector exporter endpoint is a rendered Service and an exposed port** | `tempo:4318` after a rename, or an endpoint with no scheme |
| **every Grafana datasource url is a rendered Service** | a datasource pointing at a service that no longer exists |
| dashboards are valid JSON, panels present, datasources provisioned | an empty panel that looks like "nothing happened" |
| no cluster-scoped RBAC | an install that needs rights a student may not have |

`make arch` covers the other half: that every image exists for `linux/amd64`
**and** `linux/arm64`, so a Pi or Apple Silicon node does not land in
`ImagePullBackOff`. The lab's own image is reported as `skip` before its first
release and verified by `make public-check` afterwards.

## Supported platforms

The chart is architecture-neutral and pulls a published manifest list, so nothing
is built or imported on the node:

```
ghcr.io/stafel/rudis-stein     linux/amd64 + linux/arm64
```

| Host | Node arch | Pulls |
|---|---|---|
| Debian / x86 SBC | `linux/amd64` | the `amd64` image |
| Raspberry Pi 4/5, 64-bit OS | `linux/arm64` | the `arm64` image |
| Apple Silicon Mac (k3s in a Linux VM, or `k3d`) | `linux/arm64` | the `arm64` image |
| Intel Mac (k3s in a Linux VM, or `k3d`) | `linux/amd64` | the `amd64` image |

k3s is Linux-only: on macOS it runs inside a Linux VM (Lima, Multipass, UTM) or
as `k3d` (k3s in Docker). Nothing else changes.

The GHCR package is public, so no pull secret is needed. Verify that with
`make public-check TAG=<version>` — it asks the registry anonymously, exactly as
a student's kubelet would.

Notes:

- Use a 64-bit OS on the Pi: Tempo has no `arm/v7` image, so 32-bit Raspberry Pi
  OS cannot run the full stack. `linux/amd64` on a Pi is not a thing; an x86 SBC
  is.
- The chart requests roughly 1 GiB and is capped near 3.5 GiB. Give the k3s VM at
  least 4 GiB (8 GiB comfortable) and a Pi at least 4 GiB; below that, set
  `shop-sim.serve.profile: small` in `values.yaml`.

### Deploying a local build

Offline, or while changing the emitter, build under the same tag the chart
expects so it resolves without a registry:

```bash
make image        # tags ghcr.io/stafel/rudis-stein:<version> locally
k3s ctr images import <(podman save ghcr.io/stafel/rudis-stein:<version>)
# k3d:  k3d image import ghcr.io/stafel/rudis-stein:<version> -c <cluster>
```

## Laptop without Kubernetes

A separate compose stack, for a machine with a container runtime and no cluster.
It shares nothing with the chart, so a change to one does not silently change the
other.

```bash
make up      # podman compose: collector, Prometheus, Loki, Tempo, Grafana
make load    # load the default incident into it
make down
```

`make load` runs the locally built binary. Without a Go toolchain, load through
the published image instead:

```bash
make up && (cd deploy/compose && podman compose run --rm shop-sim)
```

`make down` keeps the `grafana-data` volume: dashboards and alert rules are the
deliverable of the exercise and survive a restart. The Prometheus, Loki and Tempo
data is disposable.

## Cutting a release

Tag when the **Go code** changes; a chart-only change needs no new image, because
Argo CD tracks `main` and the chart ships separately from the binary. A tag that
only bumps the chart produces a functionally identical image under a new version
string.

A tag push runs `.github/workflows/release.yml`, which tests first and then
publishes both artefacts. Their addresses are the repository's own, so there is
nothing to register anywhere:

| Artefact | Address |
|---|---|
| container image (amd64 + arm64) | `ghcr.io/stafel/rudis-stein:<version>` |
| binaries (linux/darwin × amd64/arm64) | `github.com/stafel/rudis-stein/releases/download/v<version>/` |
| checksums | `SHA256SUMS` in the same release |

```bash
make tag VERSION=0.2.0     # git tag v0.2.0 && git push origin v0.2.0
```

The release produces the image tags `0.2.0`, `0.2`, `sha-<short>` and `latest`,
plus the four binaries. Bumping the lab is then one edit to `shop-sim.image.tag`
in `charts/otel-lab/values.yaml`.

`.github/workflows/ci.yml` runs on every push and pull request: `gofmt`,
`go vet`, `go test`, the workflow linter, the chart render and the deterministic
oracle. It builds no images — that cost belongs to a release.

## Version bumping

```bash
# the lab image
make tag VERSION=0.2.0                 # CI publishes ghcr.io/stafel/rudis-stein:0.2.0 (public)
# then bump charts/otel-lab/values.yaml: shop-sim.image.tag

# a subchart
$EDITOR charts/otel-lab/Chart.yaml     # change the version
make deps                              # re-vendor
make verify && make arch
```

`deploy/compose/` is a separate, Kubernetes-free stack for a laptop with a
container runtime and no cluster. It shares nothing with the chart, so a change
to one does not silently change the other.
