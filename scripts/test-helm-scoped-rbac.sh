#!/usr/bin/env bash
# Render checks for the RBAC objects of the secrets-operator chart in each scoping mode.
set -euo pipefail

CHART="${1:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/helm-charts/secrets-operator}"
CLUSTER_RBAC='^kind: ClusterRole(Binding)?$'
METRICS_AUTH_ROLE='^  name: .*-metrics-auth-role$'
failed=0

# check <description> <expected count> <pattern> <helm args...>
check() {
  local desc=$1 want=$2 pattern=$3 rendered got
  shift 3
  if ! rendered=$(helm template test "$CHART" --namespace team-a "$@"); then
    echo "FAIL: $desc (helm could not render the chart)"
    failed=1
    return
  fi
  got=$(grep -cE "$pattern" <<< "$rendered" || true)
  if [ "$got" -eq "$want" ]; then
    echo "ok: $desc"
  else
    echo "FAIL: $desc (want $want, got $got)"
    failed=1
  fi
}

check "unscoped: cluster-scoped RBAC" 5 "$CLUSTER_RBAC"
check "scopedNamespace + scopedRBAC: no cluster-scoped RBAC" 0 "$CLUSTER_RBAC" --set scopedRBAC=true --set scopedNamespace=team-a
check "scopedNamespace + scopedRBAC: metrics-auth Role kept" 1 "$METRICS_AUTH_ROLE" --set scopedRBAC=true --set scopedNamespace=team-a
check "scopedNamespace only: cluster-scoped RBAC without metrics-reader" 4 "$CLUSTER_RBAC" --set scopedNamespace=team-a
check "scopedNamespaces list + scopedRBAC: no cluster-scoped RBAC" 0 "$CLUSTER_RBAC" --set scopedRBAC=true --set "scopedNamespaces={team-a,team-b}"
check "scopedNamespaces list + scopedRBAC: no metrics-auth Role" 0 "$METRICS_AUTH_ROLE" --set scopedRBAC=true --set "scopedNamespaces={team-a,team-b}"
check "scopedNamespaces string + scopedRBAC: no cluster-scoped RBAC" 0 "$CLUSTER_RBAC" --set scopedRBAC=true --set 'scopedNamespaces=team-a\,team-b'
check "both fields + scopedRBAC: no cluster-scoped RBAC" 0 "$CLUSTER_RBAC" --set scopedRBAC=true --set scopedNamespace=old --set "scopedNamespaces={team-a}"
check "scopedNamespaces only: cluster-scoped RBAC without metrics-reader" 4 "$CLUSTER_RBAC" --set "scopedNamespaces={team-a}"

exit "$failed"
