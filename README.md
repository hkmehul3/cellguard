# cellguard

A Kubernetes operator, written in Go with kubebuilder and controller-runtime, that keeps applications running in **independent cells** and **heals them without a human**.

Each cell is its own Kubernetes cluster with its own control plane and its own copy of the operator. A `CellApp` custom resource describes the app. The operator converges a Deployment and Service onto it, reverts manual drift, recreates deleted objects, and automatically rolls back an image that starts crash-looping or fails to pull. `cellctl` rolls a release out **one cell at a time** and stops at the first cell that rejects it, so a bad release only ever reaches one cell.

```
                    cellctl rollout --image v2
                 ┌──────────────┴───────────────┐
                 │ 1. patch cell-1, wait Healthy │ 2. only then patch cell-2
                 ▼                               ▼
   ┌──────────── kind-cell-1 ────────────┐   ┌──────────── kind-cell-2 ────────────┐
   │ kube-apiserver / etcd               │   │ kube-apiserver / etcd               │
   │                                     │   │                                     │
   │ cellguard (2 replicas, 1 leader)    │   │ cellguard (2 replicas, 1 leader)    │
   │   watch CellApp, Deployment,        │   │                                     │
   │         Service, Pod                │   │         (fully independent)         │
   │   observe -> decide -> record -> act│   │                                     │
   │                                     │   │                                     │
   │ CellApp/web ─owns─> Deployment/web  │   │ CellApp/web ─owns─> Deployment/web  │
   │             └owns─> Service/web     │   │             └owns─> Service/web     │
   └─────────────────────────────────────┘   └─────────────────────────────────────┘
```

## What it handles

| Failure | What cellguard does |
|---|---|
| Someone deletes the Deployment or Service | Recreated on the next reconcile (owner-reference watch) |
| Someone scales or edits the Deployment by hand | Reverted to the CellApp spec (drift correction) |
| New image crash-loops, can't be pulled, or keeps restarting | Rolled back to the last image that reached full readiness; the bad image is **quarantined** until `spec.image` changes, so it can't flap back |
| A cell rejects a release | `cellctl rollout` halts; later cells are never touched |
| The operator's leader pod dies | Standby replica takes the lease (leader election) and continues; all state lives in `CellApp.status`, so nothing is lost |
| First deploy is broken, or auto-rollback is off | Marked `Degraded` with a clear condition message instead of guessing |

## Quick start

Prereqs: Go 1.23+, Docker, [kind](https://kind.sigs.k8s.io/), kubectl.

```bash
make tidy          # resolve Go dependencies, creates go.sum
make test-unit     # self-healing policy tests, no cluster needed
make test          # + envtest integration tests (real kube-apiserver + etcd)

make cells-up      # two kind clusters (cell-1, cell-2) with the operator in each
make demo          # guided walkthrough of every scenario above
make cells-down
```

Manual use:

```bash
kubectl --context kind-cell-1 apply -f config/samples/web.yaml
kubectl --context kind-cell-1 get cellapps
#  NAME  CELL    PHASE    SERVING            READY  ROLLBACKS
#  web   cell-1  Healthy  nginx:1.26-alpine  2      0

bin/cellctl rollout --name web --image nginx:1.27-alpine --contexts kind-cell-1,kind-cell-2
bin/cellctl status  --name web --contexts kind-cell-1,kind-cell-2
```

## The API

```yaml
apiVersion: cells.cellguard.dev/v1alpha1
kind: CellApp
metadata:
  name: web
spec:
  image: nginx:1.27-alpine
  replicas: 2            # default 2
  port: 80               # default 8080; used for the Service and a TCP readiness probe
  autoRollback: true     # default true
  restartThreshold: 3    # restarts that mark a not-ready pod as failing
status:
  cell: cell-1
  phase: Healthy         # Progressing | Healthy | Degraded | RolledBack
  servingImage: nginx:1.27-alpine
  lastHealthyImage: nginx:1.27-alpine
  quarantinedImage: ""
  readyReplicas: 2
  rollbacks: 0
  conditions: [{type: Ready, status: "True", reason: AllReplicasReady}]
```

## Design notes

- **Level-triggered reconcile.** Every pass reads the current state and computes the full desired state. It never depends on which event fired, so missed or duplicated events are harmless.
- **Policy separate from plumbing.** All rollback rules live in `internal/heal`, a pure-Go package with no Kubernetes imports. The controller only observes the cluster, calls `heal.Decide`, and applies the result. The rules are covered by table tests, including a test that feeds each decision back in to prove a rollback happens exactly once and then stays stable.
- **Record the decision before acting on it.** The status (including the quarantine) is written *before* the Deployment is changed. If the operator crashes between the two steps, the next reconcile reads the quarantine and finishes the rollback instead of redeploying the bad image.
- **Quarantine instead of blind revert.** A rolled-back image stays blocked until someone changes `spec.image`. Without this, the controller would oscillate between the spec and the last healthy image.
- **Only count pods on the serving image.** Pods from the previous revision are still draining during a rollout and say nothing about the new image's health.
- **No-op when converged.** Owned objects are mutated field by field (preserving server defaults), so a converged cell issues zero writes. CellApp watches use `GenerationChangedPredicate`, so the operator's own status writes don't wake it up.
- **Bounded cache.** The pod informer is scoped by label selector to pods owned by a CellApp, rather than caching every pod in the cluster.
- **Cell isolation.** Cells share nothing: no shared control plane, no shared operator, no cross-cell calls from the operator. `cellctl` is the only component that knows about more than one cell, and it only patches specs and reads status.

## Developer Release Infrastructure (v2.0)

- **Automated Canary SLO Gating (`internal/slo` + `internal/heal`):** Evaluates golden signals (5xx error rate, error-budget burn rate, absolute p99 ceiling, relative canary-vs-baseline p99 delta, and minimum statistical sample floor) so silent regressions that still pass TCP readiness probes trigger automatic `SLORollback` and image quarantine (`1.66 µs/op`, 4 allocs/op).
- **Pre-Flight Release Policy Linter CLI (`cmd/celllint` + `internal/lint`):** Zero-dependency static analyzer checking 7 release-safety rules (`CG001`–`CG007`: pinned image tags/digests, valid ports, HA replicas, break-glass rollback waivers, crash-loop thresholds, SLO bounds, duplicate bundle detection) with `text`, `json`, and **SARIF v2.1.0** CI output (`223 ns/op`, 1 alloc/op).
- **Prometheus Release Telemetry (`internal/metrics`):** Race-free (`go test -race` verified across 32 concurrent goroutines) exporter serving `cellguard_rollbacks_total`, `cellguard_slo_evaluations_total`, `cellguard_quarantined_info`, and `cellguard_reconcile_duration_ms` histograms.

```bash
go test -race -bench=. -benchmem ./internal/heal/... ./internal/slo/... ./internal/lint/... ./internal/metrics/...
go run ./cmd/celllint --strict --format sarif config/samples/web.yaml
```

## Layout

```
api/v1alpha1/            CellApp types (kubebuilder markers generate CRD + RBAC)
internal/heal/           Self-healing & SLO-rollback policy: pure Go, table-tested
internal/slo/            Canary SLO gate analyzer (burn rate, p99 delta, sample floor)
internal/lint/           Static release manifest linter (CG001–CG007 + SARIF v2.1.0)
internal/metrics/        Concurrency-safe Prometheus exposition registry
internal/controller/     Reconciler + envtest integration tests
cmd/manager/             Operator entrypoint (leader election, health probes, metrics)
cmd/cellctl/             Multi-cell status and progressive rollout CLI
cmd/celllint/            Zero-dependency CI/presubmit manifest linter CLI
config/                  CRD, RBAC, operator Deployment, sample CellApp
hack/                    kind cell setup and the guided demo
```

## Limitations and next steps

- Cells here are local kind clusters. Next step: run one cell on EKS and one on GKE, provisioned with Terraform.
- There's no global traffic router yet. A cell-aware ingress layer that drains a cell while it's degraded would complete the cell-based model.
