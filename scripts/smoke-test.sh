#!/usr/bin/env bash
# End to end smoke test: send one metric, one log and one trace through the
# otel collector, then query prometheus, loki and tempo for exactly those
# values. This is the test that would have caught the broken exporter endpoints
# in this stack, which every static check happily reported as healthy.
#
# Usage:
#   ./scripts/smoke-test.sh
#
# Against an already reachable stack (no port-forward, e.g. from inside the
# cluster or against a local test setup):
#   SMOKE_NO_PORTFORWARD=1 \
#   COLLECTOR_URL=http://127.0.0.1:4318 COLLECTOR_HEALTH_URL=http://127.0.0.1:13133 \
#   PROM_URL=http://127.0.0.1:9090 LOKI_URL=http://127.0.0.1:3100 \
#   TEMPO_URL=http://127.0.0.1:3200 ./scripts/smoke-test.sh
set -euo pipefail

# One namespace for the whole lab, so a port-forward target is always
# "$NAMESPACE/<short service name>".
NAMESPACE="${NAMESPACE:-otel-lab}"
COLLECTOR_URL="${COLLECTOR_URL:-http://127.0.0.1:14318}"
# the OTLP receiver does not answer GET /, readiness is the health_check
# extension on 13133
COLLECTOR_HEALTH_URL="${COLLECTOR_HEALTH_URL:-http://127.0.0.1:14333}"
PROM_URL="${PROM_URL:-http://127.0.0.1:19090}"
LOKI_URL="${LOKI_URL:-http://127.0.0.1:13100}"
TEMPO_URL="${TEMPO_URL:-http://127.0.0.1:13200}"
TIMEOUT="${TIMEOUT:-90}"

# a unique service.name per run, so a leftover series from an earlier run can
# never satisfy the assertion
SERVICE="smoke-test-$(date +%s)"
TRACE_ID="$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
SPAN_ID="$(python3 -c 'import uuid; print(uuid.uuid4().hex[:16])')"
LOG_BODY="smoke test log $SERVICE"

pids=()
cleanup() {
  for pid in "${pids[@]:-}"; do
    kill "${pid}" 2>/dev/null || true
  done
}
trap cleanup EXIT

port_forward() { # namespace, target (svc/... or deploy/...), local, remote
  kubectl -n "${1}" port-forward "${2}" "${3}:${4}" >/dev/null 2>&1 &
  pids+=("$!")
}

wait_for() { # url, name
  local url="${1}" name="${2}" i=0
  until curl -fsS -o /dev/null "${url}" 2>/dev/null; do
    i=$((i + 1))
    if [ "${i}" -ge 60 ]; then
      echo "FAIL ${name} not reachable at ${url}" >&2
      return 1
    fi
    sleep 1
  done
  echo "ok   ${name} reachable"
}

if [ "${SMOKE_NO_PORTFORWARD:-0}" != "1" ]; then
  command -v kubectl >/dev/null || { echo "kubectl is required" >&2; exit 1; }
  echo "== port-forwarding the stack"
  port_forward "${NAMESPACE}" svc/otel-collector 14318 4318
  # The health_check extension listens on 13133, which the chart's Service does
  # not publish (it only carries the receivers). Forward the Deployment instead:
  # port-forward reaches any port the pod is listening on.
  port_forward "${NAMESPACE}" deploy/otel-collector 14333 13133
  port_forward "${NAMESPACE}" svc/prometheus-server 19090 80
  port_forward "${NAMESPACE}" svc/loki 13100 3100
  port_forward "${NAMESPACE}" svc/tempo 13200 3200
  sleep 2
fi

echo "== waiting for the backends"
wait_for "${COLLECTOR_HEALTH_URL}/" "collector"
wait_for "${PROM_URL}/-/ready" "prometheus"
wait_for "${LOKI_URL}/ready" "loki"
wait_for "${TEMPO_URL}/ready" "tempo"

echo "== sending telemetry (service=${SERVICE})"
python3 - "${COLLECTOR_URL}" "${SERVICE}" "${TRACE_ID}" "${SPAN_ID}" "${LOG_BODY}" <<'PY'
import json, sys, time, urllib.request

base, service, trace_id, span_id, log_body = sys.argv[1:6]
now_ns = str(int(time.time()) * 1_000_000_000)
end_ns = str(int(time.time()) * 1_000_000_000 + 50_000_000)

resource = {"attributes": [
    {"key": "service.name", "value": {"stringValue": service}},
    {"key": "k8s.namespace.name", "value": {"stringValue": "smoke"}},
    {"key": "k8s.pod.name", "value": {"stringValue": service + "-0"}},
    {"key": "deployment.environment.name", "value": {"stringValue": "smoke"}},
]}

metric = {"resourceMetrics": [{"resource": resource, "scopeMetrics": [{"metrics": [
    {"name": "http.server.request.count", "unit": "{request}",
     "sum": {"aggregationTemporality": 2, "isMonotonic": True, "dataPoints": [
         {"asInt": "5", "timeUnixNano": now_ns,
          "attributes": [
              {"key": "http.request.method", "value": {"stringValue": "GET"}},
              {"key": "http.response.status_code", "value": {"intValue": "500"}}]}]}},
    {"name": "http.server.request.duration", "unit": "s",
     "histogram": {"aggregationTemporality": 2, "dataPoints": [
         {"count": "5", "sum": 1.5,
          "bucketCounts": ["0", "0", "1", "4", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0"],
          "explicitBounds": [0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10],
          "timeUnixNano": now_ns,
          "attributes": [{"key": "http.request.method", "value": {"stringValue": "GET"}}]}]}},
]}]}]}

log = {"resourceLogs": [{"resource": resource, "scopeLogs": [{"logRecords": [
    {"timeUnixNano": now_ns, "severityText": "ERROR", "severityNumber": 17,
     "body": {"stringValue": log_body},
     "traceId": trace_id, "spanId": span_id}]}]}]}

trace = {"resourceSpans": [{"resource": resource, "scopeSpans": [{"spans": [
    {"traceId": trace_id, "spanId": span_id, "name": "smoke GET /health", "kind": 2,
     "startTimeUnixNano": now_ns, "endTimeUnixNano": end_ns,
     "status": {"code": 2, "message": "smoke test"},
     "attributes": [
         {"key": "http.request.method", "value": {"stringValue": "GET"}},
         {"key": "http.response.status_code", "value": {"intValue": "500"}}]}]}]}]}

for path, payload in (("v1/metrics", metric), ("v1/logs", log), ("v1/traces", trace)):
    req = urllib.request.Request(f"{base}/{path}", data=json.dumps(payload).encode(),
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=10) as resp:
        print(f"  sent {path}: {resp.status} {resp.read().decode()[:80]}")
PY

echo "== asserting the data arrived"
python3 - "${PROM_URL}" "${LOKI_URL}" "${TEMPO_URL}" "${SERVICE}" "${TRACE_ID}" \
         "${LOG_BODY}" "${TIMEOUT}" <<'PY'
import json, sys, time, urllib.parse, urllib.request

prom, loki, tempo, service, trace_id, log_body, timeout = sys.argv[1:8]
deadline = time.time() + int(timeout)

def get(url):
    with urllib.request.urlopen(url, timeout=10) as resp:
        return json.loads(resp.read().decode())

def check_prom():
    query = f'http_server_request_count_total{{service_name="{service}"}}'
    data = get(f"{prom}/api/v1/query?" + urllib.parse.urlencode({"query": query}))
    result = data["data"]["result"]
    if not result:
        return None
    return f"metric ok: {result[0]['metric']} = {result[0]['value'][1]}"

def check_prom_histogram():
    query = f'sum(http_server_request_duration_seconds_count{{service_name="{service}"}})'
    data = get(f"{prom}/api/v1/query?" + urllib.parse.urlencode({"query": query}))
    result = data["data"]["result"]
    if not result:
        return None
    return f"histogram ok: count = {result[0]['value'][1]}"

def check_loki():
    query = f'{{service_name="{service}"}}'
    params = urllib.parse.urlencode({"query": query, "limit": 5})
    data = get(f"{loki}/loki/api/v1/query_range?{params}")
    streams = data["data"]["result"]
    if not streams:
        return None
    for stream in streams:
        for _ts, line in stream["values"]:
            if line == log_body:
                md = stream["stream"].get("trace_id")
                return f"log ok: {line!r} (trace_id in metadata: {md})"
    return None

def check_tempo():
    data = get(f"{tempo}/api/traces/{trace_id}")
    if data.get("batches"):
        return f"trace ok: {len(data['batches'])} batch(es), span {SPAN_NAME}"
    return None

SPAN_NAME = "smoke GET /health"
checks = [("prometheus metric", check_prom),
          ("prometheus histogram", check_prom_histogram),
          ("loki log", check_loki),
          ("tempo trace", check_tempo)]
pending = dict(checks)
while pending and time.time() < deadline:
    for name, fn in list(pending.items()):
        try:
            msg = fn()
        except Exception as exc:  # not there yet, or transient
            msg = None
        if msg:
            print(f"ok   {msg}")
            del pending[name]
    if pending:
        time.sleep(3)

if pending:
    print("FAIL not delivered: " + ", ".join(pending), file=sys.stderr)
    print("     check the collector log for exporter errors, and see docs/contract.md",
          file=sys.stderr)
    sys.exit(1)
PY

echo "smoke test: OK"
