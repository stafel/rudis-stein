# Driving the simulator

Everything a facilitator or developer needs to run `shop-sim` outside the
installed lab. For the deployment itself see [`deployment.md`](deployment.md);
for the incident timeline see `../SCENARIO.md`; for why it is built this way see
`../DESIGN.md`.

## What it sends

| Signal | What is in it |
|---|---|
| Metrics | OTel semconv for the shop, Postfix/Dovecot-style names for the mail server, histograms with explicit buckets, business counters, and the relay's own send counters. Two infrastructure layers: a node_exporter-shaped host layer on `mail01` (per-core/per-mode CPU with a compression-independent utilisation gauge, the full filesystem family including inodes, per-daemon descriptors and process age) and a cluster layer for the shop (k8s identity on the resource, per-pod container CPU and memory, kube-state object state) |
| Traces | HTTP server → client → DB spans on the shop; one campaign job span per run with the sampled SMTP submissions under it; the shop's ordinary mail (order confirmations, password resets, ticket acknowledgements) as ordinary request traces through `mail-relay`; CI pipeline traces including the failed rebuild and rollback. The MTA and the helpdesk are deliberately **untraced** |
| Logs | access logs, panics, MTA deferrals and `550` replies, IMAP errors, German helpdesk tickets, CAB and audit lines, CI output, and the relay's own send failures (`452 4.3.1 Insufficient system storage` once the spool is full) |

Everything is deterministic: the same seed and variant always produce the same
data, so the answer key in `answers.md` refers to literal trace IDs and log lines.

## Three time regimes

| Mode | Flag | Effect |
|---|---|---|
| live | `--speed 1` | 16 h 27 m of story in real time |
| speed up | `--speed N` | same story in `16h27m / N` (N=10 → ~98 min, N=50 → ~20 min) |
| instant | `--speed max` / `load` | as fast as the collector accepts |

In instant mode the story is compressed onto the last `--window` (default 45 m)
so that a default Prometheus accepts every backdated sample — it rejects appends
older than about two hours. Loki and Tempo take the backdated logs and traces
either way.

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

A live run starts at the **beginning** of the story, which is the healthy
Friday-evening baseline. To start the incident itself now, clip to a phase:

```bash
./bin/shop-sim serve --speed 1 --phase campaign --otlp https://otelcol.example.org
./bin/shop-sim run --speed 20 --from 15h --otlp https://otelcol.example.org   # whole incident in ~50 min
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
./bin/shop-sim run --speed 1 --otlp localhost:4317              # plaintext gRPC
./bin/shop-sim run --speed 1 --otlp otelcol.example.org:443     # TLS (port 443)
./bin/shop-sim run --speed 1 --otlp https://otelcol.example.org # same thing
```

The transport is gRPC first; if the endpoint answers HTTP but not gRPC, the run
switches to OTLP/HTTP and says so, because a collector behind an ingress often
exposes only OTLP/HTTP. `--otlp-protocol grpc|http` pins one transport instead
(it is `auto` by default). A path is used as the OTLP/HTTP prefix, so
`--otlp https://gateway/otel` posts to `/otel/v1/metrics`.

For a collector with a certificate from a private CA, add
`--otlp-ca /path/to/ca.pem`; `--otlp-skip-verify` accepts any certificate and is
meant for a lab only.

## Flags worth knowing

`--capture DIR` writes the OTLP records as JSONL instead of sending them, so the
telemetry can be evaluated with no collector and no network; `--simtags` keeps the
`shop_sim.*` identity attributes, which are omitted by default so a black-box
review cannot read the fault variant off the data. See `../eval/README.md`.

`--volume` scales traffic and log volume (default profile `vm` = 1.0,
`--profile small` = 0.2 for a laptop). `--nasty` opts into the deliberate traps
(`cardinality`, `spam`, `uncorrelated`, `noisy-events`, `redherrings`, or `all`),
which are off by default because they hurt a shared cluster.

`redherrings` is the one trap that changes the *shape* of the dataset rather than
its volume: it adds metrics that correlate with the incident without explaining
it (lock waits, host load, cache hit ratio, received bytes). They are absent
entirely unless asked for, because a capture that always carried them would teach
a student to read noise as signal. Every one of them is resolvable from the data
that is always present — each moves back, or moves later, than the thing it
appears to explain.

`--phase`, `--from`, `--to` jump into a part of the story; `--keep-idle` keeps the
nights instead of collapsing them.
