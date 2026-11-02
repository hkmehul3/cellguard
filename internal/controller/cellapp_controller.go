// Package controller contains the CellApp reconciler.
package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellsv1alpha1 "github.com/hkmehul3/cellguard/api/v1alpha1"
	"github.com/hkmehul3/cellguard/internal/heal"
)

const (
	// LabelApp marks every object and pod that belongs to a CellApp.
	LabelApp = "cellguard.dev/app"
	// LabelCell records which cell created the object.
	LabelCell = "cellguard.dev/cell"

	// ContainerName is the name of the managed container in each pod.
	ContainerName = "app"

	conditionReady = "Ready"

	// While a cell is not Healthy we re-check on a timer as well as on
	// events, so a missed watch event can never strand a rollout.
	requeueUnsettled = 10 * time.Second
)

// CellAppReconciler converges one cell's Deployment and Service onto a CellApp
// and applies the self-healing policy from package heal.
type CellAppReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// CellName identifies the cell (cluster) this operator instance runs in.
	CellName string
}

// +kubebuilder:rbac:groups=cells.cellguard.dev,resources=cellapps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cells.cellguard.dev,resources=cellapps/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// Reconcile is level-triggered: it never relies on what changed, only on the
// current state, so it is safe to run any number of times.
func (r *CellAppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("cell", r.CellName)

	app := &cellsv1alpha1.CellApp{}
	if err := r.Get(ctx, req.NamespacedName, app); err != nil {
		// Deleted: owned Deployment and Service are garbage-collected.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !app.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// 1. Observe.
	pods, err := r.observePods(ctx, app)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 2. Decide.
	d := heal.Decide(heal.Observation{
		SpecImage:        app.Spec.Image,
		LastHealthyImage: app.Status.LastHealthyImage,
		QuarantinedImage: app.Status.QuarantinedImage,
		DesiredReplicas:  app.Spec.ReplicaCount(),
		RestartThreshold: app.Spec.Threshold(),
		AutoRollback:     app.Spec.AutoRollbackEnabled(),
		Pods:             pods,
	})

	// 3. Record the decision before acting on it. If we crash between the
	// two steps, the next reconcile reads the quarantine from status and
	// finishes the rollback instead of re-deploying the bad image.
	if err := r.writeStatus(ctx, app, d); err != nil {
		return ctrl.Result{}, err
	}
	if d.Action == heal.ActionRollback {
		log.Info("auto-rollback", "badImage", d.QuarantinedImage, "rollbackTo", d.ServingImage)
		r.Recorder.Eventf(app, corev1.EventTypeWarning, "AutoRollback",
			"cell %s: %s", r.CellName, d.Message)
	}

	// 4. Act: converge owned objects. This also reverts manual drift and
	// recreates anything that was deleted.
	if err := r.reconcileDeployment(ctx, app, d.ServingImage); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile deployment: %w", err)
	}
	if err := r.reconcileService(ctx, app); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconcile service: %w", err)
	}

	if d.Phase != heal.PhaseHealthy {
		return ctrl.Result{RequeueAfter: requeueUnsettled}, nil
	}
	return ctrl.Result{}, nil
}

// observePods summarises the app container of every live pod of this CellApp.
func (r *CellAppReconciler) observePods(ctx context.Context, app *cellsv1alpha1.CellApp) ([]heal.PodHealth, error) {
	var list corev1.PodList
	if err := r.List(ctx, &list,
		client.InNamespace(app.Namespace),
		client.MatchingLabels{LabelApp: app.Name},
	); err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}

	out := make([]heal.PodHealth, 0, len(list.Items))
	for i := range list.Items {
		p := &list.Items[i]
		if !p.DeletionTimestamp.IsZero() {
			continue
		}
		var ph heal.PodHealth
		for _, c := range p.Spec.Containers {
			if c.Name == ContainerName {
				ph.Image = c.Image
			}
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name != ContainerName {
				continue
			}
			ph.Ready = cs.Ready
			ph.Restarts = cs.RestartCount
			if cs.State.Waiting != nil {
				ph.Waiting = cs.State.Waiting.Reason
			}
		}
		out = append(out, ph)
	}
	return out, nil
}

func (r *CellAppReconciler) writeStatus(ctx context.Context, app *cellsv1alpha1.CellApp, d heal.Decision) error {
	before := app.DeepCopy()

	s := &app.Status
	s.Cell = r.CellName
	s.Phase = cellsv1alpha1.Phase(d.Phase)
	s.ServingImage = d.ServingImage
	s.LastHealthyImage = d.LastHealthyImage
	s.QuarantinedImage = d.QuarantinedImage
	s.ReadyReplicas = d.ReadyReplicas
	s.FailingPods = d.FailingPods
	s.ObservedGeneration = app.Generation
	if d.Action == heal.ActionRollback {
		s.Rollbacks++
	}

	cond := metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             d.Reason,
		Message:            d.Message,
		ObservedGeneration: app.Generation,
	}
	if d.Phase == heal.PhaseHealthy {
		cond.Status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&s.Conditions, cond)

	return r.Status().Patch(ctx, app, client.MergeFrom(before))
}

func (r *CellAppReconciler) labelsFor(app *cellsv1alpha1.CellApp) map[string]string {
	return map[string]string{
		LabelApp:                       app.Name,
		LabelCell:                      r.CellName,
		"app.kubernetes.io/managed-by": "cellguard",
	}
}

// reconcileDeployment mutates fields in place rather than replacing whole
// structs, so server-side defaults are preserved and a converged Deployment
// produces no update at all.
func (r *CellAppReconciler) reconcileDeployment(ctx context.Context, app *cellsv1alpha1.CellApp, image string) error {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		lbls := r.labelsFor(app)
		if dep.Labels == nil {
			dep.Labels = map[string]string{}
		}
		for k, v := range lbls {
			dep.Labels[k] = v
		}

		replicas := app.Spec.ReplicaCount()
		dep.Spec.Replicas = &replicas
		if dep.Spec.Selector == nil { // immutable after creation
			dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{LabelApp: app.Name}}
		}
		dep.Spec.Template.Labels = lbls

		c := findOrAddContainer(&dep.Spec.Template.Spec)
		c.Image = image
		c.Ports = []corev1.ContainerPort{{
			Name:          "http",
			ContainerPort: app.Spec.ContainerPort(),
			Protocol:      corev1.ProtocolTCP,
		}}
		c.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("http")},
			},
			PeriodSeconds:    5,
			TimeoutSeconds:   1,
			SuccessThreshold: 1,
			FailureThreshold: 3,
		}

		return controllerutil.SetControllerReference(app, dep, r.Scheme)
	})
	if err != nil {
		return err
	}
	if op != controllerutil.OperationResultNone {
		logf.FromContext(ctx).Info("deployment converged", "operation", op, "image", image)
	}
	return nil
}

func findOrAddContainer(spec *corev1.PodSpec) *corev1.Container {
	for i := range spec.Containers {
		if spec.Containers[i].Name == ContainerName {
			return &spec.Containers[i]
		}
	}
	spec.Containers = append(spec.Containers, corev1.Container{Name: ContainerName})
	return &spec.Containers[len(spec.Containers)-1]
}

func (r *CellAppReconciler) reconcileService(ctx context.Context, app *cellsv1alpha1.CellApp) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: app.Name, Namespace: app.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		if svc.Labels == nil {
			svc.Labels = map[string]string{}
		}
		for k, v := range r.labelsFor(app) {
			svc.Labels[k] = v
		}
		svc.Spec.Selector = map[string]string{LabelApp: app.Name}
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Port:       app.Spec.ContainerPort(),
			TargetPort: intstr.FromString("http"),
			Protocol:   corev1.ProtocolTCP,
		}}
		return controllerutil.SetControllerReference(app, svc, r.Scheme)
	})
	return err
}

// podToCellApp maps a pod event to its CellApp. Pods are owned by
// ReplicaSets, not by the CellApp, so Owns() would not see them.
func podToCellApp(_ context.Context, obj client.Object) []reconcile.Request {
	name, ok := obj.GetLabels()[LabelApp]
	if !ok || name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
}

// SetupWithManager wires the watches.
//   - CellApp: only spec changes (generation bumps), so our own status
//     writes don't trigger a reconcile loop.
//   - Deployment and Service: owned, so deletes and edits are reverted.
//   - Pod: health changes drive rollback decisions.
func (r *CellAppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cellsv1alpha1.CellApp{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(podToCellApp)).
		Named("cellapp").
		Complete(r)
}
