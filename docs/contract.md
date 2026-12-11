# Telemetry contract

This is the agreed interface between the simulated telemetry source and the
dashboards and alerts in this repository.

Everything runs in one namespace, `otel-lab`, and every address below is a short
service name in it — no `*.svc.cluster.local`, because there is no other
namespace to disambiguate from. `charts/otel-lab/values.yaml` is the source of
truth for the endpoints; `make verify` fails if one of them stops naming a real
Service." Everything here was verified against
the versions the stack actually runs (collector contrib `0.163.x`, Prometheus
`3.16`, Loki `3.7`, Tempo `3.1`), not taken from documentation.

If the source changes a name, an attribute or a port, the starter dashboards and
the provisioned alert rules break silently: an empty panel looks exactly like
"nothing happened". Change this file in the same commit.

## 1. Ingress

The OpenTelemetry collector is the only way in. Nothing talks to Loki, Tempo or
Prometheus directly.

| Signal   | Endpoint (in cluster, namespace `otel-lab`) |
| -------- | ------------------------------------------- |
| all      | `otel-collector:4317` gRPC                  |
| all      | `otel-collector:4318` HTTP                  |
| health   | `otel-collector:13133`                      |

From a laptop use the port-forward in the readme. The collector accepts OTLP
only: the chart's jaeger, zipkin and self-scrape receivers are explicitly
removed from the config, so a zipkin/jaeger client fails to connect instead of
being silently accepted and then dropped. The service object still lists those
ports (the chart renders them unconditionally); nothing listens there.

Backends, for reference (the collector is preconfigured for these):

| Component  | Address                        | Port |
| ---------- | ------------------------------ | ---- |
| Tempo OTLP | `tempo`                        | 4318 |
| Tempo query| `tempo`                        | 3200 |
| Loki OTLP  | `loki/otlp/v1/logs`            | 3100 |
| Prometheus | `prometheus-server/api/v1/write` | 80 |
| Grafana    | `grafana`                      | 80   |
| Alert sink | `alert-sink`                   | 8080 |

## 2. Resource attributes (all signals)

The collector runs the `prometheus_remote_write` exporter with
`resource_constant_labels.included`, an **allowlist** of resource attributes
that become Prometheus labels (dots replaced by underscores). An attribute
outside the allowlist has no label, so a query on it returns nothing: extend
the list in `app-of-apps/otel-collector.yaml` and this table in the same
commit. `service.name` also always lands in the `job` label. Keep the list small
and stable; anything high cardinality becomes a series explosion.

Required on every metric, log and span:

| OTel attribute           | Prometheus label   | Example            |
| ------------------------ | ------------------ | ------------------ |
| `service.name`           | `service_name`     | `checkout`         |
| `k8s.namespace.name`     | `k8s_namespace_name` | `demo`           |
| `k8s.pod.name`           | `k8s_pod_name`     | `checkout-6f9c-abc` |
| `deployment.environment.name` | `deployment_environment_name` | `dev` |

Two labels are always set by the exporter, whether or not they are in the
allowlist: `job` (from `service.name`) and `instance` (from
`service.instance.id`). Query by `service_name`; `job` exists for `up`-style
queries, and `instance` changes on every pod restart, which is why it must not
be used for grouping.

Do not add `service.version` or host names to the allowlist: they create a new
series per restart and make `sum by (service_name)` results jumpy.

## 3. Metrics

### How they arrive, and why it matters for what Grafana shows

The collector converts the OTLP metrics and exposes them on `:8889` in the
Prometheus exposition format; Prometheus **scrapes** that endpoint
(`prometheus.extraScrapeConfigs` in `charts/otel-lab/values.yaml`).

This is not cosmetic. Grafana reads a series' **type** and **description** from
Prometheus metadata, i.e. the `# HELP` and `# TYPE` lines. Prometheus **discards
metadata on both push paths** - neither `prometheus_remote_write` nor its own
OTLP receiver stores them - so a remote-write pipeline yields a perfect dataset
where every series is type-less and undocumented in the UI. A scrape carries the
exposition-format header, which is the only path that keeps them.

The description comes from `metricHelp` in `internal/model/help.go`, one entry
per metric, exported as the OTLP `Description` field. `go test ./internal/model`
fails if a metric family is added without one.

The type follows the OTLP instrument: monotonic `Sum` -> `counter`, `Gauge` ->
`gauge`, `Histogram` -> `histogram`. Nothing is a Prometheus `summary`: a summary
is a client-side construct with no OTLP equivalent, and quantiles computed in the
client cannot be re-aggregated across pods.

`ticketing.tickets.created_total` is the one series with **no** description. It
comes from a bought-in helpdesk system whose vendor ships no metadata; that
asymmetry is deliberate and matches what a real estate looks like.


Naming is mangled on the way in: dots become underscores, the unit is appended,
and monotonic sums get a `_total` suffix. This is Prometheus/OTLP convention, it
is not configurable here.

| OTel metric (source)             | Unit      | Prometheus series (query)                                        |
| -------------------------------- | --------- | ---------------------------------------------------------------- |
| `http.server.request.count`      | `{request}` | `http_server_request_count_total`                              |
| `http.server.request.duration`   | `s`       | `http_server_request_duration_seconds_bucket` / `_sum` / `_count` |
| `http.server.active_requests`    | `{request}` | `http_server_active_requests`                                  |

Labels on the request metrics:

| OTel attribute             | Prometheus label           | Values                        |
| -------------------------- | -------------------------- | ----------------------------- |
| `http.request.method`      | `http_request_method`      | `GET`, `POST`, ...            |
| `http.response.status_code`| `http_response_status_code`| `200`, `500`, ...             |
| `http.route`               | `http_route`               | `/orders/{id}`                |

Reference queries (these are the ones in the starter dashboards and the alert
rules):

```promql
# request rate
sum by (service_name) (rate(http_server_request_count_total[$__rate_interval]))

# error ratio
sum(rate(http_server_request_count_total{http_response_status_code=~"5.."}[5m]))
/ clamp_min(sum(rate(http_server_request_count_total[5m])), 1e-9)

# p95 latency
histogram_quantile(0.95,
  sum by (service_name, le) (rate(http_server_request_duration_seconds_bucket[$__rate_interval])))
```

Exemplars: attach the active span context to the request counter so the
Prometheus datasource can draw the exemplar dots that jump to Tempo. The
datasource is provisioned with `exemplarTraceIdDestinations: trace_id`, so the
exemplar label must be called `trace_id`.

### The mail queue, and what it can answer

The queue is the subject of the incident, so its metric set is spelled out. All
of it is `mail01`, all of it is a gauge except the delivery counters.

| Question | Series | Notes |
|---|---|---|
| How many messages, per queue? | `postfix_qmgr_messages{queue="active\|deferred\|incoming"}` | the split is exclusive; `sum()` is the total |
| How old is the oldest deferred message? | `postfix_qmgr_queue_age_seconds{queue="deferred"}` | the alerting series: a count cannot tell "1000 for a second" from "1000 for two days" |
| How much is queued? | `postfix_qmgr_queue_bytes` | total only, not split by queue |
| How full is the spool? | `postfix_qmgr_spool_used_bytes` / `postfix_qmgr_spool_max_bytes` | both byte gauges; the ratio is the fullness |
| Is the disk itself out of space? | `node_filesystem_avail_bytes{mountpoint="/var/spool/postfix"}` | what an unprivileged process can still write |
| Is it out of *inodes* instead? | `node_filesystem_files_free` | barely moves while the spool fills on bytes: rules an inode exhaustion out |
| Is qmgr running out of descriptors? | `postfix_process_open_fds{postfix_process="qmgr"}` against `postfix_process_max_fds` | per daemon |

Two deliberate gaps, both of which are the exercise rather than an oversight:

- **`queue_bytes` is not split by queue.** The incident is 3.1 MB messages
  accumulating in `deferred`; a per-queue byte count would be a shortcut to
  "which queue is holding the disk". The message counts plus the message size in
  the scenario are enough to reason it out, which is the intended work.
- **There is no per-recipient-domain depth.** "6700 messages to gmx.ch" has to be
  recovered from the `550` log lines, not from a label.

The spool limit is a **series**, not a constant. It used to be a number in the
answer key, which silently rots if the scenario's `spool_max_bytes` changes;
`postfix_qmgr_spool_max_bytes` makes fullness a division of two series.

## 4. Logs

Send OTLP log records with `severityText` and `severityNumber` set, and with the
`traceId`/`spanId` of the request. The collector forwards them to
`/otlp/v1/logs`.

What Loki does with them (verified):

- **Resource attributes become stream labels**: `service_name`,
  `k8s_namespace_name`, `deployment_environment_name`.
- `severity_text`, `severity_number` and `detected_level` (lowercased severity,
  used by the dashboards) are added.
- `trace_id` and `span_id` are kept as **structured metadata**, not as stream
  labels. That is why the Loki datasource uses `matcherType: label` for the
  derived field and why log volumes stay low: adding `trace_id` to the stream
  labels would create one stream per request.

Query the logs with `{service_name="checkout"}`; the trace id in the log row
becomes a link into Tempo.

## 5. Traces

OTLP spans, forwarded to Tempo over OTLP/HTTP (`:4318`). Requirements:

- `service.name` on the resource, otherwise the trace is unlabelled.
- Standard span attributes where they apply: `http.request.method`,
  `http.response.status_code`, `http.route`, `db.system`, `rpc.method`.
- `status.code` (`2` = error) so `status = error` in TraceQL finds failures.

Retrieving traces: by id through `/api/traces/<id>` immediately; tag/TraceQL
search only sees data once Tempo has flushed a block (expect a delay of tens of
seconds, and nothing at all until the first block exists). A freshly started
stack that returns no search results is usually just that, not a broken
pipeline.

## 6. Retention

Deliberately identical across the three backends, so a student who comes back
the next day still sees yesterday's data:

| Backend    | Setting                                        | Value |
| ---------- | ---------------------------------------------- | ----- |
| Prometheus | `server.retention`                             | `7d`  |
| Loki       | `loki.limits_config.retention_period`           | `168h` |
| Tempo      | `tempo.retention`                              | `168h` |

Tempo's chart default is 24h, which is why it is set explicitly.

All three are **ephemeral**: no persistence, because a fresh laptop cluster has
no default StorageClass and a Pending PVC would keep the pod from starting. A
restart of a backend loses its data; the simulated source re-emits.

## 7. Verifying the contract

`make smoke` sends one metric, one log and one trace through the collector and
then queries all three backends for exactly those values. If a change to the
source or to the stack breaks the contract above, that target fails.

Manual checks per signal:

```bash
# metrics
curl -s 'http://localhost:9090/api/v1/query' --data-urlencode 'query=http_server_request_count_total' | jq
# logs
curl -s 'http://localhost:3100/loki/api/v1/query_range' \
  --data-urlencode 'query={service_name="checkout"}' | jq
# traces (replace with the id you sent)
curl -s 'http://localhost:3200/api/traces/<trace-id>' | jq
```
