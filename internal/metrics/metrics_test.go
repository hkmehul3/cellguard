package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestRegistryRenderAndConcurrentSafety(t *testing.T) {
	reg := NewRegistry()

	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				reg.RecordRollback("cell-1", "checkout", "SLORollback")
				reg.RecordSLOEvaluation("cell-1", "checkout", "Fail")
				reg.ObserveReconcile("cell-1", 4.2)
				reg.SetQuarantined("cell-1", "checkout", "checkout:v2.1.0")
			}
		}(g)
	}
	wg.Wait()

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	checks := []string{
		`cellguard_rollbacks_total{cell="cell-1",app="checkout",reason="SLORollback"} 1600`,
		`cellguard_slo_evaluations_total{cell="cell-1",app="checkout",verdict="Fail"} 1600`,
		`cellguard_quarantined_info{cell="cell-1",app="checkout",image="checkout:v2.1.0"} 1`,
		`cellguard_reconcile_duration_ms_bucket{cell="cell-1",le="5"} 1600`,
		`cellguard_reconcile_duration_ms_count{cell="cell-1"} 1600`,
	}
	for _, want := range checks {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\nfull output:\n%s", want, body)
		}
	}

	// Clearing quarantine removes the gauge series cleanly
	reg.SetQuarantined("cell-1", "checkout", "")
	if strings.Contains(reg.Render(), "cellguard_quarantined_info{") {
		t.Errorf("expected quarantined gauge to be removed after clear")
	}
}
