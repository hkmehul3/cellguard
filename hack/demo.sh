#!/usr/bin/env bash
# Guided demo of self-healing and cell-by-cell rollout.
# Prereqs: `make cells-up` and `make build`. Set AUTO=1 to skip the pauses.
set -euo pipefail
cd "$(dirname "$0")/.."

CELLS=${CELLS:-"cell-1 cell-2"}
CONTEXTS=$(for c in $CELLS; do printf 'kind-%s,' "$c"; done | sed 's/,$//')
FIRST="kind-$(echo "$CELLS" | awk '{print $1}')"
CELLCTL="bin/cellctl"
APP=web
GOOD_V1=nginx:1.26-alpine
GOOD_V2=nginx:1.27-alpine
BAD=nginx:0.0.0-does-not-exist

bold() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
run()  { printf '\033[2m$ %s\033[0m\n' "$*"; "$@"; }
pause() { [[ "${AUTO:-}" == 1 ]] || read -rp "   (enter to continue) " _; }
status() { run "$CELLCTL" status --name "$APP" --contexts "$CONTEXTS"; }
wait_phase() { # context phase
  kubectl --context "$1" wait cellapp/$APP --for=jsonpath='{.status.phase}'="$2" --timeout=180s >/dev/null
}

bold "0. Deploy $APP ($GOOD_V1) into every cell"
for c in $CELLS; do
  run kubectl --context "kind-$c" apply -f config/samples/web.yaml
done
for c in $CELLS; do wait_phase "kind-$c" Healthy; done
status
pause

bold "1. Self-healing: delete the Deployment in $FIRST"
run kubectl --context "$FIRST" delete deployment $APP
sleep 3
run kubectl --context "$FIRST" get deployment $APP
echo "   -> recreated by the operator (note the AGE)"
pause

bold "2. Drift correction: scale the Deployment to 5 by hand"
run kubectl --context "$FIRST" scale deployment $APP --replicas=5
sleep 3
run kubectl --context "$FIRST" get deployment $APP -o jsonpath='{.spec.replicas}{"\n"}'
echo "   -> reverted to spec.replicas"
wait_phase "$FIRST" Healthy
pause

bold "3. Cell-by-cell rollout of a good image ($GOOD_V2)"
run "$CELLCTL" rollout --name $APP --image $GOOD_V2 --contexts "$CONTEXTS"
status
pause

bold "4. Cell-by-cell rollout of a broken image ($BAD)"
run "$CELLCTL" rollout --name $APP --image $BAD --contexts "$CONTEXTS" || true
status
run kubectl --context "$FIRST" get events --field-selector reason=AutoRollback
echo "   -> first cell rolled itself back; the other cells never saw the bad image"
pause

bold "5. Recover by rolling out a good image again"
run "$CELLCTL" rollout --name $APP --image $GOOD_V2 --contexts "$CONTEXTS"
status
pause

bold "6. Control-plane failover: kill the operator's leader in $FIRST"
LEASE=cellguard.cells.cellguard.dev
holder() { kubectl --context "$FIRST" -n cellguard-system get lease $LEASE -o jsonpath='{.spec.holderIdentity}' | cut -d_ -f1; }
LEADER=$(holder)
echo "   current leader: $LEADER"
run kubectl --context "$FIRST" -n cellguard-system delete pod "$LEADER" --wait=false
for _ in $(seq 1 30); do
  NEW=$(holder)
  [[ -n "$NEW" && "$NEW" != "$LEADER" ]] && break
  sleep 1
done
echo "   new leader: $NEW"
run kubectl --context "$FIRST" delete deployment $APP
sleep 3
run kubectl --context "$FIRST" get deployment $APP
echo "   -> the standby replica took over and is still healing the cell"

bold "done. Tear down with: make cells-down"
