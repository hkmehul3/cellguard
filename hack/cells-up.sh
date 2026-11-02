#!/usr/bin/env bash
# Creates one kind cluster per cell and installs an independent cellguard
# operator into each. Cells share nothing: separate control planes, separate
# operators, separate state.
set -euo pipefail

CELLS=${CELLS:-"cell-1 cell-2"}
IMG=${IMG:-cellguard:dev}
cd "$(dirname "$0")/.."

for tool in docker kind kubectl; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 1; }
done

echo ">> building operator image $IMG"
docker build -t "$IMG" .

for cell in $CELLS; do
  ctx="kind-$cell"
  if ! kind get clusters | grep -qx "$cell"; then
    echo ">> creating cell $cell"
    kind create cluster --name "$cell" --wait 90s
  fi

  echo ">> loading image into $cell"
  kind load docker-image "$IMG" --name "$cell"

  echo ">> installing operator into $cell"
  kubectl --context "$ctx" apply -f config/crd/bases
  kubectl --context "$ctx" wait --for condition=established --timeout=60s crd/cellapps.cells.cellguard.dev
  kubectl --context "$ctx" apply -f config/rbac
  sed -e "s|__CELL_NAME__|$cell|g" -e "s|__IMG__|$IMG|g" config/manager/manager.yaml \
    | kubectl --context "$ctx" apply -f -
  # Pick up a rebuilt image on re-runs.
  kubectl --context "$ctx" -n cellguard-system rollout restart deploy/cellguard-controller >/dev/null
  kubectl --context "$ctx" -n cellguard-system rollout status deploy/cellguard-controller --timeout=120s
done

echo
echo "cells ready: $CELLS"
echo "next: kubectl --context kind-cell-1 apply -f config/samples/web.yaml   (or: make demo)"
