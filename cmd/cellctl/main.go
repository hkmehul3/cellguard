// Command cellctl drives a CellApp across several cells (clusters).
//
//	cellctl status  --name web --contexts kind-cell-1,kind-cell-2
//	cellctl rollout --name web --image nginx:1.27-alpine --contexts kind-cell-1,kind-cell-2
//
// rollout updates one cell at a time and only moves on once that cell reports
// Healthy on the new image. If a cell rejects the image (auto-rollback), the
// rollout halts and the remaining cells are never touched: a bad release's
// blast radius is a single cell.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	cellsv1alpha1 "github.com/hkmehul3/cellguard/api/v1alpha1"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(cellsv1alpha1.AddToScheme(scheme))
}

type cell struct {
	context string
	client  client.Client
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	name := fs.String("name", "", "CellApp name (required)")
	namespace := fs.String("namespace", "default", "CellApp namespace")
	contexts := fs.String("contexts", "kind-cell-1,kind-cell-2", "Comma-separated kubeconfig contexts, in rollout order")
	image := fs.String("image", "", "Image to roll out (rollout only)")
	timeout := fs.Duration("timeout", 3*time.Minute, "How long to wait for each cell to become healthy (rollout only)")
	_ = fs.Parse(os.Args[2:])

	if *name == "" {
		fmt.Fprintln(os.Stderr, "--name is required")
		os.Exit(2)
	}
	cells, err := connect(strings.Split(*contexts, ","))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	key := types.NamespacedName{Namespace: *namespace, Name: *name}
	ctx := context.Background()

	switch os.Args[1] {
	case "status":
		err = status(ctx, cells, key)
	case "rollout":
		if *image == "" {
			fmt.Fprintln(os.Stderr, "--image is required for rollout")
			os.Exit(2)
		}
		err = rollout(ctx, cells, key, *image, *timeout)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  cellctl status  --name NAME [--namespace NS] [--contexts ctx1,ctx2]
  cellctl rollout --name NAME --image IMAGE [--namespace NS] [--contexts ctx1,ctx2] [--timeout 3m]`)
}

func connect(contexts []string) ([]cell, error) {
	var cells []cell
	for _, ctxName := range contexts {
		ctxName = strings.TrimSpace(ctxName)
		if ctxName == "" {
			continue
		}
		cfg, err := config.GetConfigWithContext(ctxName)
		if err != nil {
			return nil, fmt.Errorf("context %s: %w", ctxName, err)
		}
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			return nil, fmt.Errorf("context %s: %w", ctxName, err)
		}
		cells = append(cells, cell{context: ctxName, client: c})
	}
	if len(cells) == 0 {
		return nil, errors.New("no contexts given")
	}
	return cells, nil
}

func status(ctx context.Context, cells []cell, key types.NamespacedName) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CONTEXT\tCELL\tPHASE\tSERVING\tREADY\tROLLBACKS\tQUARANTINED")
	for _, c := range cells {
		app := &cellsv1alpha1.CellApp{}
		if err := c.client.Get(ctx, key, app); err != nil {
			fmt.Fprintf(w, "%s\t-\tunreachable or missing: %v\t\t\t\t\n", c.context, err)
			continue
		}
		s := app.Status
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d/%d\t%d\t%s\n",
			c.context, s.Cell, s.Phase, s.ServingImage, s.ReadyReplicas, app.Spec.ReplicaCount(), s.Rollbacks, dash(s.QuarantinedImage))
	}
	return w.Flush()
}

func rollout(ctx context.Context, cells []cell, key types.NamespacedName, image string, timeout time.Duration) error {
	fmt.Printf("rolling out %s to %d cell(s), one at a time\n", image, len(cells))
	for i, c := range cells {
		fmt.Printf("\n[%d/%d] %s\n", i+1, len(cells), c.context)

		app := &cellsv1alpha1.CellApp{}
		if err := c.client.Get(ctx, key, app); err != nil {
			return fmt.Errorf("%s: get %s: %w", c.context, key, err)
		}
		if app.Spec.Image != image {
			before := app.DeepCopy()
			app.Spec.Image = image
			if err := c.client.Patch(ctx, app, client.MergeFrom(before)); err != nil {
				return fmt.Errorf("%s: patch image: %w", c.context, err)
			}
			fmt.Printf("  spec.image -> %s (generation %d)\n", image, app.Generation)
		}

		if err := waitHealthy(ctx, c, key, image, timeout); err != nil {
			remaining := make([]string, 0, len(cells)-i-1)
			for _, r := range cells[i+1:] {
				remaining = append(remaining, r.context)
			}
			if len(remaining) > 0 {
				fmt.Printf("\nHALTED. Untouched cells: %s\n", strings.Join(remaining, ", "))
			}
			return fmt.Errorf("%s: %w", c.context, err)
		}
	}
	fmt.Printf("\nrollout of %s complete in all %d cell(s)\n", image, len(cells))
	return nil
}

// waitHealthy polls one cell until it reports Healthy on image, or fails fast
// if the cell rejected the image.
func waitHealthy(ctx context.Context, c cell, key types.NamespacedName, image string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()

	last := ""
	for {
		app := &cellsv1alpha1.CellApp{}
		if err := c.client.Get(ctx, key, app); err != nil {
			return err
		}
		s := app.Status
		current := s.ObservedGeneration >= app.Generation

		line := fmt.Sprintf("  phase=%s serving=%s ready=%d/%d", s.Phase, s.ServingImage, s.ReadyReplicas, app.Spec.ReplicaCount())
		if line != last {
			fmt.Println(line)
			last = line
		}

		switch {
		case current && s.Phase == cellsv1alpha1.PhaseHealthy && s.ServingImage == image:
			fmt.Println("  healthy")
			return nil
		case current && s.QuarantinedImage == image:
			return fmt.Errorf("cell rejected %s and rolled back to %s", image, s.ServingImage)
		case current && s.Phase == cellsv1alpha1.PhaseDegraded:
			return fmt.Errorf("cell degraded on %s: %d pod(s) failing", s.ServingImage, s.FailingPods)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out after %s waiting for %s to become healthy", timeout, image)
		case <-tick.C:
		}
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
