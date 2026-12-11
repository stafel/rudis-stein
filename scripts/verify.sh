#!/usr/bin/env bash
# Validate the lab without a cluster: the cheapest way to catch the class of bug
# Argo CD happily reports as "Synced / Healthy" while a component is dead.
#
#  1. the app-of-apps points at a chart that exists, with its subcharts vendored
#  2. the chart renders, and renders deterministically (a random password is a
#     stale password)
#  3. no PVC without a storage class, which blocks a fresh cluster
#  4. every endpoint the collector and grafana use resolves to a rendered
#     Service and to a port that Service exposes
#  5. dashboards are valid json and only reference provisioned datasources
#  6. no cluster-scoped RBAC (a student may only have one namespace)
#  7. optional kubeconform schema validation when it is installed
#
# What this cannot see is whether an image exists for the local CPU: that needs
# registry access and lives in `make arch` (scripts/check-arch.py).
#
# Usage: ./scripts/verify.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT_APP="${REPO_ROOT}/deploy/argocd/app-of-apps.yaml"
OUT_DIR="$(mktemp -d)"
trap 'rm -rf "${OUT_DIR}"' EXIT

command -v helm >/dev/null || { echo "helm is required" >&2; exit 1; }
command -v python3 >/dev/null || { echo "python3 is required" >&2; exit 1; }
python3 -c 'import yaml' 2>/dev/null || { echo "python3 needs PyYAML" >&2; exit 1; }

rc=0
RENDERED="${OUT_DIR}/otel-lab.rendered.yaml"

# --- 1. the app-of-apps must point at a chart that exists -------------------
CHART_REL="$(python3 -c '
import sys, yaml
src = yaml.safe_load(open(sys.argv[1]))["spec"]["source"]
print(src.get("chart") or src.get("path") or "")' "${ROOT_APP}")"
APP_NAME="$(python3 -c '
import sys, yaml
print(yaml.safe_load(open(sys.argv[1]))["metadata"]["name"])' "${ROOT_APP}")"

if [ ! -f "${REPO_ROOT}/${CHART_REL}/Chart.yaml" ]; then
  echo "FAIL ${APP_NAME}: source path '${CHART_REL}' has no Chart.yaml" >&2
  exit 1
fi

# Vendored subcharts mean the sync never reaches a chart repository, so a class
# does not break because a chart repo is slow. A missing tarball would otherwise
# only surface as a failed render inside Argo, in front of students.
python3 - "${REPO_ROOT}/${CHART_REL}" <<'PY' || rc=1
import os, sys, yaml
chart = sys.argv[1]
spec = yaml.safe_load(open(os.path.join(chart, "Chart.yaml")))
deps = spec.get("dependencies") or []
vendor = os.path.join(chart, "charts")
have = os.listdir(vendor) if os.path.isdir(vendor) else []
missing = [d["name"] for d in deps
           if not any(f.startswith(d["name"] + "-") and f.endswith(".tgz") for f in have)]
if missing:
    print("FAIL vendored subcharts missing: " + ", ".join(missing), file=sys.stderr)
    print("     run: make deps", file=sys.stderr)
    sys.exit(1)
PY

echo "RENDER ${APP_NAME} (${CHART_REL})"
if ! helm template "${APP_NAME}" "${REPO_ROOT}/${CHART_REL}" \
      --namespace otel-lab > "${RENDERED}" 2> "${OUT_DIR}/render.err"; then
  echo "FAIL ${APP_NAME}: helm template failed" >&2
  grep -v '^Pulled:\|^Digest:' "${OUT_DIR}/render.err" >&2 || true
  exit 1
fi
echo "OK   ${APP_NAME} renders"

# The same chart with a hostname set. global.ingress.host drives both the Ingress
# rule and server.root_url, and the default is the hostless catch-all - so a bug
# in that derivation would only ever surface in a real deployment. The endpoint,
# root_url and RBAC checks below run against both variants.
RENDERED_HOST="${OUT_DIR}/otel-lab.host.rendered.yaml"
if ! helm template "${APP_NAME}" "${REPO_ROOT}/${CHART_REL}" \
      --namespace otel-lab --set global.ingress.host=otel-lab.example.org \
      > "${RENDERED_HOST}" 2>> "${OUT_DIR}/render.err"; then
  echo "FAIL ${APP_NAME}: helm template with a hostname set failed" >&2
  exit 1
fi
echo "OK   ${APP_NAME} renders with global.ingress.host set"

# --- 2. deterministic renders ----------------------------------------------
# randAlphaNum (or a lookup Argo cannot resolve offline) makes a new value on
# every sync. That is how the grafana admin password became a moving target:
# whatever you copied out of the secret was already stale.
if ! helm template "${APP_NAME}" "${REPO_ROOT}/${CHART_REL}" \
      --namespace otel-lab > "${OUT_DIR}/rerender.yaml" 2>/dev/null \
   || ! cmp -s "${RENDERED}" "${OUT_DIR}/rerender.yaml"; then
  echo "FAIL ${APP_NAME}: render is not deterministic (random/lookup generated value?)" >&2
  rc=1
fi

# --- 3. no PVC that can never bind -----------------------------------------
if grep -q 'storageClassName: ""' "${RENDERED}"; then
  echo "FAIL ${APP_NAME}: render contains a PVC without storageClassName" >&2
  rc=1
fi

# --- 4. every endpoint names a rendered Service and an exposed port ---------
for RENDERED in "${RENDERED}" "${RENDERED_HOST}"; do
python3 - "${RENDERED}" <<'PY' || rc=1
import re, sys, yaml
from urllib.parse import urlsplit

docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
services = {}
for d in docs:
    if d.get("kind") == "Service":
        services[d["metadata"]["name"]] = {
            p.get("port") for p in (d.get("spec") or {}).get("ports") or []}

failed = False
URL_RE = re.compile(r"https?://([a-z0-9][a-z0-9.-]*)(?::(\d+))?")

def check(origin, host, port):
    global failed
    if host not in services:
        print(f"FAIL {origin}: host '{host}' is not a Service in this render "
              f"({', '.join(sorted(services))})", file=sys.stderr)
        failed = True
        return
    if port is not None and port not in services[host]:
        print(f"FAIL {origin}: {host} does not expose port {port} "
              f"(has {sorted(p for p in services[host] if p)})", file=sys.stderr)
        failed = True

for d in docs:
    if d.get("kind") != "ConfigMap":
        continue
    ident = f"ConfigMap/{d['metadata']['name']}"
    for key, body in (d.get("data") or {}).items():
        if not isinstance(body, str):
            continue
        # otel collector config: check every exporter endpoint
        if "exporters:" in body:
            try:
                cfg = yaml.safe_load(body)
            except yaml.YAMLError:
                cfg = None
            for exp_name, exp in ((cfg or {}).get("exporters") or {}).items():
                if not isinstance(exp, dict):
                    continue
                endpoints = [exp.get("endpoint")] + [
                    v.get("endpoint") for v in exp.values()
                    if isinstance(v, dict) and "endpoint" in v]
                # The `prometheus` exporter names a LISTEN address (what
                # Prometheus will scrape), not a destination. So does anything
                # bound to 0.0.0.0/::/localhost. A destination without a scheme
                # is still a bug - that is the "unsupported protocol scheme" case.
                bind_prefixes = ("0.0.0.0:", ":::", "[::]:", "127.0.0.1:", "localhost:")
                for endpoint in endpoints:
                    if not isinstance(endpoint, str):
                        continue
                    if exp_name.startswith("prometheus") or endpoint.startswith(bind_prefixes):
                        continue
                    if not endpoint.startswith(("http://", "https://")):
                        print(f"FAIL {ident}: exporter {exp_name} endpoint "
                              f"'{endpoint}' has no scheme", file=sys.stderr)
                        failed = True
                        continue
                    parts = urlsplit(endpoint)
                    check(f"{ident} exporter {exp_name}", parts.hostname,
                          parts.port or (443 if parts.scheme == "https" else 80))
        # Grafana datasources are internal service urls and must resolve.
        # Everything else (server.root_url, public links) is by definition NOT a
        # cluster Service, so it is checked against the ingress in step 4b.
        if "datasources" in key:
            for host, port in URL_RE.findall(body):
                check(f"{ident}/{key}", host, int(port) if port else 80)

sys.exit(1 if failed else 0)
PY
done

# --- 4b. an enabled ingress must be routed by root_url ---------------------
for RENDERED in "${RENDERED}" "${RENDERED_HOST}"; do
# The grafana chart writes server.domain from the ingress host but never sets
# root_url, so grafana falls back to http://<domain>:3000/ - a port no ingress
# exposes. Login survives because the login POST is relative, so the breakage
# only appears later in share links, snapshots and embeds: the same class as an
# exporter endpoint without a scheme, and just as invisible to a render.
python3 - "${RENDERED}" <<'PYEOF' || rc=1
import sys, yaml
from urllib.parse import urlsplit

docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
hosts = {r["host"] for d in docs if d.get("kind") == "Ingress"
         for r in (d.get("spec") or {}).get("rules") or [] if r.get("host")}

failed = False
if hosts:
    # root_url lives in the grafana chart's "grafana.ini" configmap key
    found = {}
    for d in docs:
        if d.get("kind") != "ConfigMap":
            continue
        for key, body in (d.get("data") or {}).items():
            if not isinstance(body, str):
                continue
            section = None
            for line in body.splitlines():
                stripped = line.strip()
                if stripped.startswith("[") and stripped.endswith("]"):
                    section = stripped[1:-1]
                    continue
                if section == "server" and stripped.startswith("root_url"):
                    value = stripped.split("=", 1)[1].strip().strip("'\"")
                    found[d["metadata"]["name"]] = value
            # a domain with no root_url is the :3000 fallback
            if section == "server" and "domain" in body and not found.get(d["metadata"]["name"]):
                pass  # reported below via the missing-root_url case

    if not found:
        print(f"FAIL an Ingress is enabled for {sorted(hosts)} but no server.root_url "
              f"is set: grafana will build absolute urls as http://<domain>:3000/",
              file=sys.stderr)
        print("     set grafana.\"grafana.ini\".server.root_url in values.yaml",
              file=sys.stderr)
        failed = True
    for source, url in found.items():
        parts = urlsplit(url)
        port = parts.port or (443 if parts.scheme == "https" else 80)
        if parts.hostname not in hosts:
            print(f"FAIL {source}: root_url host {parts.hostname!r} is not an "
                  f"ingress host {sorted(hosts)}", file=sys.stderr)
            failed = True
        elif port not in (80, 443):
            print(f"FAIL {source}: root_url port {port} is not served by the "
                  f"ingress (only 80/443)", file=sys.stderr)
            failed = True
        else:
            print(f"OK   root_url {url} matches the ingress host")

sys.exit(1 if failed else 0)
PYEOF
done

# --- 5. dashboards: valid json, only provisioned datasources ---------------
# Checked against the render, not the template source: the sidecar only sees
# ConfigMaps, so what matters is the ConfigMaps that carry its label.
python3 - "${RENDERED}" "${REPO_ROOT}/${CHART_REL}" <<'PYEOF' || rc=1
import json, os, sys, yaml

rendered, chart = sys.argv[1], sys.argv[2]
docs = [d for d in yaml.safe_load_all(open(rendered)) if d]

values = yaml.safe_load(open(os.path.join(chart, "values.yaml")))
grafana = values.get("grafana") or {}
label = ((grafana.get("sidecar") or {}).get("dashboards") or {}).get("label", "grafana_dashboard")
provisioned = {ds["name"] for ds in
               ((grafana.get("datasources") or {})
                .get("datasources.yaml") or {}).get("datasources") or []}

seen = 0
for d in docs:
    if d.get("kind") != "ConfigMap":
        continue
    if label not in (d["metadata"].get("labels") or {}):
        continue
    for key, body in (d.get("data") or {}).items():
        if not key.endswith(".json"):
            continue
        try:
            dash = json.loads(body)
        except json.JSONDecodeError as exc:
            print(f"FAIL {d['metadata']['name']}/{key}: invalid dashboard json: {exc}",
                  file=sys.stderr)
            sys.exit(1)
        seen += 1
        if not dash.get("panels"):
            print(f"FAIL {d['metadata']['name']}/{key}: dashboard has no panels",
                  file=sys.stderr)
            sys.exit(1)
        if "title" not in dash:
            print(f"FAIL {d['metadata']['name']}/{key}: dashboard has no title",
                  file=sys.stderr)
            sys.exit(1)
        body_text = json.dumps(dash)
        for uid in ("prometheus", "loki", "tempo"):
            if f'"uid": "{uid}"' in body_text and provisioned and uid not in provisioned:
                print(f"FAIL {d['metadata']['name']}/{key}: references datasource "
                      f"{uid}, which values.yaml does not provision", file=sys.stderr)
                sys.exit(1)

if seen == 0:
    print(f"FAIL no dashboard ConfigMaps carry the '{label}' label", file=sys.stderr)
    sys.exit(1)
print(f"OK   {seen} dashboard(s) validated")
PYEOF

# --- 6. no cluster-scoped RBAC ---------------------------------------------
for RENDERED in "${RENDERED}" "${RENDERED_HOST}"; do
python3 - "${RENDERED}" <<'PY' || rc=1
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
bad = [f"{d['kind']}/{d['metadata']['name']}" for d in docs
       if d.get("kind") in ("ClusterRole", "ClusterRoleBinding")]
if bad:
    print("FAIL cluster-scoped RBAC in the render: " + ", ".join(bad), file=sys.stderr)
    print("     a student may only have rights in one namespace", file=sys.stderr)
    sys.exit(1)
print("OK   no cluster-scoped RBAC")
PY
done

# --- 7. optional strict schema validation ----------------------------------
if command -v kubeconform >/dev/null; then
  kubeconform -strict -summary -ignore-missing-schemas "${RENDERED}" || rc=1
else
  echo "SKIP kubeconform not installed"
fi

if [ "${rc}" -eq 0 ]; then
  echo "verify: OK   (run 'make arch' to check image architectures)"
else
  echo "verify: FAILED" >&2
fi
exit "${rc}"
