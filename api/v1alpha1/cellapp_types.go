package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CellAppSpec is the desired state of an application running inside one cell.
type CellAppSpec struct {
	// Image is the container image the application should run.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Replicas is the number of pods to run in this cell.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Port is the TCP port the container listens on. It is also used for the
	// readiness probe and the Service.
	// +kubebuilder:default=8080
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// AutoRollback makes the operator revert to the last healthy image when
	// pods running a new image start failing.
	// +kubebuilder:default=true
	// +optional
	AutoRollback *bool `json:"autoRollback,omitempty"`

	// RestartThreshold is how many container restarts mark a not-ready pod
	// as failing.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +optional
	RestartThreshold int32 `json:"restartThreshold,omitempty"`
}

// ReplicaCount returns the desired replicas, defaulting to 2.
func (s CellAppSpec) ReplicaCount() int32 {
	if s.Replicas == nil {
		return 2
	}
	return *s.Replicas
}

// ContainerPort returns the container port, defaulting to 8080.
func (s CellAppSpec) ContainerPort() int32 {
	if s.Port == 0 {
		return 8080
	}
	return s.Port
}

// AutoRollbackEnabled reports whether automatic rollback is on (default true).
func (s CellAppSpec) AutoRollbackEnabled() bool {
	return s.AutoRollback == nil || *s.AutoRollback
}

// Threshold returns the restart threshold, defaulting to 3.
func (s CellAppSpec) Threshold() int32 {
	if s.RestartThreshold <= 0 {
		return 3
	}
	return s.RestartThreshold
}

// Phase is a coarse summary of a CellApp's health in its cell.
type Phase string

const (
	PhaseProgressing Phase = "Progressing"
	PhaseHealthy     Phase = "Healthy"
	PhaseDegraded    Phase = "Degraded"
	PhaseRolledBack  Phase = "RolledBack"
)

// CellAppStatus is the observed state of a CellApp.
type CellAppStatus struct {
	// Cell is the name of the cell (cluster) this status was reported from.
	// +optional
	Cell string `json:"cell,omitempty"`

	// Phase summarises health: Progressing, Healthy, Degraded or RolledBack.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// ServingImage is the image the Deployment is currently set to.
	// +optional
	ServingImage string `json:"servingImage,omitempty"`

	// LastHealthyImage is the most recent image that reached full readiness.
	// +optional
	LastHealthyImage string `json:"lastHealthyImage,omitempty"`

	// QuarantinedImage is an image that was rolled back. It stays blocked
	// until spec.image changes to something else.
	// +optional
	QuarantinedImage string `json:"quarantinedImage,omitempty"`

	// ReadyReplicas counts ready pods running ServingImage.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas"`

	// FailingPods counts pods running ServingImage that are failing.
	// +optional
	FailingPods int32 `json:"failingPods"`

	// Rollbacks counts automatic rollbacks performed for this object.
	// +optional
	Rollbacks int32 `json:"rollbacks"`

	// ObservedGeneration is the spec generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions follow the standard Kubernetes condition conventions.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// CellApp is an application deployed into a single cell. The operator keeps
// its Deployment and Service converged, reverts drift, and rolls back failing
// images on its own.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ca
// +kubebuilder:printcolumn:name="Cell",type=string,JSONPath=`.status.cell`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Serving",type=string,JSONPath=`.status.servingImage`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Rollbacks",type=integer,JSONPath=`.status.rollbacks`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type CellApp struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CellAppSpec   `json:"spec,omitempty"`
	Status CellAppStatus `json:"status,omitempty"`
}

// CellAppList is a list of CellApp objects.
// +kubebuilder:object:root=true
type CellAppList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CellApp `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CellApp{}, &CellAppList{})
}
