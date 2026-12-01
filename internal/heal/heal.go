// Package heal holds the operator's self-healing decision logic.
//
// It is pure Go with no Kubernetes dependencies: the controller observes the
// cluster, turns what it sees into an Observation, and Decide returns what the
// cell should run next. Keeping the policy here makes every rollback rule
// testable as a plain table test.
package heal

import (
	"fmt"

	"github.com/hkmehul3/cellguard/internal/slo"
)

// Phases mirror v1alpha1.Phase. They are duplicated so this package stays
// dependency-free.
const (
	PhaseProgressing = "Progressing"
	PhaseHealthy     = "Healthy"
	PhaseDegraded    = "Degraded"
	PhaseRolledBack  = "RolledBack"
)

// Waiting reasons that mean a container will not become healthy without
// intervention.
var failingWaitReasons = map[string]bool{
	"CrashLoopBackOff":           true,
	"ImagePullBackOff":           true,
	"ErrImagePull":               true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
}

// PodHealth is the subset of a pod's state the policy needs.
type PodHealth struct {
	Image    string // image of the app container in the pod spec
	Ready    bool   // app container is ready
	Restarts int32  // app container restart count
	Waiting  string // app container waiting reason, if any
}

// SLOGateObservation pairs an SLO policy with the latest canary telemetry.
// When non-nil, pods passing TCP readiness must also pass the SLO gate before
// a new image is promoted to Healthy.
type SLOGateObservation struct {
	Policy   slo.Policy
	Snapshot slo.Snapshot
}

// Observation is everything Decide needs to know about one CellApp.
type Observation struct {
	SpecImage        string
	LastHealthyImage string
	QuarantinedImage string
	DesiredReplicas  int32
	RestartThreshold int32
	AutoRollback     bool
	Pods             []PodHealth
	SLO              *SLOGateObservation
}

// Action is a side effect the controller must report.
type Action string

const (
	ActionNone     Action = "None"
	ActionRollback Action = "Rollback"
)

// Decision is the policy's verdict for one reconcile.
type Decision struct {
	ServingImage     string // image the Deployment should run
	LastHealthyImage string // new status.lastHealthyImage
	QuarantinedImage string // new status.quarantinedImage
	Phase            string
	Action           Action
	ReadyReplicas    int32
	FailingPods      int32
	Reason           string // CamelCase, for the Ready condition
	Message          string
}

// IsFailing reports whether a pod is stuck in a state it will not recover from
// by itself.
func IsFailing(p PodHealth, restartThreshold int32) bool {
	if failingWaitReasons[p.Waiting] {
		return true
	}
	return !p.Ready && restartThreshold > 0 && p.Restarts >= restartThreshold
}

// servingImage picks the image to run. A quarantined spec image keeps the
// cell on the last healthy image until someone changes spec.image.
func servingImage(o Observation) string {
	if o.QuarantinedImage != "" && o.QuarantinedImage == o.SpecImage && o.LastHealthyImage != "" {
		return o.LastHealthyImage
	}
	return o.SpecImage
}

// Decide applies the self-healing policy to an observation.
func Decide(o Observation) Decision {
	d := Decision{
		ServingImage:     servingImage(o),
		LastHealthyImage: o.LastHealthyImage,
		QuarantinedImage: o.QuarantinedImage,
		Action:           ActionNone,
	}

	// A new spec.image is a fresh attempt: lift any old quarantine.
	if d.QuarantinedImage != "" && d.QuarantinedImage != o.SpecImage {
		d.QuarantinedImage = ""
	}

	// Only pods running the image we serve count. Pods from the previous
	// revision are still draining and say nothing about the new one.
	for _, p := range o.Pods {
		if p.Image != d.ServingImage {
			continue
		}
		if p.Ready {
			d.ReadyReplicas++
		}
		if IsFailing(p, o.RestartThreshold) {
			d.FailingPods++
		}
	}

	quarantined := d.ServingImage != o.SpecImage

	switch {
	case d.FailingPods > 0 && o.AutoRollback && !quarantined &&
		o.LastHealthyImage != "" && o.LastHealthyImage != d.ServingImage:
		bad := d.ServingImage
		d.Action = ActionRollback
		d.QuarantinedImage = bad
		d.ServingImage = o.LastHealthyImage
		d.Phase = PhaseRolledBack
		d.Reason = "AutoRollback"
		d.Message = fmt.Sprintf("%d pod(s) failing on %s; rolled back to %s", d.FailingPods, bad, o.LastHealthyImage)
		// Counts described the bad image; the healthy one starts from zero
		// in this decision and is re-counted on the next reconcile.
		d.ReadyReplicas, d.FailingPods = 0, 0

	case d.FailingPods > 0:
		d.Phase = PhaseDegraded
		d.Reason = "PodsFailing"
		switch {
		case !o.AutoRollback:
			d.Message = fmt.Sprintf("%d pod(s) failing on %s; auto-rollback disabled", d.FailingPods, d.ServingImage)
		case quarantined:
			d.Message = fmt.Sprintf("%d pod(s) failing on last healthy image %s; nothing older to roll back to", d.FailingPods, d.ServingImage)
		default:
			d.Message = fmt.Sprintf("%d pod(s) failing on %s; no known-good image to roll back to", d.FailingPods, d.ServingImage)
		}

	case d.ReadyReplicas >= o.DesiredReplicas:
		// If SLO gating is configured on an active (non-quarantined) release,
		// evaluate golden signals before declaring the release Healthy.
		if !quarantined && o.SLO != nil {
			sloRes := slo.Evaluate(o.SLO.Policy, o.SLO.Snapshot)
			switch sloRes.Verdict {
			case slo.VerdictFail:
				if o.AutoRollback && o.LastHealthyImage != "" && o.LastHealthyImage != d.ServingImage {
					bad := d.ServingImage
					d.Action = ActionRollback
					d.QuarantinedImage = bad
					d.ServingImage = o.LastHealthyImage
					d.Phase = PhaseRolledBack
					d.Reason = "SLORollback"
					d.Message = fmt.Sprintf("%s on %s; rolled back to %s", sloRes.Summary, bad, o.LastHealthyImage)
					d.ReadyReplicas, d.FailingPods = 0, 0
					return d
				}
				d.Phase = PhaseDegraded
				d.Reason = "SLOBreached"
				d.Message = fmt.Sprintf("%s on %s", sloRes.Summary, d.ServingImage)
				return d
			case slo.VerdictInsufficientData:
				d.Phase = PhaseProgressing
				d.Reason = "CanaryEvaluating"
				d.Message = fmt.Sprintf("%d/%d replicas ready on %s; %s", d.ReadyReplicas, o.DesiredReplicas, d.ServingImage, sloRes.Summary)
				return d
			}
		}

		d.LastHealthyImage = d.ServingImage
		if quarantined {
			d.Phase = PhaseRolledBack
			d.Reason = "ServingLastHealthy"
			d.Message = fmt.Sprintf("serving %s; %s is quarantined until spec.image changes", d.ServingImage, d.QuarantinedImage)
		} else {
			d.Phase = PhaseHealthy
			d.Reason = "AllReplicasReady"
			d.Message = fmt.Sprintf("%d/%d replicas ready on %s", d.ReadyReplicas, o.DesiredReplicas, d.ServingImage)
		}

	default:
		d.Phase = PhaseProgressing
		if quarantined {
			d.Phase = PhaseRolledBack
		}
		d.Reason = "RolloutInProgress"
		d.Message = fmt.Sprintf("%d/%d replicas ready on %s", d.ReadyReplicas, o.DesiredReplicas, d.ServingImage)
	}

	return d
}
