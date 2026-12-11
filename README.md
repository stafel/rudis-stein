# shop-sim

Synthetic OpenTelemetry for one very bad week at Rüdis Auto AG.

`shop-sim` fabricates the metrics, traces and logs that a small self-built
online shop and its mail server would have emitted during the newsletter
incident described in `postmortem.md`, and pushes them over OTLP to a collector
you control. It is a teaching device for an observability course: nothing real
exists, only signals.

```bash
make build
./bin/shop-sim variants                    # the fault presets
./bin/shop-sim plan --window 45m           # what a run would send, and how much
./bin/shop-sim load --otlp localhost:4317  # instant load, backdated 45 minutes
./bin/shop-sim run --speed 50              # live demo, about 20 minutes
./bin/shop-sim serve --speed 1 --control :8081   # live + pause/resume API
```

## What it sends

| Signal | What is in it |
|---|---|
| Metrics | OTel semconv for the shop, Postfix/Dovecot-style names for the mail server, histograms with explicit buckets, business counters, and the relay's own send counters. Two infrastructure layers: a node_exporter-shaped host layer on `mail01` (per-core/per-mode CPU with a compression-independent utilisation gauge, the full filesystem family including inodes, per-daemon descriptors and process age) and a cluster layer for the shop (k8s identity on the resource, per-pod container CPU and memory, kube-state object state) |
| Traces | HTTP server → client → DB spans on the shop; one campaign job span per run with the sampled SMTP submissions under it; the shop's ordinary mail (order confirmations, password resets, ticket acknowledgements) as ordinary request traces through `mail-relay`; CI pipeline traces including the failed rebuild and rollback. The MTA and the helpdesk are deliberately **untraced** |
| Logs | access logs, panics, MTA deferrals and `550` replies, IMAP errors, German helpdesk tickets, CAB and audit lines, CI output, and the relay's own send failures (`452 4.3.1 Insufficient system storage` once the spool is full) |

Everything is deterministic: the same seed and variant always produce the same
data, so the answer key in `docs/answers.md` refers to literal trace IDs and log
lines.

## Three time regimes

| Mode | Flag | Effect |
|---|---|---|
| live | `--speed 1` | 16 h 27 m of story in real time |
| speed up | `--speed N` | same story in `16h27m / N` (N=50 → ~20 min) |
| instant | `--speed max` / `load` | as fast as the collector accepts |

In instant mode the story is compressed onto the last `--window` (default 45 m)
so that a default Prometheus accepts every backdated sample — it rejects
appends older than about two hours. Loki and Tempo take the backdated logs and
traces either way.

### Live or backdated?

| Run | Timestamps | Where the data lands |
|---|---|---|
| `run`/`serve --speed N` | wall clock, one tick every 15 s | "now", growing as the run continues — nothing is backdated |
| `load` / `--speed max` / `--window` | backdated, ending now | the last 45 m (or the given window), all at once |
| `--anchor historical` | the scenario's `story_origin` (2024-11-29) | the incident week, not today |

Two things routinely make a live run look older than it is:

- **Timezone.** `shop-sim` prints its own zone (`+01:00`, `CET`); Prometheus, Loki
  and Tempo store UTC and Grafana usually displays it. In winter that is a
  one-hour "lag" that is not a lag. The header prints both, e.g.
  `first sample is 16:22:07Z UTC; this host is CET`.
- **Leftover history.** A previous `load` wrote 45 minutes of backdated samples
  into the same backend. They stay there, so the live data sits next to an hour
  of history; narrow the dashboard to "last 5 minutes" to see only the live run.

A live run also starts at the **beginning** of the story, which is the healthy
Friday-evening baseline. To start the incident itself now, clip to a phase:

```bash
./bin/shop-sim serve --speed 1 --phase campaign --otlp https://otelcol.maus.local
./bin/shop-sim run --speed 20 --from 15h --otlp https://otelcol.maus.local   # whole incident in ~50 min
```


## Variants

Default is `leak-to-field`, the postmortem as written. `--variant` picks another
preset, `--set axis=value` composes your own, `--randomize-variant` draws one
from the seed (reproducibly).

```bash
./bin/shop-sim variants
./bin/shop-sim run --variant bounce-storm --speed 50
./bin/shop-sim run --set mta_fault=bounce_after_5xx --set recovery=restart_true
./bin/shop-sim variants --randomize-variant --seed 7
```

Variants change faults only. Phase durations, service names and metric names are
identical in every preset, so exercises and dashboards work everywhere.

## Reaching the collector

`--otlp` takes a plain `host:port` or a URL; TLS is implied by `https://` and by
port 443, so the usual collectors need no extra flags:

```bash
./bin/shop-sim run --speed 1 --otlp localhost:4317                  # plaintext gRPC
./bin/shop-sim run --speed 1 --otlp otelcol.maus.local:443          # TLS (port 443)
./bin/shop-sim run --speed 1 --otlp https://otelcol.maus.local      # same thing
```

The transport is gRPC first; if the endpoint answers HTTP but not gRPC, the run
switches to OTLP/HTTP and says so, because a collector behind an ingress often
exposes only OTLP/HTTP. `--otlp-protocol grpc|http` pins one transport instead
(it is `auto` by default). A path is used as the OTLP/HTTP prefix, so
`--otlp https://gateway/otel` posts to `/otel/v1/metrics`.

For a collector with a certificate from a private CA, add
`--otlp-ca /path/to/ca.pem`; `--otlp-skip-verify` accepts any certificate and is
meant for a lab only.

## Lab stack

The primary deployment is a single Argo CD Application tracking one Helm chart.
One command:

```bash
make bootstrap        # installs Argo CD if missing, then applies the Application
```

Or without Argo CD at all — the same chart, installed directly:

```bash
make helm-install
```

Everything lands in **one namespace, `otel-lab`**:

```bash
kubectl -n otel-lab get pods
kubectl -n otel-lab get application otel-lab -o yaml   # if installed via Argo
```

| Component | What it is |
|---|---|
| `otel-collector` | the only OTLP ingress (`:4317` gRPC, `:4318` HTTP) |
| `prometheus` | metrics (scrapes the collector's exposition, so types and descriptions survive) |
| `loki` | logs (OTLP/HTTP to `/otlp`) |
| `tempo` | traces (OTLP/HTTP) |
| `grafana` | datasources wired to all three, four dashboards, alert rules |
| `alert-sink` | where alerts are delivered; no mail account needed |
| `shop-sim` | the incident: a load Job that runs once, plus a live `serve` Deployment |

The live run starts with the healthy baseline and replays the whole story over
~98 minutes at 10x. A PostSync load Job is available for the "investigate a
finished incident" briefing, but is **off by default**: it backdates the entire
story, including the ending, into the past window.

```bash
make verify   # render the chart, validate endpoints, dashboards, RBAC (no cluster)
make arch     # every image must exist for linux/amd64 and linux/arm64
make smoke    # send telemetry through and query all three backends back
make ui       # port-forward grafana, prometheus, tempo, loki, the control API
make login    # the grafana admin credentials the cluster actually uses
```

Grafana is `admin` / `admin` on <http://localhost:3000>. Alert deliveries are
visible with `kubectl -n otel-lab logs -f deploy/alert-sink`.

**Timing.** The live simulation replays 16h27m of story in about **98 minutes**
(`shop-sim.serve.speed: 10`), which is one full pass in a 100-minute slot after a
2-3 minute install. `docs/deployment.md` has the phase-by-phase table and how to
pause on a phase or pick a different speed.

The configuration is `charts/otel-lab/values.yaml` — one commented file that
covers every component. Dashboards are plain JSON in
`charts/otel-lab/dashboards/`. **`docs/deployment.md` explains the structure and
what was considered instead.**

### k3s on Debian, Raspberry Pi and macOS

The chart is architecture-neutral and pulls a published manifest list, so
nothing is built or imported on the node:

```
ghcr.io/stafel/rudis-stein:0.1.0     linux/amd64 + linux/arm64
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
`make public-check TAG=0.1.0` — it asks the registry anonymously, exactly as a
student's kubelet would.

To deploy a local build instead (offline, or while changing the emitter), build
under the same tag so the chart resolves it without a registry:

```bash
make image        # tags ghcr.io/stafel/rudis-stein:0.1.0 locally
k3s ctr images import <(podman save ghcr.io/stafel/rudis-stein:0.1.0)
# k3d:  k3d image import ghcr.io/stafel/rudis-stein:0.1.0 -c <cluster>
```

Notes:

- Use a 64-bit OS on the Pi: Tempo has no `arm/v7` image, so 32-bit Raspberry Pi
  OS cannot run the full stack. `linux/amd64` on a Pi is not a thing; an x86 SBC
  is.
- The chart requests roughly 1 GiB and is capped near 3.5 GiB. Give the k3s VM
  at least 4 GiB (8 GiB comfortable) and a Pi at least 4 GiB; below that, set
  `shop-sim.load.profile: small` in `values.yaml`.
- **Grafana's URL is `global.ingress.host`** in `charts/otel-lab/values.yaml`.
  k3s ships Traefik, so the ingress is on by default with an empty host: reach it
  at `http://<node-ip>/` with no DNS configuration. Set `global.ingress.host:
  lab.local` (and point that name at a node) for a real hostname. The same value
  also sets Grafana's `root_url`, so links never break. `make ui` always works as
  a port-forward fallback.

### Laptop without Kubernetes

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
deliverable of the exercise and survive a restart. The Prometheus, Loki and
Tempo data is disposable.

## Releasing

The artefact addresses are the repository's own, so there is nothing to register
anywhere:

| Artefact | Address | Built by |
|---|---|---|
| container image | `ghcr.io/stafel/rudis-stein:<version>` (amd64 + arm64) | `.github/workflows/release.yml` |
| binaries | `github.com/stafel/rudis-stein/releases/download/v<version>/shop-sim_<version>_<os>_<arch>` | same workflow |
| checksums | `.../SHA256SUMS` in the same release | same workflow |

Publishing is a tag push; CI tests first, then builds both artefacts:

```bash
make tag VERSION=0.1.0     # git tag v0.1.0 && git push origin v0.1.0
```

The release produces the image tags `0.1.0`, `0.1`, `sha-<short>` and `latest`,
plus the four binaries (`linux`/`darwin` × `amd64`/`arm64`). Bumping the lab is
then a tag and one edit to `shop-sim.image.tag` in `charts/otel-lab/values.yaml`.

`.github/workflows/ci.yml` runs on every push and pull request: `gofmt`, `go vet`,
`go test`, the harness tests and the deterministic oracle. It builds no images —
that cost belongs to a release.

## Evaluating the telemetry

The simulator is only as good as what an investigator can do with the data, so
there is a black-box harness that checks exactly that: it captures the OTLP
records, loads them into a queryable warehouse, lets an LLM act as the on-call
SRE through read-only tools, and has a second model judge both the investigation
and the dataset. A deterministic oracle runs alongside it for the checks a model
should not be trusted with.

No collector, no Prometheus/Loki/Tempo and no container runtime are needed.

```bash
make eval-deps     # PyYAML + pytest
make eval-oracle   # deterministic checks, no model, no cost
make eval          # capture + oracle + investigator + judge + report
```

Results land in `eval/reports/<run-id>/` (`report.md`, `findings.yaml`,
`oracle.json`). The current inventory of known defects is
`docs/telemetry-eval-findings.md`; the machine-readable list the harness
deduplicates against is `eval/oracle/known_issues.yaml`.

Captures are **blind by default**: the `shop_sim.*` identity attributes are
omitted so the variant cannot be read off a resource. `--simtags` restores them
for the classroom.

See `eval/README.md` for configuration, budgets, the query surface and the
output format.

## Documentation

| File | Contents |
|---|---|
| `postmortem.md` | the source incident, as written in German |
| `DESIGN.md` | architecture, time model, determinism, variants, failure modes |
| `SCENARIO.md` | timeline, per-variant expected signals, traps, student checklist |
| `docs/deployment.md` | how the lab is deployed, and the alternatives considered |
| `docs/contract.md` | the telemetry contract: names, labels, ports, retention |
| `docs/exercises.md` | the student handout |
| `docs/answers.md` | facilitator answer key with queries |
| `docs/telemetry-eval-findings.md` | known telemetry defects, ranked, for the next round |
| `eval/README.md` | the black-box evaluation harness |

## Flags worth knowing

`--capture DIR` writes the OTLP records as JSONL instead of sending them, so the
telemetry can be evaluated with no collector and no network; `--simtags` keeps the
`shop_sim.*` identity attributes, which are omitted by default so a black-box
review cannot read the fault variant off the data. See `eval/README.md`.

`--volume` scales traffic and log volume (default profile `vm` = 1.0,
`--profile small` = 0.2 for a laptop). `--nasty` opts into the deliberate traps
(`cardinality`, `spam`, `uncorrelated`, `noisy-events`, `redherrings`, or `all`),
which are off by default because they hurt a shared cluster.

`redherrings` is the one trap that changes the *shape* of the dataset rather than
its volume: it adds metrics that correlate with the incident without explaining
it (lock waits, host load, cache hit ratio, received bytes). They are absent
entirely unless asked for, because a capture that always carried them would teach
a student to read noise as signal. Every one of them is resolvable from the data
that is always present - each moves back, or moves later, than the thing it
appears to explain. `--phase`, `--from`, `--to` jump
into a part of the story; `--keep-idle` keeps the nights instead of collapsing
them.
