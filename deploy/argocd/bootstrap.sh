#!/usr/bin/env bash
# Bootstrap the course lab: Argo CD, then the app-of-apps.
#
#   ./deploy/argocd/bootstrap.sh              # install argocd (if missing) + apply
#   ./deploy/argocd/bootstrap.sh --skip-argocd  # argocd already there, just apply
#
# The one command a student needs is the last line: a single kubectl apply of
# deploy/argocd/app-of-apps.yaml. This script exists because Argo CD itself is
# the one prerequisite the manifest cannot install for you - everything else
# (collector, the three backends, grafana, dashboards, alerts and the incident
# data) comes from charts/otel-lab via that one Application.
set -euo pipefail

ARGOCD_VERSION="${ARGOCD_VERSION:-stable}"
ARGOCD_NAMESPACE="${ARGOCD_NAMESPACE:-argocd}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SKIP_ARGOCD=0

for arg in "$@"; do
  case "${arg}" in
    --skip-argocd) SKIP_ARGOCD=1 ;;
    -h|--help) sed -n '2,12p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown argument: ${arg}" >&2; exit 2 ;;
  esac
done

command -v kubectl >/dev/null || { echo "kubectl is required" >&2; exit 1; }
kubectl cluster-info >/dev/null 2>&1 || {
  echo "no reachable cluster: is k3s running and KUBECONFIG set?" >&2; exit 1; }

if [ "${SKIP_ARGOCD}" = "0" ] && ! kubectl get ns "${ARGOCD_NAMESPACE}" >/dev/null 2>&1; then
  echo "== installing Argo CD (${ARGOCD_VERSION}) into ${ARGOCD_NAMESPACE}"
  kubectl create namespace "${ARGOCD_NAMESPACE}"
  kubectl apply -n "${ARGOCD_NAMESPACE}" -f \
    "https://raw.githubusercontent.com/argoproj/argo-cd/${ARGOCD_VERSION}/manifests/install.yaml"
else
  echo "== Argo CD namespace '${ARGOCD_NAMESPACE}' already exists, not reinstalling"
fi

echo "== waiting for argocd-server to be ready"
kubectl -n "${ARGOCD_NAMESPACE}" rollout status deploy/argocd-server --timeout=300s

echo "== applying the app-of-apps (this is the one command)"
kubectl apply -f "${REPO_ROOT}/deploy/argocd/app-of-apps.yaml"

cat <<'EOF'

== done. Argo CD now installs the rest.

Watch it converge (~2-4 minutes on a cold cluster):

  kubectl -n argocd get application otel-lab -w

Then, once all rows are Synced/Healthy:

  make smoke          # prove telemetry reaches prometheus, loki and tempo
  make ui             # port-forward grafana, prometheus, tempo, loki

Grafana: http://localhost:3000  (admin / admin)
Everything runs in the single namespace `otel-lab`.
EOF
