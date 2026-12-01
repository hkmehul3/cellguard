// Package slo implements automated canary SLO gate analysis for CellGuard.
//
// It evaluates golden signals (error rate, p99 latency, error-budget burn rate,
// and relative canary-vs-baseline regression) so bad releases that still pass
// container readiness probes are caught, rolled back, and quarantined before
// promotion to the next cell.
package slo

import (
	"fmt"
	"math"
	"strings"
)

// Verdict is the outcome of an automated canary SLO evaluation.
type Verdict string

const (
	VerdictPass             Verdict = "Pass"
	VerdictFail             Verdict = "Fail"
	VerdictInsufficientData Verdict = "InsufficientData"
)

// Policy defines the SLO thresholds a canary cell must satisfy before
// promotion to subsequent cells.
type Policy struct {
	// MaxErrorRate is the upper bound on 5xx/failure ratio in [0, 1] (e.g. 0.01 = 1%).
	MaxErrorRate float64
	// MaxP99LatencyMs is the absolute upper bound on p99 latency in milliseconds.
	MaxP99LatencyMs float64
	// MinSamples is the minimum request volume required before failing or passing a gate.
	MinSamples int64
	// MaxBurnRate fails fast when (observed_error_rate / MaxErrorRate) >= MaxBurnRate.
	MaxBurnRate float64
	// CanaryMaxDeltaRatio caps relative p99 latency regression vs. baseline
	// (e.g., 0.25 fails if canary p99 exceeds baseline p99 by >25%).
	CanaryMaxDeltaRatio float64
}

// DefaultPolicy returns conservative production canary SLO thresholds.
func DefaultPolicy() Policy {
	return Policy{
		MaxErrorRate:        0.01,  // 1% error budget ceiling
		MaxP99LatencyMs:     250.0, // 250 ms p99 ceiling
		MinSamples:          100,
		MaxBurnRate:         2.0,
		CanaryMaxDeltaRatio: 0.25, // +25% p99 regression vs baseline
	}
}

// Snapshot holds observed golden-signal metrics for one canary window.
type Snapshot struct {
	RequestsTotal        int64
	ErrorsTotal          int64
	P99LatencyMs         float64
	BaselineErrorRate    float64
	BaselineP99LatencyMs float64
}

// Result contains the SLO verdict, computed metrics, and human-readable reasons.
type Result struct {
	Verdict      Verdict
	ErrorRate    float64
	BurnRate     float64
	P99LatencyMs float64
	Violations   []string
	Summary      string
}

// Evaluate checks a metric Snapshot against an SLO Policy.
func Evaluate(p Policy, s Snapshot) Result {
	res := Result{
		Verdict:      VerdictPass,
		P99LatencyMs: s.P99LatencyMs,
	}

	if s.RequestsTotal < 0 || s.ErrorsTotal < 0 || s.ErrorsTotal > s.RequestsTotal {
		res.Verdict = VerdictFail
		res.Violations = append(res.Violations, "invalid metric sample counts")
		res.Summary = "SLO gate failed: invalid metric sample counts"
		return res
	}

	if s.RequestsTotal > 0 {
		res.ErrorRate = float64(s.ErrorsTotal) / float64(s.RequestsTotal)
	}
	if p.MaxErrorRate > 0 {
		res.BurnRate = res.ErrorRate / p.MaxErrorRate
	}

	minSamples := p.MinSamples
	if minSamples <= 0 {
		minSamples = 1
	}
	if s.RequestsTotal < minSamples {
		res.Verdict = VerdictInsufficientData
		res.Summary = fmt.Sprintf("waiting for telemetry: %d/%d samples observed", s.RequestsTotal, minSamples)
		return res
	}

	if p.MaxErrorRate > 0 && res.ErrorRate > p.MaxErrorRate {
		res.Violations = append(res.Violations,
			fmt.Sprintf("error rate %.2f%% exceeds ceiling %.2f%%", res.ErrorRate*100, p.MaxErrorRate*100))
	}

	if p.MaxBurnRate > 0 && p.MaxErrorRate > 0 && res.BurnRate >= p.MaxBurnRate {
		res.Violations = append(res.Violations,
			fmt.Sprintf("error-budget burn rate %.2fx >= %.2fx", res.BurnRate, p.MaxBurnRate))
	}

	if p.MaxP99LatencyMs > 0 && s.P99LatencyMs > p.MaxP99LatencyMs {
		res.Violations = append(res.Violations,
			fmt.Sprintf("p99 latency %.1fms exceeds ceiling %.1fms", s.P99LatencyMs, p.MaxP99LatencyMs))
	}

	if p.CanaryMaxDeltaRatio > 0 && s.BaselineP99LatencyMs > 0 {
		limit := s.BaselineP99LatencyMs * (1.0 + p.CanaryMaxDeltaRatio)
		if s.P99LatencyMs > limit+1e-9 {
			deltaPct := ((s.P99LatencyMs - s.BaselineP99LatencyMs) / s.BaselineP99LatencyMs) * 100.0
			res.Violations = append(res.Violations,
				fmt.Sprintf("p99 regressed +%.1f%% vs baseline %.1fms (cap +%.0f%%)",
					math.Round(deltaPct*10)/10, s.BaselineP99LatencyMs, p.CanaryMaxDeltaRatio*100))
		}
	}

	if len(res.Violations) > 0 {
		res.Verdict = VerdictFail
		res.Summary = "SLO gate failed: " + strings.Join(res.Violations, "; ")
		return res
	}

	res.Summary = fmt.Sprintf("SLO gate passed (err=%.2f%%, p99=%.1fms, n=%d)",
		res.ErrorRate*100, s.P99LatencyMs, s.RequestsTotal)
	return res
}
