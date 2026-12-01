package heal

import (
	"testing"

	"github.com/hkmehul3/cellguard/internal/slo"
)

func ready(img string) PodHealth { return PodHealth{Image: img, Ready: true} }
func crashing(img string) PodHealth {
	return PodHealth{Image: img, Waiting: "CrashLoopBackOff", Restarts: 5}
}
func pulling(img string) PodHealth  { return PodHealth{Image: img, Waiting: "ImagePullBackOff"} }
func starting(img string) PodHealth { return PodHealth{Image: img, Waiting: "ContainerCreating"} }

func base() Observation {
	return Observation{DesiredReplicas: 2, RestartThreshold: 3, AutoRollback: true}
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name string
		mod  func(*Observation)
		want Decision // only non-zero fields that we assert on are compared
	}{
		{
			name: "first rollout becomes healthy and records last healthy image",
			mod: func(o *Observation) {
				o.SpecImage = "app:v1"
				o.Pods = []PodHealth{ready("app:v1"), ready("app:v1")}
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", Phase: PhaseHealthy, Action: ActionNone, ReadyReplicas: 2},
		},
		{
			name: "rollout in progress while pods start",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.Pods = []PodHealth{ready("app:v1"), ready("app:v1"), starting("app:v2")}
			},
			want: Decision{ServingImage: "app:v2", LastHealthyImage: "app:v1", Phase: PhaseProgressing, Action: ActionNone},
		},
		{
			name: "crashing new image is rolled back and quarantined",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.Pods = []PodHealth{ready("app:v1"), ready("app:v1"), crashing("app:v2")}
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", QuarantinedImage: "app:v2", Phase: PhaseRolledBack, Action: ActionRollback},
		},
		{
			name: "image that cannot be pulled is rolled back",
			mod: func(o *Observation) {
				o.SpecImage = "app:does-not-exist"
				o.LastHealthyImage = "app:v1"
				o.Pods = []PodHealth{ready("app:v1"), pulling("app:does-not-exist")}
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", QuarantinedImage: "app:does-not-exist", Phase: PhaseRolledBack, Action: ActionRollback},
		},
		{
			name: "quarantined image stays blocked and cell reports RolledBack once settled",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.QuarantinedImage = "app:v2"
				o.Pods = []PodHealth{ready("app:v1"), ready("app:v1")}
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", QuarantinedImage: "app:v2", Phase: PhaseRolledBack, Action: ActionNone, ReadyReplicas: 2},
		},
		{
			name: "new spec image lifts the quarantine",
			mod: func(o *Observation) {
				o.SpecImage = "app:v3"
				o.LastHealthyImage = "app:v1"
				o.QuarantinedImage = "app:v2"
				o.Pods = []PodHealth{ready("app:v1"), ready("app:v1")}
			},
			want: Decision{ServingImage: "app:v3", LastHealthyImage: "app:v1", QuarantinedImage: "", Phase: PhaseProgressing, Action: ActionNone},
		},
		{
			name: "failing first deploy has nothing to roll back to",
			mod: func(o *Observation) {
				o.SpecImage = "app:v1"
				o.Pods = []PodHealth{crashing("app:v1")}
			},
			want: Decision{ServingImage: "app:v1", Phase: PhaseDegraded, Action: ActionNone, FailingPods: 1},
		},
		{
			name: "auto-rollback disabled leaves the cell degraded",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.AutoRollback = false
				o.Pods = []PodHealth{crashing("app:v2")}
			},
			want: Decision{ServingImage: "app:v2", LastHealthyImage: "app:v1", Phase: PhaseDegraded, Action: ActionNone, FailingPods: 1},
		},
		{
			name: "last healthy image failing while quarantined does not loop",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.QuarantinedImage = "app:v2"
				o.Pods = []PodHealth{crashing("app:v1")}
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", QuarantinedImage: "app:v2", Phase: PhaseDegraded, Action: ActionNone, FailingPods: 1},
		},
		{
			name: "pods from the old revision are ignored",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.Pods = []PodHealth{crashing("app:v1"), ready("app:v2"), ready("app:v2")}
			},
			want: Decision{ServingImage: "app:v2", LastHealthyImage: "app:v2", Phase: PhaseHealthy, Action: ActionNone, ReadyReplicas: 2},
		},
		{
			name: "restart threshold marks a flapping pod as failing",
			mod: func(o *Observation) {
				o.SpecImage = "app:v2"
				o.LastHealthyImage = "app:v1"
				o.Pods = []PodHealth{{Image: "app:v2", Restarts: 3}}
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", QuarantinedImage: "app:v2", Phase: PhaseRolledBack, Action: ActionRollback},
		},
		{
			name: "scale to zero is healthy",
			mod: func(o *Observation) {
				o.SpecImage = "app:v1"
				o.DesiredReplicas = 0
			},
			want: Decision{ServingImage: "app:v1", LastHealthyImage: "app:v1", Phase: PhaseHealthy, Action: ActionNone},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := base()
			tc.mod(&o)
			got := Decide(o)
			if got.ServingImage != tc.want.ServingImage {
				t.Errorf("ServingImage = %q, want %q", got.ServingImage, tc.want.ServingImage)
			}
			if got.LastHealthyImage != tc.want.LastHealthyImage {
				t.Errorf("LastHealthyImage = %q, want %q", got.LastHealthyImage, tc.want.LastHealthyImage)
			}
			if got.QuarantinedImage != tc.want.QuarantinedImage {
				t.Errorf("QuarantinedImage = %q, want %q", got.QuarantinedImage, tc.want.QuarantinedImage)
			}
			if got.Phase != tc.want.Phase {
				t.Errorf("Phase = %q, want %q (%s)", got.Phase, tc.want.Phase, got.Message)
			}
			if got.Action != tc.want.Action {
				t.Errorf("Action = %q, want %q", got.Action, tc.want.Action)
			}
			if tc.want.ReadyReplicas != 0 && got.ReadyReplicas != tc.want.ReadyReplicas {
				t.Errorf("ReadyReplicas = %d, want %d", got.ReadyReplicas, tc.want.ReadyReplicas)
			}
			if tc.want.FailingPods != 0 && got.FailingPods != tc.want.FailingPods {
				t.Errorf("FailingPods = %d, want %d", got.FailingPods, tc.want.FailingPods)
			}
			if got.Reason == "" || got.Message == "" {
				t.Errorf("Reason/Message must be set, got %q / %q", got.Reason, got.Message)
			}
		})
	}
}

// Feeding each decision back in as the next observation must converge: one
// rollback, then a stable RolledBack state, never a second rollback.
func TestRollbackIsStableAcrossReconciles(t *testing.T) {
	o := base()
	o.SpecImage = "app:v2"
	o.LastHealthyImage = "app:v1"
	o.Pods = []PodHealth{crashing("app:v2")}

	rollbacks := 0
	for i := 0; i < 5; i++ {
		d := Decide(o)
		if d.Action == ActionRollback {
			rollbacks++
		}
		o.LastHealthyImage = d.LastHealthyImage
		o.QuarantinedImage = d.QuarantinedImage
		// After the rollback the Deployment converges on the healthy image.
		o.Pods = []PodHealth{ready(d.ServingImage), ready(d.ServingImage)}
	}
	if rollbacks != 1 {
		t.Fatalf("rollbacks = %d, want exactly 1", rollbacks)
	}
	if d := Decide(o); d.Phase != PhaseRolledBack || d.ServingImage != "app:v1" {
		t.Fatalf("settled state = %s on %s, want RolledBack on app:v1", d.Phase, d.ServingImage)
	}
}

func TestIsFailing(t *testing.T) {
	cases := []struct {
		p    PodHealth
		want bool
	}{
		{PodHealth{Waiting: "CrashLoopBackOff"}, true},
		{PodHealth{Waiting: "ErrImagePull"}, true},
		{PodHealth{Waiting: "ContainerCreating"}, false},
		{PodHealth{Restarts: 2}, false},
		{PodHealth{Restarts: 3}, true},
		{PodHealth{Restarts: 9, Ready: true}, false}, // recovered: restarts alone don't count
	}
	for _, c := range cases {
		if got := IsFailing(c.p, 3); got != c.want {
			t.Errorf("IsFailing(%+v) = %v, want %v", c.p, got, c.want)
		}
	}
}

func TestDecideSLOGatedCanaryRollback(t *testing.T) {
	// 1. Pods are Ready on app:v2, but canary telemetry hasn't reached minSamples yet -> stays Progressing
	o := base()
	o.SpecImage = "app:v2"
	o.LastHealthyImage = "app:v1"
	o.Pods = []PodHealth{ready("app:v2"), ready("app:v2")}
	o.SLO = &SLOGateObservation{
		Policy:   slo.DefaultPolicy(),
		Snapshot: slo.Snapshot{RequestsTotal: 20, ErrorsTotal: 0, P99LatencyMs: 90},
	}
	d := Decide(o)
	if d.Phase != PhaseProgressing || d.Reason != "CanaryEvaluating" || d.Action != ActionNone {
		t.Fatalf("insufficient data verdict = %+v, want Progressing/CanaryEvaluating", d)
	}

	// 2. Pods pass TCP readiness, but p99 regresses +50% vs baseline -> auto-rollback & quarantine
	o.SLO.Snapshot = slo.Snapshot{
		RequestsTotal:        500,
		ErrorsTotal:          2,
		P99LatencyMs:         150,
		BaselineP99LatencyMs: 100,
	}
	d = Decide(o)
	if d.Action != ActionRollback || d.Reason != "SLORollback" || d.ServingImage != "app:v1" || d.QuarantinedImage != "app:v2" {
		t.Fatalf("SLO breach decision = %+v, want SLORollback to app:v1 quarantining app:v2", d)
	}

	// 3. Subsequent reconciles settle cleanly on RolledBack without oscillating
	o.QuarantinedImage = d.QuarantinedImage
	o.Pods = []PodHealth{ready("app:v1"), ready("app:v1")}
	settled := Decide(o)
	if settled.Phase != PhaseRolledBack || settled.Action != ActionNone || settled.ServingImage != "app:v1" {
		t.Fatalf("post-SLO-rollback settled = %+v, want stable RolledBack on app:v1", settled)
	}
}
