package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	"github.com/jayyyyqwq/modelship/internal/registry"
)

// fakeRegistry is a registry whose contents and failures a test controls.
type fakeRegistry struct {
	mu     sync.Mutex
	models map[string]registry.Resolved
	err    error
}

func newRegistry() *fakeRegistry {
	r := &fakeRegistry{models: map[string]registry.Resolved{}}
	for _, v := range []string{"6", "7", "8", "9"} {
		r.models["fraud|"+v+"|"] = registry.Resolved{Name: "fraud", Version: v, URI: "s3://models/fraud/" + v}
	}
	r.alias("fraud", "champion", "7")
	r.alias("fraud", "challenger", "8")
	return r
}

func (f *fakeRegistry) alias(name, alias, version string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models[name+"||"+alias] = f.models[name+"|"+version+"|"]
}

func (f *fakeRegistry) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeRegistry) Resolve(_ context.Context, name, version, alias string) (registry.Resolved, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return registry.Resolved{}, f.err
	}
	if m, ok := f.models[name+"|"+version+"|"+alias]; ok {
		return m, nil
	}
	return registry.Resolved{}, fmt.Errorf("%s %s%s: %w", name, version, alias, registry.ErrNotFound)
}

type harness struct {
	t     *testing.T
	c     client.Client
	r     *ModelDeploymentReconciler
	reg   *fakeRegistry
	rec   *record.FakeRecorder
	clock time.Time
}

func sampleSpec() v1alpha1.ModelDeploymentSpec {
	return v1alpha1.ModelDeploymentSpec{
		Image:      "ghcr.io/acme/server:1",
		Model:      v1alpha1.ModelRef{Name: "fraud", Alias: "champion"},
		Port:       8080,
		HealthPath: "/healthz",
		Replicas:   v1alpha1.Replicas{Min: 2, Max: 6, TargetCPUUtilization: 70},
	}
}

func newHarness(t *testing.T, mutate func(*v1alpha1.ModelDeploymentSpec)) *harness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	spec := sampleSpec()
	if mutate != nil {
		mutate(&spec)
	}
	md := &v1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "fraud", Namespace: "ml", UID: "uid-1", Generation: 1},
		Spec:       spec,
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(md).
		WithStatusSubresource(&v1alpha1.ModelDeployment{}, &appsv1.Deployment{}).Build()

	h := &harness{t: t, c: c, reg: newRegistry(), rec: record.NewFakeRecorder(100), clock: time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)}
	h.r = &ModelDeploymentReconciler{
		Client: c, Scheme: scheme, Registry: h.reg, Recorder: h.rec,
		RegistryURI: "http://mlflow:5000", ResolveEvery: time.Minute,
		Now: func() time.Time { return h.clock },
	}
	return h
}

func (h *harness) reconcile() ctrl.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ml", Name: "fraud"}})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (h *harness) md() *v1alpha1.ModelDeployment {
	h.t.Helper()
	var md v1alpha1.ModelDeployment
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: "fraud"}, &md); err != nil {
		h.t.Fatal(err)
	}
	return &md
}

func (h *harness) deployment(name string) (*appsv1.Deployment, bool) {
	h.t.Helper()
	var d appsv1.Deployment
	err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: name}, &d)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return &d, true
}

func (h *harness) mustDeployment(name string) *appsv1.Deployment {
	h.t.Helper()
	d, ok := h.deployment(name)
	if !ok {
		h.t.Fatalf("deployment %s does not exist", name)
	}
	return d
}

func (h *harness) markReady(name string, n int32) {
	h.t.Helper()
	d := h.mustDeployment(name)
	d.Status.Replicas, d.Status.ReadyReplicas = n, n
	d.Status.ObservedGeneration, d.Status.UpdatedReplicas = d.Generation, n
	if err := h.c.Status().Update(context.Background(), d); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) setReplicas(name string, n int32) {
	h.t.Helper()
	d := h.mustDeployment(name)
	d.Spec.Replicas = ptr.To(n)
	if err := h.c.Update(context.Background(), d); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) updateSpec(mutate func(*v1alpha1.ModelDeploymentSpec)) {
	h.t.Helper()
	md := h.md()
	mutate(&md.Spec)
	if err := h.c.Update(context.Background(), md); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) advance(d time.Duration) { h.clock = h.clock.Add(d) }

func (h *harness) events() []string {
	var out []string
	for {
		select {
		case e := <-h.rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func envOf(d *appsv1.Deployment) map[string]string {
	out := map[string]string{}
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		out[e.Name] = e.Value
	}
	return out
}

func condition(md *v1alpha1.ModelDeployment, kind string) *metav1.Condition {
	return meta.FindStatusCondition(md.Status.Conditions, kind)
}

func withCanary(version string, percent, deadline int32) func(*v1alpha1.ModelDeploymentSpec) {
	return func(s *v1alpha1.ModelDeploymentSpec) {
		s.Canary = &v1alpha1.Canary{Model: v1alpha1.ModelRef{Name: "fraud", Version: version}, Percent: percent, ProgressDeadlineSeconds: deadline}
	}
}

func TestCreatesDeploymentServiceAndAutoscaler(t *testing.T) {
	h := newHarness(t, nil)
	res := h.reconcile()

	dep := h.mustDeployment("fraud")
	if *dep.Spec.Replicas != 2 {
		t.Errorf("a new Deployment starts at the minimum, got %d", *dep.Spec.Replicas)
	}
	env := envOf(dep)
	if env["MODELSHIP_MODEL_VERSION"] != "7" || env["MODELSHIP_MODEL_URI"] != "s3://models/fraud/7" || env["MLFLOW_TRACKING_URI"] != "http://mlflow:5000" {
		t.Errorf("env %v", env)
	}
	owner := metav1.GetControllerOf(dep)
	if owner == nil || owner.Kind != "ModelDeployment" || owner.Name != "fraud" {
		t.Errorf("Deployment must be owned by the ModelDeployment, got %+v", owner)
	}

	var svc corev1.Service
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: "fraud"}, &svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Ports[0].Port != 8080 || metav1.GetControllerOf(&svc) == nil {
		t.Errorf("service %+v", svc.Spec)
	}
	var hpa autoscalingv2.HorizontalPodAutoscaler
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: "fraud"}, &hpa); err != nil {
		t.Fatal(err)
	}
	if *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 6 {
		t.Errorf("hpa bounds %d..%d", *hpa.Spec.MinReplicas, hpa.Spec.MaxReplicas)
	}

	md := h.md()
	if md.Status.ResolvedVersion != "7" || md.Status.Phase != v1alpha1.PhaseProgressing {
		t.Errorf("status %+v", md.Status)
	}
	if c := condition(md, v1alpha1.ConditionRegistryResolved); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("RegistryResolved %+v", c)
	}
	if res.RequeueAfter != time.Minute {
		t.Errorf("an alias must be re-resolved on a timer, got %v", res.RequeueAfter)
	}
}

func TestBecomesAvailableWhenPodsAreReady(t *testing.T) {
	h := newHarness(t, nil)
	h.reconcile()
	h.markReady("fraud", 2)
	h.reconcile()

	md := h.md()
	if md.Status.Phase != v1alpha1.PhaseAvailable || md.Status.ReadyReplicas != 2 {
		t.Errorf("status %+v", md.Status)
	}
	if c := condition(md, v1alpha1.ConditionAvailable); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Available %+v", c)
	}
}

func TestReconcilingAgainChangesNothing(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	h.markReady("fraud", 2)
	h.markReady("fraud-canary", 1)
	h.reconcile()

	versions := func() map[string]string {
		out := map[string]string{}
		for _, name := range []string{"fraud", "fraud-canary"} {
			out[name] = h.mustDeployment(name).ResourceVersion
		}
		var svc corev1.Service
		_ = h.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: "fraud"}, &svc)
		out["svc"] = svc.ResourceVersion
		var hpa autoscalingv2.HorizontalPodAutoscaler
		_ = h.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: "fraud"}, &hpa)
		out["hpa"] = hpa.ResourceVersion
		out["md"] = h.md().ResourceVersion
		return out
	}
	before := versions()
	h.reconcile()
	h.reconcile()
	after := versions()
	for k, v := range before {
		if after[k] != v {
			t.Errorf("%s was rewritten although nothing changed (%s -> %s)", k, v, after[k])
		}
	}
}

func TestStableReplicaCountBelongsToTheAutoscaler(t *testing.T) {
	h := newHarness(t, nil)
	h.reconcile()
	h.setReplicas("fraud", 5) // what the HPA would do under load
	h.reconcile()
	if got := *h.mustDeployment("fraud").Spec.Replicas; got != 5 {
		t.Fatalf("the operator overwrote the autoscaler: replicas = %d", got)
	}
}

func TestAMovedAliasRollsTheDeploymentForward(t *testing.T) {
	h := newHarness(t, nil)
	h.reconcile()
	h.markReady("fraud", 2)
	h.reconcile()
	h.events()

	h.reg.alias("fraud", "champion", "8")
	h.reconcile()

	dep := h.mustDeployment("fraud")
	if envOf(dep)["MODELSHIP_MODEL_VERSION"] != "8" || dep.Spec.Template.Annotations["modelship.dev/model-version"] != "8" {
		t.Errorf("pods were not pointed at version 8: %v", envOf(dep))
	}
	if h.md().Status.ResolvedVersion != "8" {
		t.Errorf("status %+v", h.md().Status)
	}
	if ev := h.events(); len(ev) == 0 || ev[0] != "Normal Rollout rolling fraud from version 7 to 8" {
		t.Errorf("events %v", ev)
	}
}

func TestRegistryOutageLeavesARunningModelAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.reconcile()
	h.markReady("fraud", 2)
	h.reconcile()
	before := h.mustDeployment("fraud").ResourceVersion

	h.reg.fail(errors.New("connection refused"))
	res := h.reconcile()

	if h.mustDeployment("fraud").ResourceVersion != before {
		t.Error("an outage must not touch the Deployment")
	}
	md := h.md()
	if md.Status.ResolvedVersion != "7" || md.Status.Phase != v1alpha1.PhaseAvailable {
		t.Errorf("a working model should stay Available: %+v", md.Status)
	}
	if c := condition(md, v1alpha1.ConditionRegistryResolved); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Unavailable" {
		t.Errorf("RegistryResolved %+v", c)
	}
	if res.RequeueAfter != registryRetry {
		t.Errorf("should retry soon, got %v", res.RequeueAfter)
	}
}

func TestRegistryOutageAtTheStartCreatesNothingAndSaysSo(t *testing.T) {
	h := newHarness(t, nil)
	h.reg.fail(errors.New("connection refused"))
	h.reconcile()

	if _, ok := h.deployment("fraud"); ok {
		t.Error("no model version is known, so no Deployment may be created")
	}
	if h.md().Status.Phase != v1alpha1.PhaseDegraded {
		t.Errorf("phase %q", h.md().Status.Phase)
	}
}

func TestAnUnknownModelIsReportedAsNotFound(t *testing.T) {
	h := newHarness(t, func(s *v1alpha1.ModelDeploymentSpec) { s.Model = v1alpha1.ModelRef{Name: "fraud", Version: "99"} })
	h.reconcile()
	if c := condition(h.md(), v1alpha1.ConditionRegistryResolved); c == nil || c.Reason != "NotFound" {
		t.Errorf("RegistryResolved %+v", c)
	}
}

func TestAnInvalidSpecIsReportedAndBuildsNothing(t *testing.T) {
	h := newHarness(t, func(s *v1alpha1.ModelDeploymentSpec) { s.Model.Version = "7" }) // alias and version together
	res := h.reconcile()

	md := h.md()
	if md.Status.Phase != v1alpha1.PhaseDegraded {
		t.Errorf("phase %q", md.Status.Phase)
	}
	if c := condition(md, v1alpha1.ConditionSpecValid); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "InvalidSpec" {
		t.Errorf("SpecValid %+v", c)
	}
	if _, ok := h.deployment("fraud"); ok {
		t.Error("an invalid spec must not create a Deployment")
	}
	if res.RequeueAfter != 0 {
		t.Error("an invalid spec has nothing to retry; the next edit triggers a reconcile")
	}
}

func TestCanaryGetsItsShareOfThePods(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	h.setReplicas("fraud", 4) // the autoscaler has scaled stable to four
	res := h.reconcile()

	canary := h.mustDeployment("fraud-canary")
	if *canary.Spec.Replicas != 1 {
		t.Errorf("1 canary pod beside 4 stable pods is a 20%% share, got %d", *canary.Spec.Replicas)
	}
	if envOf(canary)["MODELSHIP_MODEL_VERSION"] != "8" || envOf(canary)["MODELSHIP_TRACK"] != "canary" {
		t.Errorf("canary env %v", envOf(canary))
	}
	md := h.md()
	if md.Status.CanaryVersion != "8" || md.Status.CanaryStartedAt == nil {
		t.Errorf("status %+v", md.Status)
	}
	if c := condition(md, v1alpha1.ConditionCanaryHealthy); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != "Progressing" {
		t.Errorf("CanaryHealthy %+v", c)
	}
	if res.RequeueAfter != canaryPoll {
		t.Errorf("a canary being watched should be rechecked every %v, got %v", canaryPoll, res.RequeueAfter)
	}

	h.setReplicas("fraud", 8) // load grows; the canary follows
	h.reconcile()
	if got := *h.mustDeployment("fraud-canary").Spec.Replicas; got != 2 {
		t.Errorf("canary should follow the stable pod count, got %d", got)
	}
}

func TestACanaryWithAReadyPodIsHealthy(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	h.markReady("fraud", 2)
	h.markReady("fraud-canary", 1)
	res := h.reconcile()

	md := h.md()
	if c := condition(md, v1alpha1.ConditionCanaryHealthy); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("CanaryHealthy %+v", c)
	}
	if md.Status.Phase != v1alpha1.PhaseAvailable || md.Status.CanaryReadyReplicas != 1 || md.Status.CanaryUnhealthySince != nil {
		t.Errorf("status %+v", md.Status)
	}
	if res.RequeueAfter != time.Minute {
		t.Errorf("a healthy canary needs no fast polling, got %v", res.RequeueAfter)
	}
}

func TestACanaryThatNeverBecomesReadyIsRolledBack(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	h.markReady("fraud", 2)
	h.reconcile()
	h.events()

	h.advance(119 * time.Second)
	h.reconcile()
	if _, ok := h.deployment("fraud-canary"); !ok {
		t.Fatal("the canary was removed before its deadline")
	}

	h.advance(2 * time.Second)
	h.reconcile()
	if _, ok := h.deployment("fraud-canary"); ok {
		t.Fatal("the canary should be gone after the deadline")
	}
	md := h.md()
	if md.Status.Phase != v1alpha1.PhaseRolledBack || md.Status.RolledBackVersion != "8" || md.Status.CanaryVersion != "" {
		t.Errorf("status %+v", md.Status)
	}
	if c := condition(md, v1alpha1.ConditionCanaryHealthy); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "ProgressDeadlineExceeded" {
		t.Errorf("CanaryHealthy %+v", c)
	}
	if got := md.Status.ReadyReplicas; got != 2 {
		t.Errorf("stable keeps serving through a rollback, ready = %d", got)
	}
	found := false
	for _, e := range h.events() {
		if len(e) > 20 && e[:len("Warning CanaryRolledBack")] == "Warning CanaryRolledBack" {
			found = true
		}
	}
	if !found {
		t.Error("a rollback must be announced as a Warning event")
	}
}

func TestARolledBackVersionIsNotRetriedUntilTheSpecChanges(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 30))
	h.reconcile()
	h.markReady("fraud", 2)
	h.advance(31 * time.Second)
	h.reconcile() // rolled back

	for i := 0; i < 3; i++ {
		h.advance(time.Minute)
		h.reconcile()
		if _, ok := h.deployment("fraud-canary"); ok {
			t.Fatal("a version that already failed must not be redeployed")
		}
	}
	if h.md().Status.Phase != v1alpha1.PhaseRolledBack {
		t.Errorf("phase %q", h.md().Status.Phase)
	}

	h.updateSpec(withCanary("9", 20, 30))
	h.reconcile()
	if _, ok := h.deployment("fraud-canary"); !ok {
		t.Fatal("asking for a different version should start a new canary")
	}
	if md := h.md(); md.Status.CanaryVersion != "9" || md.Status.RolledBackVersion != "" {
		t.Errorf("status %+v", md.Status)
	}
}

func TestAHealthyCanaryThatBlipsIsNotRolledBack(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	h.markReady("fraud", 2)
	h.markReady("fraud-canary", 1)
	h.advance(10 * time.Minute) // long past the deadline, but healthy
	h.reconcile()

	h.markReady("fraud-canary", 0) // its pod restarts
	h.reconcile()
	h.advance(60 * time.Second)
	h.reconcile()
	if _, ok := h.deployment("fraud-canary"); !ok {
		t.Fatal("a brief blip in a long-healthy canary must not roll it back")
	}

	h.advance(61 * time.Second) // now it has been unready for the whole deadline
	h.reconcile()
	if _, ok := h.deployment("fraud-canary"); ok {
		t.Fatal("a canary with no ready pod for the full deadline should be rolled back")
	}
}

func TestRemovingTheCanaryFromTheSpecDeletesIt(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	h.updateSpec(func(s *v1alpha1.ModelDeploymentSpec) { s.Canary = nil })
	h.reconcile()

	if _, ok := h.deployment("fraud-canary"); ok {
		t.Fatal("canary should be deleted")
	}
	md := h.md()
	if md.Status.CanaryVersion != "" || condition(md, v1alpha1.ConditionCanaryHealthy) != nil {
		t.Errorf("status %+v", md.Status)
	}
}

func TestACanaryThatResolvesToTheStableVersionIsSkipped(t *testing.T) {
	h := newHarness(t, func(s *v1alpha1.ModelDeploymentSpec) {
		s.Canary = &v1alpha1.Canary{Model: v1alpha1.ModelRef{Name: "fraud", Alias: "champion"}, Percent: 10, ProgressDeadlineSeconds: 60}
	})
	h.reconcile()
	if _, ok := h.deployment("fraud-canary"); ok {
		t.Fatal("comparing a version with itself is pointless")
	}
	if c := condition(h.md(), v1alpha1.ConditionCanaryHealthy); c == nil || c.Reason != "SameAsStable" {
		t.Errorf("CanaryHealthy %+v", c)
	}
}

func TestRegistryTroubleKeepsARunningCanary(t *testing.T) {
	h := newHarness(t, func(s *v1alpha1.ModelDeploymentSpec) {
		s.Canary = &v1alpha1.Canary{Model: v1alpha1.ModelRef{Name: "fraud", Alias: "challenger"}, Percent: 10, ProgressDeadlineSeconds: 60}
	})
	h.reconcile()
	h.markReady("fraud", 2)
	h.markReady("fraud-canary", 1)
	h.reconcile()

	// The stable lookup still works, only the canary alias disappears.
	delete(h.reg.models, "fraud||challenger")
	res := h.reconcile()
	if _, ok := h.deployment("fraud-canary"); !ok {
		t.Fatal("a lookup failure must not delete a canary that is running")
	}
	if c := condition(h.md(), v1alpha1.ConditionCanaryHealthy); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != "NotFound" {
		t.Errorf("CanaryHealthy %+v", c)
	}
	if res.RequeueAfter != registryRetry {
		t.Errorf("got %v", res.RequeueAfter)
	}
}

func TestAMissingOrDeletedResourceIsIgnored(t *testing.T) {
	h := newHarness(t, nil)
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ml", Name: "gone"}})
	if err != nil || res != (ctrl.Result{}) {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestForeignCanarySurvivesCleanup(t *testing.T) {
	h := newHarness(t, nil)
	foreign := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "fraud-canary", Namespace: "ml", UID: "another"}}
	if err := h.c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.mustDeployment("fraud-canary"); got.UID != foreign.UID || len(got.OwnerReferences) != 0 {
		t.Fatalf("unrelated canary changed: %+v", got.ObjectMeta)
	}
}

func TestOldReadyPodDoesNotMakeReplacementCanaryHealthy(t *testing.T) {
	h := newHarness(t, withCanary("8", 20, 120))
	h.reconcile()
	dep := h.mustDeployment("fraud-canary")
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1}
	if err := h.c.Status().Update(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if got := h.md().Status; got.CanaryReadyReplicas != 0 || got.CanaryUnhealthySince == nil {
		t.Fatalf("old ready pod counted for current revision: %+v", got)
	}
}
