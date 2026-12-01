// Package metrics provides a zero-dependency, concurrency-safe Prometheus
// exposition registry for CellGuard rollbacks, SLO gate verdicts, and
// reconcile latency histograms.
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
)

var latencyBucketsMs = []float64{0.5, 1, 2.5, 5, 10, 25, 50, 100, 250, 500}

type rollbackKey struct {
	cell, app, reason string
}

type sloKey struct {
	cell, app, verdict string
}

type cellAppKey struct {
	cell, app string
}

// Registry tracks operational release counters and reconcile histograms.
type Registry struct {
	mu          sync.RWMutex
	rollbacks   map[rollbackKey]uint64
	sloEvals    map[sloKey]uint64
	quarantined map[cellAppKey]string
	histBuckets map[string][]uint64
	histSum     map[string]float64
	histCount   map[string]uint64
}

// NewRegistry returns an initialized Registry.
func NewRegistry() *Registry {
	return &Registry{
		rollbacks:   make(map[rollbackKey]uint64),
		sloEvals:    make(map[sloKey]uint64),
		quarantined: make(map[cellAppKey]string),
		histBuckets: make(map[string][]uint64),
		histSum:     make(map[string]float64),
		histCount:   make(map[string]uint64),
	}
}

// RecordRollback increments cellguard_rollbacks_total for a cell/app/reason.
func (r *Registry) RecordRollback(cell, app, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rollbacks[rollbackKey{cell: cell, app: app, reason: reason}]++
}

// RecordSLOEvaluation increments cellguard_slo_evaluations_total.
func (r *Registry) RecordSLOEvaluation(cell, app, verdict string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sloEvals[sloKey{cell: cell, app: app, verdict: verdict}]++
}

// SetQuarantined records or clears the currently quarantined image for a CellApp.
func (r *Registry) SetQuarantined(cell, app, image string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := cellAppKey{cell: cell, app: app}
	if image == "" {
		delete(r.quarantined, key)
		return
	}
	r.quarantined[key] = image
}

// ObserveReconcile records one reconcile loop duration in milliseconds.
func (r *Registry) ObserveReconcile(cell string, durationMs float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.histBuckets[cell]
	if !ok {
		b = make([]uint64, len(latencyBucketsMs)+1)
		r.histBuckets[cell] = b
	}
	for i, upper := range latencyBucketsMs {
		if durationMs <= upper {
			b[i]++
		}
	}
	b[len(latencyBucketsMs)]++
	r.histSum[cell] += durationMs
	r.histCount[cell]++
}

// Render formats all metrics in standard Prometheus text exposition format (v0.0.4).
func (r *Registry) Render() string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var sb strings.Builder

	sb.WriteString("# HELP cellguard_rollbacks_total Total automatic rollbacks triggered by CellGuard.\n")
	sb.WriteString("# TYPE cellguard_rollbacks_total counter\n")
	rbKeys := make([]rollbackKey, 0, len(r.rollbacks))
	for k := range r.rollbacks {
		rbKeys = append(rbKeys, k)
	}
	sort.Slice(rbKeys, func(i, j int) bool {
		if rbKeys[i].cell != rbKeys[j].cell {
			return rbKeys[i].cell < rbKeys[j].cell
		}
		if rbKeys[i].app != rbKeys[j].app {
			return rbKeys[i].app < rbKeys[j].app
		}
		return rbKeys[i].reason < rbKeys[j].reason
	})
	for _, k := range rbKeys {
		fmt.Fprintf(&sb, "cellguard_rollbacks_total{cell=%q,app=%q,reason=%q} %d\n",
			k.cell, k.app, k.reason, r.rollbacks[k])
	}

	sb.WriteString("# HELP cellguard_slo_evaluations_total Canary SLO gate evaluations by outcome.\n")
	sb.WriteString("# TYPE cellguard_slo_evaluations_total counter\n")
	sloKeys := make([]sloKey, 0, len(r.sloEvals))
	for k := range r.sloEvals {
		sloKeys = append(sloKeys, k)
	}
	sort.Slice(sloKeys, func(i, j int) bool {
		if sloKeys[i].cell != sloKeys[j].cell {
			return sloKeys[i].cell < sloKeys[j].cell
		}
		if sloKeys[i].app != sloKeys[j].app {
			return sloKeys[i].app < sloKeys[j].app
		}
		return sloKeys[i].verdict < sloKeys[j].verdict
	})
	for _, k := range sloKeys {
		fmt.Fprintf(&sb, "cellguard_slo_evaluations_total{cell=%q,app=%q,verdict=%q} %d\n",
			k.cell, k.app, k.verdict, r.sloEvals[k])
	}

	sb.WriteString("# HELP cellguard_quarantined_info Active quarantined images per cell/app.\n")
	sb.WriteString("# TYPE cellguard_quarantined_info gauge\n")
	qKeys := make([]cellAppKey, 0, len(r.quarantined))
	for k := range r.quarantined {
		qKeys = append(qKeys, k)
	}
	sort.Slice(qKeys, func(i, j int) bool {
		if qKeys[i].cell != qKeys[j].cell {
			return qKeys[i].cell < qKeys[j].cell
		}
		return qKeys[i].app < qKeys[j].app
	})
	for _, k := range qKeys {
		fmt.Fprintf(&sb, "cellguard_quarantined_info{cell=%q,app=%q,image=%q} 1\n",
			k.cell, k.app, r.quarantined[k])
	}

	sb.WriteString("# HELP cellguard_reconcile_duration_ms Reconcile loop duration histogram in milliseconds.\n")
	sb.WriteString("# TYPE cellguard_reconcile_duration_ms histogram\n")
	cells := make([]string, 0, len(r.histBuckets))
	for c := range r.histBuckets {
		cells = append(cells, c)
	}
	sort.Strings(cells)
	for _, c := range cells {
		b := r.histBuckets[c]
		for i, upper := range latencyBucketsMs {
			fmt.Fprintf(&sb, "cellguard_reconcile_duration_ms_bucket{cell=%q,le=\"%g\"} %d\n", c, upper, b[i])
		}
		fmt.Fprintf(&sb, "cellguard_reconcile_duration_ms_bucket{cell=%q,le=\"+Inf\"} %d\n", c, b[len(latencyBucketsMs)])
		fmt.Fprintf(&sb, "cellguard_reconcile_duration_ms_sum{cell=%q} %.3f\n", c, r.histSum[c])
		fmt.Fprintf(&sb, "cellguard_reconcile_duration_ms_count{cell=%q} %d\n", c, r.histCount[c])
	}

	return sb.String()
}

// Handler returns an http.Handler serving Prometheus metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(r.Render()))
	})
}
