# shop-sim

Synthetic OpenTelemetry for one very bad week at Rudis Autoteile.

`shop-sim` fabricates the metrics, traces and logs that a small self-built online
shop and its mail server would have emitted during the newsletter incident
described in [`postmortem.md`](postmortem.md). It is a teaching device for an
observability course: nothing real exists, only signals.

## The system you will investigate

Ten workloads in a Kubernetes cluster, a Postfix host on a machine of its own,
and a bought-in helpdesk. Every message the shop sends leaves through one relay,
and that is where the incident lives: a newsletter goes out, the receiving
provider rejects it, the relay retries forever, and the spool fills.

```mermaid
flowchart LR
    shopper(["Shoppers"])

    subgraph cluster["Kubernetes cluster — namespace shop"]
        direction TB
        web["shop-web"]
        catalog["catalog"]
        cart["cart"]
        checkout["checkout"]
        account["customer-account"]
        api["shop-api"]
        news["newsletter-worker"]
        relay["mail-relay"]
        db[("postgres")]
        ci["delivery — CI"]
    end

    mail["mail01<br/>Postfix + Dovecot"]
    desk["ticketing<br/>bought-in helpdesk"]

    shopper --> web
    web --> api
    api --> catalog
    api --> cart
    api --> checkout
    api --> account
    api --> db
    checkout --> cart

    news -->|"campaign"| relay
    checkout -->|"order confirmation"| relay
    account -->|"password reset"| relay
    api -->|"ticket ack"| relay
    relay -->|"SMTP"| mail

    desk -.->|"tickets"| api
    ci -.->|"deploys"| news

    classDef fault fill:#fde2e2,stroke:#c0392b,stroke-width:2px,color:#7b241c
    class mail,relay,news fault
```

Red is where the incident happens. Everything else is the shop having a normal
week, which is the point: the mail server has no traces, so the failure has to be
found by correlating what each tier reports.

`mail01` and the helpdesk are deliberately **untraced**. So is `postgres`, which
reports itself through a query histogram instead. Those gaps are the exercise.

## How it is observed

One collector is the only way in; it fans out to the three backends, and Grafana
is wired to all of them so you can move from a metric to the trace that produced
it and on to that span's logs.

```mermaid
flowchart LR
    sim["shop-sim<br/>the incident"]

    subgraph lab["Kubernetes cluster — namespace otel-lab"]
        direction LR
        col["otel-collector<br/>:4317 gRPC · :4318 HTTP"]
        prom[("Prometheus<br/>metrics · 7 days")]
        loki[("Loki<br/>logs · 7 days")]
        tempo[("Tempo<br/>traces · 7 days")]
        graf["Grafana<br/>4 dashboards · alerts"]
        sink["alert-sink<br/>prints what fires"]
    end

    sim -->|"OTLP"| col
    col -->|"exposition on :8889"| prom
    col -->|"OTLP/HTTP"| loki
    col -->|"OTLP/HTTP"| tempo
    graf -->|"queries"| prom
    graf -->|"queries"| loki
    graf -->|"queries"| tempo
    graf -->|"webhook"| sink
```

You get an empty stack in the same sense a real one is empty: nothing has
reported yet. Within a minute of the first tick, all three backends have data.

## Install

One command, on a k3s cluster with `kubectl` and Argo CD:

```bash
kubectl apply -f deploy/argocd/app-of-apps.yaml
```

No Argo CD yet? `make bootstrap` installs it first, then applies the same file.

That single Application installs everything into one namespace, `otel-lab`: the
collector, the three backends, Grafana with its datasources, four dashboards and
two alert rules wired up, the alert sink, and the simulator itself.

Wait for it to converge — about a minute on a warm cluster, two to four cold:

```bash
kubectl -n otel-lab get pods
kubectl -n argocd get application otel-lab
```

### Open it

Grafana is at **`http://<node-ip>/`** — k3s ships Traefik, so the Ingress serves
a catch-all and needs no DNS. `admin` / `admin`.

Prefer a hostname? Set one value and point that name at a node:

```yaml
# charts/otel-lab/values.yaml
global:
  ingress:
    host: lab.example.org     # then open http://lab.example.org/
```

Or skip the ingress entirely with `make ui`, which port-forwards Grafana,
Prometheus, Tempo, Loki and the simulator's control API to localhost.

## Verify it works

```bash
make smoke
```

It sends one metric, one log and one trace through the collector, then queries
all three backends for exactly those values. **If a dashboard ever looks empty,
run this first**: it separates "the stack is broken" from "my query is wrong".

`make ui` then shows the four starting dashboards under the `Course` folder:
Service overview (RED), Logs, Traces, and Stack health.

## What happens when

The simulation replays 16h27m of story in about **98 minutes** at the shipped
speed of 10x, so one full pass fits a 100-minute slot.

A fresh install opens on a **healthy** Friday evening and walks forward. Roughly:
the campaign and the flood of retries in the first half hour, IMAP degradation
and helpdesk tickets towards the middle, and the outage that takes the shop down
around minute 56. [`docs/deployment.md`](docs/deployment.md#course-timing) has the
phase-by-phase table, and how to pause on a phase or change the pace.

The incident is not spoiled by a backfill: `shop-sim.load.enabled` is `false`, so
nothing from the future is already sitting in the past window.

## Documentation

| File | Contents |
|---|---|
| [`postmortem.md`](postmortem.md) | the source incident, as written in German |
| [`docs/exercises.md`](docs/exercises.md) | the student handout |
| [`SCENARIO.md`](SCENARIO.md) | timeline and expected signals per variant |
| [`docs/deployment.md`](docs/deployment.md) | install, course timing, platforms, troubleshooting |
| [`docs/simulator.md`](docs/simulator.md) | driving the simulator: modes, variants, flags, endpoints |
| [`docs/contract.md`](docs/contract.md) | the telemetry contract: names, labels, ports, retention |
| [`docs/answers.md`](docs/answers.md) | facilitator answer key with queries |
| [`DESIGN.md`](DESIGN.md) | architecture, time model, determinism, failure modes |
| [`eval/README.md`](eval/README.md) | the black-box evaluation harness |
| [`docs/telemetry-eval-findings.md`](docs/telemetry-eval-findings.md) | known telemetry defects, ranked |
