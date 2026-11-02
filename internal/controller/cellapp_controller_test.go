package controller

// Integration tests against a real kube-apiserver and etcd (envtest).
// Run with `make test`, which downloads the binaries and sets
// KUBEBUILDER_ASSETS. envtest has no kubelet or built-in controllers, so the
// tests create Pod objects by hand to simulate healthy and crashing pods.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cellsv1alpha1 "github.com/hkmehul3/cellguard/api/v1alpha1"
)

const ns = "default"

var k8s client.Client

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("skipping controller integration tests: KUBEBUILDER_ASSETS not set (use `make test`)")
		os.Exit(0)
	}
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(os.Stderr)))

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Println("start envtest:", err)
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(cellsv1alpha1.AddToScheme(scheme))

	k8s, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Println("client:", err)
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		fmt.Println("manager:", err)
		os.Exit(1)
	}
	if err := (&CellAppReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorderFor("cellguard-test"),
		CellName: "cell-test",
	}).SetupWithManager(mgr); err != nil {
		fmt.Println("setup:", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := mgr.Start(ctx); err != nil {
			fmt.Println("manager stopped:", err)
		}
	}()

	code := m.Run()
	cancel()
	_ = env.Stop()
	os.Exit(code)
}

// eventually polls fn until it returns nil or the timeout expires.
func eventually(t *testing.T, what string, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if err = fn(); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v", what, err)
}

func newApp(t *testing.T, name, image string, replicas int32) *cellsv1alpha1.CellApp {
	t.Helper()
	app := &cellsv1alpha1.CellApp{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       cellsv1alpha1.CellAppSpec{Image: image, Replicas: &replicas, Port: 8080},
	}
	if err := k8s.Create(context.Background(), app); err != nil {
		t.Fatalf("create CellApp: %v", err)
	}
	return app
}

func getDeployment(name string) (*appsv1.Deployment, error) {
	dep := &appsv1.Deployment{}
	err := k8s.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, dep)
	return dep, err
}

func getApp(name string) (*cellsv1alpha1.CellApp, error) {
	app := &cellsv1alpha1.CellApp{}
	err := k8s.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, app)
	return app, err
}

// fakePod creates a pod that looks like it belongs to the app, then sets its
// container status the way a kubelet would.
func fakePod(t *testing.T, app, podName, image string, status corev1.ContainerStatus) {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: podName, Namespace: ns,
			Labels: map[string]string{LabelApp: app},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ContainerName, Image: image}}},
	}
	if err := k8s.Create(ctx, pod); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	status.Name = ContainerName
	status.Image = image
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
	if err := k8s.Status().Update(ctx, pod); err != nil {
		t.Fatalf("update pod status: %v", err)
	}
}

func readyStatus() corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Ready: true,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
	}
}

func crashLoopStatus() corev1.ContainerStatus {
	return corev1.ContainerStatus{
		RestartCount: 5,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "CrashLoopBackOff", Message: "back-off restarting failed container",
		}},
	}
}

func TestCreatesOwnedDeploymentAndService(t *testing.T) {
	app := newApp(t, "create", "nginx:1.27", 2)

	eventually(t, "deployment", func() error {
		dep, err := getDeployment(app.Name)
		if err != nil {
			return err
		}
		if got := dep.Spec.Template.Spec.Containers[0].Image; got != "nginx:1.27" {
			return fmt.Errorf("image = %s", got)
		}
		if *dep.Spec.Replicas != 2 {
			return fmt.Errorf("replicas = %d", *dep.Spec.Replicas)
		}
		if owner := metav1.GetControllerOf(dep); owner == nil || owner.Name != app.Name {
			return fmt.Errorf("deployment not controlled by CellApp")
		}
		if dep.Labels[LabelCell] != "cell-test" {
			return fmt.Errorf("cell label = %q", dep.Labels[LabelCell])
		}
		return nil
	})
	eventually(t, "service", func() error {
		svc := &corev1.Service{}
		return k8s.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: app.Name}, svc)
	})
	eventually(t, "status", func() error {
		a, err := getApp(app.Name)
		if err != nil {
			return err
		}
		if a.Status.Cell != "cell-test" || a.Status.Phase != cellsv1alpha1.PhaseProgressing {
			return fmt.Errorf("status = %+v", a.Status)
		}
		return nil
	})
}

func TestRecreatesDeletedDeployment(t *testing.T) {
	app := newApp(t, "heal-delete", "nginx:1.27", 1)

	var originalUID types.UID
	eventually(t, "deployment", func() error {
		dep, err := getDeployment(app.Name)
		if err == nil {
			originalUID = dep.UID
		}
		return err
	})

	dep, _ := getDeployment(app.Name)
	if err := k8s.Delete(context.Background(), dep); err != nil {
		t.Fatalf("delete deployment: %v", err)
	}

	eventually(t, "deployment recreated", func() error {
		dep, err := getDeployment(app.Name)
		if err != nil {
			return err
		}
		if dep.UID == originalUID {
			return fmt.Errorf("still the original deployment")
		}
		return nil
	})
}

func TestRevertsReplicaDrift(t *testing.T) {
	app := newApp(t, "heal-drift", "nginx:1.27", 2)
	eventually(t, "deployment", func() error { _, err := getDeployment(app.Name); return err })

	dep, _ := getDeployment(app.Name)
	before := dep.DeepCopy()
	five := int32(5)
	dep.Spec.Replicas = &five
	if err := k8s.Patch(context.Background(), dep, client.MergeFrom(before)); err != nil {
		t.Fatalf("scale deployment: %v", err)
	}

	eventually(t, "replicas reverted to 2", func() error {
		dep, err := getDeployment(app.Name)
		if err != nil {
			return err
		}
		if *dep.Spec.Replicas != 2 {
			return fmt.Errorf("replicas = %d", *dep.Spec.Replicas)
		}
		return nil
	})
}

func TestAutoRollbackOfCrashingImage(t *testing.T) {
	ctx := context.Background()
	app := newApp(t, "rollback", "app:v1", 1)

	// v1 becomes healthy and is recorded as the last healthy image.
	fakePod(t, app.Name, "rollback-v1", "app:v1", readyStatus())
	eventually(t, "healthy on v1", func() error {
		a, err := getApp(app.Name)
		if err != nil {
			return err
		}
		if a.Status.Phase != cellsv1alpha1.PhaseHealthy || a.Status.LastHealthyImage != "app:v1" {
			return fmt.Errorf("phase=%s lastHealthy=%s", a.Status.Phase, a.Status.LastHealthyImage)
		}
		return nil
	})

	// Ship v2.
	a, _ := getApp(app.Name)
	before := a.DeepCopy()
	a.Spec.Image = "app:v2"
	if err := k8s.Patch(ctx, a, client.MergeFrom(before)); err != nil {
		t.Fatalf("patch image: %v", err)
	}
	eventually(t, "deployment on v2", func() error {
		dep, err := getDeployment(app.Name)
		if err != nil {
			return err
		}
		if img := dep.Spec.Template.Spec.Containers[0].Image; img != "app:v2" {
			return fmt.Errorf("image = %s", img)
		}
		return nil
	})

	// v2 crash-loops.
	fakePod(t, app.Name, "rollback-v2", "app:v2", crashLoopStatus())

	eventually(t, "rolled back to v1", func() error {
		dep, err := getDeployment(app.Name)
		if err != nil {
			return err
		}
		if img := dep.Spec.Template.Spec.Containers[0].Image; img != "app:v1" {
			return fmt.Errorf("deployment image = %s", img)
		}
		a, err := getApp(app.Name)
		if err != nil {
			return err
		}
		if a.Status.QuarantinedImage != "app:v2" || a.Status.Rollbacks != 1 {
			return fmt.Errorf("quarantined=%q rollbacks=%d", a.Status.QuarantinedImage, a.Status.Rollbacks)
		}
		if a.Status.Phase != cellsv1alpha1.PhaseRolledBack {
			return fmt.Errorf("phase = %s", a.Status.Phase)
		}
		return nil
	})

	// It must stay rolled back: no flapping back to v2 on later reconciles.
	time.Sleep(2 * time.Second)
	dep, _ := getDeployment(app.Name)
	if img := dep.Spec.Template.Spec.Containers[0].Image; img != "app:v1" {
		t.Fatalf("deployment flapped back to %s", img)
	}
	if a, _ := getApp(app.Name); a.Status.Rollbacks != 1 {
		t.Fatalf("rollbacks = %d, want 1", a.Status.Rollbacks)
	}
}
