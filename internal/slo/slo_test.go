package slo

import (
	"strings"
	"testing"
)

func TestEvaluate(t *testing.T) {
	policy := DefaultPolicy()

	tests := []struct {
		name        string
		snap        Snapshot
		wantVerdict Verdict
		wantSubstr  string
	}{
		{
			name: "healthy canary passes all gates",
			snap: Snapshot{
				RequestsTotal:        1000,
				ErrorsTotal:          3, // 0.3%
				P99LatencyMs:         110,
				BaselineP99LatencyMs: 100, // +10% <= 25%
			},
			wantVerdict: VerdictPass,
			wantSubstr:  "SLO gate passed",
		},
		{
			name: "insufficient samples holds promotion without false rollback",
			snap: Snapshot{
				RequestsTotal: 25,
				ErrorsTotal:   5,
				P99LatencyMs:  900,
			},
			wantVerdict: VerdictInsufficientData,
			wantSubstr:  "waiting for telemetry: 25/100",
		},
		{
			name: "5xx error rate breach triggers fail",
			snap: Snapshot{
				RequestsTotal: 500,
				ErrorsTotal:   15, // 3.0% > 1.0% AND burn rate 3.0x >= 2.0x
				P99LatencyMs:  90,
			},
			wantVerdict: VerdictFail,
			wantSubstr:  "burn rate",
		},
		{
			name: "absolute p99 latency ceiling breach triggers fail",
			snap: Snapshot{
				RequestsTotal: 500,
				ErrorsTotal:   0,
				P99LatencyMs:  320,
			},
			wantVerdict: VerdictFail,
			wantSubstr:  "exceeds ceiling 250.0ms",
		},
		{
			name: "relative canary p99 regression catches silent slowdown below ceiling",
			snap: Snapshot{
				RequestsTotal:        500,
				ErrorsTotal:          1,
				P99LatencyMs:         140, // below 250ms ceiling, but +40% vs 100ms baseline
				BaselineP99LatencyMs: 100,
			},
			wantVerdict: VerdictFail,
			wantSubstr:  "p99 regressed +40.0%",
		},
		{
			name: "corrupt negative or impossible counts fail closed",
			snap: Snapshot{
				RequestsTotal: 50,
				ErrorsTotal:   60,
			},
			wantVerdict: VerdictFail,
			wantSubstr:  "invalid metric sample counts",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(policy, tc.snap)
			if got.Verdict != tc.wantVerdict {
				t.Fatalf("Verdict = %s, want %s (summary: %s)", got.Verdict, tc.wantVerdict, got.Summary)
			}
			if !strings.Contains(got.Summary, tc.wantSubstr) {
				t.Errorf("Summary %q missing %q", got.Summary, tc.wantSubstr)
			}
		})
	}
}

func BenchmarkEvaluate(b *testing.B) {
	p := DefaultPolicy()
	s := Snapshot{
		RequestsTotal:        2500,
		ErrorsTotal:          5,
		P99LatencyMs:         118.4,
		BaselineP99LatencyMs: 105.0,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Evaluate(p, s)
	}
}
