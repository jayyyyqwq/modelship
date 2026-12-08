// Package demo runs the real reconciler against an in-memory cluster and a fake MLflow server, so the
// operator's behaviour can be seen without Kubernetes.
package demo

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jayyyyqwq/modelship/api/v1alpha1"
	"github.com/jayyyyqwq/modelship/internal/controller"
	"github.com/jayyyyqwq/modelship/internal/registry"
)

// fakeMLflow serves the two registry endpoints modelship calls.
type fakeMLflow struct {
	mu       sync.Mutex
	status   map[string]string // version -> registry status
	aliasMap map[string]string // alias -> version
}

func (f *fakeMLflow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	version := r.URL.Query().Get("version")
	if r.URL.Path == "/api/2.0/mlflow/registered-models/alias" {
		version = f.aliasMap[r.URL.Query().Get("alias")]
	}
	status, ok := f.status[version]
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error_code":"RESOURCE_DOES_NOT_EXIST"}`)
		return
	}
	_, _ = fmt.Fprintf(w, `{"model_version":{"name":"fraud","version":%q,"source":"s3://models/fraud/%s","status":%q}}`, version, version, status)
}

func (f *fakeMLflow) moveAlias(alias, version string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aliasMap[alias] = version
}

// Run plays the scenario, writing what happens to out.
func Run(out io.Writer) error {
	mlflow := &fakeMLflow{
		status:   map[string]string{"6": "READY", "7": "READY", "8": "READY", "9": "PENDING_REGISTRATION"},
		aliasMap: map[string]string{"champion": "7", "challenger": "8"},
	}
	srv := httptest.NewServer(mlflow)
	defer srv.Close()
	reg, err := registry.NewMLflow(srv.URL, "")
	if err != nil {
		return err
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	md := &v1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "fraud", Namespace: "ml", UID: "demo", Generation: 1},
		Spec: v1alpha1.ModelDeploymentSpec{
			Image: "ghcr.io/acme/model-server:1", Port: 8080, HealthPath: "/healthz",
			Model:    v1alpha1.ModelRef{Name: "fraud", Alias: "champion"},
			Replicas: v1alpha1.Replicas{Min: 2, Max: 6, TargetCPUUtilization: 70},
			Canary: &v1alpha1.Canary{
				Model: v1alpha1.ModelRef{Name: "fraud", Alias: "challenger"}, Percent: 20, ProgressDeadlineSeconds: 120,
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(md).
		WithStatusSubresource(&v1alpha1.ModelDeployment{}, &appsv1.Deployment{}).Build()

	clock := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	rec := record.NewFakeRecorder(100)
	r := &controller.ModelDeploymentReconciler{
		Client: c, Scheme: scheme, Registry: reg, Recorder: rec, RegistryURI: srv.URL,
		ResolveEvery: time.Minute, Now: func() time.Time { return clock },
	}

	ctx := context.Background()
	key := types.NamespacedName{Namespace: "ml", Name: "fraud"}
	step := func(title string) error {
		fmt.Fprintf(out, "\n== %s\n", title)
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			return err
		}
		return show(ctx, out, c, key, rec)
	}
	ready := func(name string, replicas, readyCount int32) error {
		var d appsv1.Deployment
		if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: name}, &d); err != nil {
			return err
		}
		if replicas > 0 {
			d.Spec.Replicas = ptr.To(replicas)
			if err := c.Update(ctx, &d); err != nil {
				return err
			}
			if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: name}, &d); err != nil {
				return err
			}
		}
		d.Status.Replicas, d.Status.ReadyReplicas = readyCount, readyCount
		d.Status.ObservedGeneration, d.Status.UpdatedReplicas = d.Generation, readyCount
		return c.Status().Update(ctx, &d)
	}

	fmt.Fprintln(out, "modelship demo: the real reconciler, an in-memory cluster and a fake MLflow server")
	fmt.Fprintln(out, "model fraud: versions 6, 7, 8 are READY, 9 is still registering; champion -> 7, challenger -> 8")

	if err := step("apply a ModelDeployment: serve alias 'champion', canary alias 'challenger' at 20%"); err != nil {
		return err
	}
	if err := ready("fraud", 4, 4); err != nil {
		return err
	}
	if err := ready("fraud-canary", 0, 1); err != nil {
		return err
	}
	if err := step("pods become ready; the autoscaler has scaled stable to 4 (canary share stays 20%)"); err != nil {
		return err
	}

	mlflow.moveAlias("champion", "8")
	if err := step("the registry moves alias 'champion' from version 7 to 8: the stable Deployment rolls forward"); err != nil {
		return err
	}

	mlflow.moveAlias("challenger", "9")
	if err := step("the canary alias is moved to version 9, which the registry says is not READY"); err != nil {
		return err
	}

	mlflow.moveAlias("challenger", "6")
	if err := step("the canary alias is moved to version 6; its pods are created"); err != nil {
		return err
	}
	if err := ready("fraud-canary", 0, 0); err != nil {
		return err
	}
	clock = clock.Add(125 * time.Second)
	return step("version 6 never gets a ready pod; 125 s later the 120 s deadline has passed: automatic rollback")
}

func show(ctx context.Context, out io.Writer, c client.Client, key types.NamespacedName, rec *record.FakeRecorder) error {
	var md v1alpha1.ModelDeployment
	if err := c.Get(ctx, key, &md); err != nil {
		return err
	}
	var stable, canary appsv1.Deployment
	_ = c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: "fraud"}, &stable)
	canaryErr := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: "fraud-canary"}, &canary)

	st := md.Status
	fmt.Fprintf(out, "   phase %-11s stable v%s  %d/%d ready", st.Phase, st.ResolvedVersion, st.ReadyReplicas, ptr.Deref(stable.Spec.Replicas, 0))
	if canaryErr == nil {
		fmt.Fprintf(out, "   canary v%s  %d/%d ready", st.CanaryVersion, st.CanaryReadyReplicas, ptr.Deref(canary.Spec.Replicas, 0))
	} else {
		fmt.Fprint(out, "   no canary running")
	}
	fmt.Fprintln(out)
	for _, cond := range md.Status.Conditions {
		if cond.Type == v1alpha1.ConditionCanaryHealthy || cond.Type == v1alpha1.ConditionRegistryResolved {
			fmt.Fprintf(out, "   %-16s %-7s %-24s %s\n", cond.Type, cond.Status, cond.Reason, cond.Message)
		}
	}
	for {
		select {
		case e := <-rec.Events:
			fmt.Fprintf(out, "   event: %s\n", e)
		default:
			return nil
		}
	}
}
