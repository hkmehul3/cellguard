package lint

import (
	"encoding/json"
	"strings"
	"testing"
)

const cleanManifest = `
apiVersion: cells.cellguard.dev/v1alpha1
kind: CellApp
metadata:
  name: checkout
  namespace: commerce
spec:
  image: ghcr.io/org/checkout:v2.4.1
  replicas: 3
  port: 8080
  autoRollback: true
  restartThreshold: 3
  sloGate:
    maxErrorRate: 0.01
    maxP99LatencyMs: 180
    minSamples: 100
`

const unsafeMultiDoc = `
apiVersion: cells.cellguard.dev/v1alpha1
kind: CellApp
metadata:
  name: payments
  namespace: prod
spec:
  image: ghcr.io/org/payments:latest
  replicas: 1
  port: 70000
  autoRollback: false
  restartThreshold: 12
  sloGate:
    maxErrorRate: 1.5
    maxP99LatencyMs: -5
    minSamples: 2
---
apiVersion: cells.cellguard.dev/v1alpha1
kind: CellApp
metadata:
  name: payments
  namespace: prod
spec:
  image: ghcr.io/org/payments@sha256:abcdef1234567890
  replicas: 2
  port: 8080
`

func TestCheckCleanManifest(t *testing.T) {
	docs := ParseYAML("checkout.yaml", cleanManifest)
	if len(docs) != 1 {
		t.Fatalf("parsed %d docs, want 1", len(docs))
	}
	findings := Check(docs, Options{Strict: true})
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings on clean manifest, got %+v", findings)
	}
}

func TestCheckAllRulesAndSARIF(t *testing.T) {
	docs := ParseYAML("unsafe.yaml", unsafeMultiDoc)
	if len(docs) != 2 {
		t.Fatalf("parsed %d docs, want 2", len(docs))
	}

	findings := Check(docs, Options{Strict: false})
	if !HasErrors(findings) {
		t.Fatalf("expected error-level findings")
	}

	gotRules := map[string]Severity{}
	for _, f := range findings {
		gotRules[f.RuleID] = f.Severity
	}

	expected := []string{"CG001", "CG002", "CG003", "CG004", "CG005", "CG006", "CG007"}
	for _, rule := range expected {
		if _, ok := gotRules[rule]; !ok {
			t.Errorf("expected rule %s to fire; got rules %v", rule, gotRules)
		}
	}
	if gotRules["CG003"] != SeverityWarning {
		t.Errorf("CG003 severity = %s in non-strict mode, want warning", gotRules["CG003"])
	}

	// Strict mode promotes warnings (CG003, CG005) to errors
	strictFindings := Check(docs, Options{Strict: true})
	for _, f := range strictFindings {
		if f.RuleID == "CG003" && f.Severity != SeverityError {
			t.Errorf("CG003 in strict mode = %s, want error", f.Severity)
		}
	}

	// Verify SARIF v2.1.0 output parses cleanly
	sarifBytes, err := FormatSARIF(findings)
	if err != nil {
		t.Fatalf("FormatSARIF error: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(sarifBytes, &parsed); err != nil {
		t.Fatalf("invalid SARIF JSON: %v", err)
	}
	if parsed["version"] != "2.1.0" {
		t.Errorf("SARIF version = %v, want 2.1.0", parsed["version"])
	}
	if !strings.Contains(string(sarifBytes), "CG001") {
		t.Errorf("SARIF output missing CG001")
	}
}

func TestBreakGlassWaiverAllowsAutoRollbackFalse(t *testing.T) {
	manifest := `
apiVersion: cells.cellguard.dev/v1alpha1
kind: CellApp
metadata:
  name: migrator
  annotations:
    cellguard.dev/rollback-waiver: "one-shot schema backfill"
spec:
  image: ghcr.io/org/migrator:v1.0.0
  replicas: 2
  port: 8080
  autoRollback: false
`
	docs := ParseYAML("migrator.yaml", manifest)
	findings := Check(docs, Options{Strict: true})
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings with valid waiver, got %+v", findings)
	}
}

func BenchmarkCheck(b *testing.B) {
	docs := ParseYAML("checkout.yaml", cleanManifest)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Check(docs, Options{Strict: true})
	}
}
