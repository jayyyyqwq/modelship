// Package controller reconciles ModelDeployments into Deployments, a Service, an autoscaler and an
// optional canary.
package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/jayyyyqwq/modelship/api/v1alpha1"
	"github.com/jayyyyqwq/modelship/internal/registry"
	"github.com/jayyyyqwq/modelship/internal/workload"
)

const (
	registryRetry       = 30 * time.Second
	canaryPoll          = 10 * time.Second
	defaultResolveEvery = time.Minute
)

// ModelDeploymentReconciler makes the cluster match a ModelDeployment.
type ModelDeploymentReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Registry registry.Registry
	Recorder record.EventRecorder

	// RegistryURI is passed to pods as MLFLOW_TRACKING_URI so they can fetch the model.
	RegistryURI string
	// ResolveEvery is how often an alias is looked up again, so a moved alias rolls out.
	ResolveEvery time.Duration
	// Now is the clock; tests replace it.
	Now func() time.Time
}

// +kubebuilder:rbac:groups=modelship.dev,resources=modeldeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=modelship.dev,resources=modeldeployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile implements the controller loop for one ModelDeployment.
func (r *ModelDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var md v1alpha1.ModelDeployment
	if err := r.Get(ctx, req.NamespacedName, &md); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !md.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // children are garbage collected through their owner reference
	}

	before := md.Status.DeepCopy()
	md.Status.ObservedGeneration = md.Generation

	result, err := r.reconcile(ctx, &md)

	if !equality.Semantic.DeepEqual(before, &md.Status) {
		if updateErr := r.Status().Update(ctx, &md); updateErr != nil && err == nil {
			err = updateErr
		}
	}
	return result, err
}

func (r *ModelDeploymentReconciler) reconcile(ctx context.Context, md *v1alpha1.ModelDeployment) (ctrl.Result, error) {
	st := &md.Status

	if err := workload.Validate(md.Spec); err != nil {
		st.Phase = v1alpha1.PhaseDegraded
		r.setCondition(md, v1alpha1.ConditionSpecValid, metav1.ConditionFalse, "InvalidSpec", err.Error())
		r.event(md, corev1.EventTypeWarning, "InvalidSpec", err.Error())
		return ctrl.Result{}, nil // nothing to retry: a new spec triggers a new reconcile
	}
	r.setCondition(md, v1alpha1.ConditionSpecValid, metav1.ConditionTrue, "Valid", "the spec is valid")

	stable, err := r.Registry.Resolve(ctx, md.Spec.Model.Name, md.Spec.Model.Version, md.Spec.Model.Alias)
	if err != nil {
		// Leave whatever is running alone: a registry outage must not take a working model down.
		r.setCondition(md, v1alpha1.ConditionRegistryResolved, metav1.ConditionFalse, registryReason(err), err.Error())
		r.event(md, corev1.EventTypeWarning, "RegistryError", err.Error())
		if st.ResolvedVersion == "" {
			st.Phase = v1alpha1.PhaseDegraded
		}
		return ctrl.Result{RequeueAfter: registryRetry}, nil
	}
	r.setCondition(md, v1alpha1.ConditionRegistryResolved, metav1.ConditionTrue, "Resolved",
		"resolved "+workload.Describe(workload.Model{Name: stable.Name, Version: stable.Version}))
	if st.ResolvedVersion != "" && st.ResolvedVersion != stable.Version {
		r.event(md, corev1.EventTypeNormal, "Rollout", "rolling "+md.Name+" from version "+st.ResolvedVersion+" to "+stable.Version)
	}

	model := workload.Model{Name: stable.Name, Version: stable.Version, URI: stable.URI}
	// The stable replica count is set only when the Deployment is created. After that the autoscaler owns it.
	stableDep, err := r.applyDeployment(ctx, md, workload.Stable, model, md.Spec.Replicas.Min)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyService(ctx, md); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyHPA(ctx, md); err != nil {
		return ctrl.Result{}, err
	}
	st.ResolvedVersion, st.ResolvedURI = stable.Version, stable.URI
	st.ReadyReplicas, err = r.readyForRevision(ctx, stableDep)
	if err != nil {
		return ctrl.Result{}, err
	}

	requeue, err := r.reconcileCanary(ctx, md, stable, replicasOf(stableDep, md.Spec.Replicas.Min))
	if err != nil {
		return ctrl.Result{}, err
	}

	r.setAvailability(md)
	st.Phase = phaseOf(md)

	every := r.ResolveEvery
	if every <= 0 {
		every = defaultResolveEvery
	}
	if requeue > 0 && requeue < every {
		every = requeue
	}
	return ctrl.Result{RequeueAfter: every}, nil
}

// reconcileCanary runs, checks, rolls back or removes the canary. It returns how soon to look again.
func (r *ModelDeploymentReconciler) reconcileCanary(ctx context.Context, md *v1alpha1.ModelDeployment, stable registry.Resolved, stableReplicas int32) (time.Duration, error) {
	st := &md.Status
	c := md.Spec.Canary

	if c == nil {
		st.RolledBackVersion = "" // removing the canary also clears a remembered rollback
		clearCanary(st)
		meta.RemoveStatusCondition(&st.Conditions, v1alpha1.ConditionCanaryHealthy)
		return 0, r.deleteCanary(ctx, md)
	}

	cand, err := r.Registry.Resolve(ctx, c.Model.Name, c.Model.Version, c.Model.Alias)
	if err != nil {
		r.setCondition(md, v1alpha1.ConditionCanaryHealthy, metav1.ConditionUnknown, registryReason(err), "cannot resolve the canary: "+err.Error())
		r.event(md, corev1.EventTypeWarning, "CanaryRegistryError", err.Error())
		return registryRetry, nil // keep any canary that is already running
	}

	switch {
	case cand.Name == stable.Name && cand.Version == stable.Version:
		clearCanary(st)
		r.setCondition(md, v1alpha1.ConditionCanaryHealthy, metav1.ConditionFalse, "SameAsStable", "the canary resolves to the stable version, so there is nothing to compare")
		return 0, r.deleteCanary(ctx, md)
	case cand.Version == st.RolledBackVersion:
		clearCanary(st)
		r.setCondition(md, v1alpha1.ConditionCanaryHealthy, metav1.ConditionFalse, "RolledBack",
			"version "+cand.Version+" missed its deadline and was removed; pick another version, or remove and re-add the canary to retry")
		return 0, r.deleteCanary(ctx, md)
	}

	now := metav1.NewTime(r.now())
	if st.CanaryVersion != cand.Version {
		// A new candidate restarts the clock and forgets any earlier rollback.
		st.CanaryVersion, st.CanaryStartedAt, st.CanaryUnhealthySince = cand.Version, &now, &now
		st.RolledBackVersion = ""
		r.event(md, corev1.EventTypeNormal, "CanaryStarted", "starting canary version "+cand.Version)
	}

	model := workload.Model{Name: cand.Name, Version: cand.Version, URI: cand.URI}
	dep, err := r.applyDeployment(ctx, md, workload.Canary, model, workload.CanaryReplicas(stableReplicas, c.Percent))
	if err != nil {
		return 0, err
	}
	st.CanaryReadyReplicas, err = r.readyForRevision(ctx, dep)
	if err != nil {
		return 0, err
	}

	if st.CanaryReadyReplicas >= 1 {
		st.CanaryUnhealthySince = nil
		r.setCondition(md, v1alpha1.ConditionCanaryHealthy, metav1.ConditionTrue, "CanaryReady", "the canary has a ready pod")
		return 0, nil
	}

	if st.CanaryUnhealthySince == nil {
		st.CanaryUnhealthySince = &now
	}
	deadline := time.Duration(c.ProgressDeadlineSeconds) * time.Second
	if waited := now.Sub(st.CanaryUnhealthySince.Time); waited >= deadline {
		msg := "canary version " + cand.Version + " had no ready pod for " + waited.Round(time.Second).String() + "; rolled back"
		st.RolledBackVersion = cand.Version
		clearCanary(st)
		r.setCondition(md, v1alpha1.ConditionCanaryHealthy, metav1.ConditionFalse, "ProgressDeadlineExceeded", msg)
		r.event(md, corev1.EventTypeWarning, "CanaryRolledBack", msg)
		return 0, r.deleteCanary(ctx, md)
	}
	r.setCondition(md, v1alpha1.ConditionCanaryHealthy, metav1.ConditionUnknown, "Progressing", "waiting for a canary pod to become ready")
	return canaryPoll, nil
}

// readyForRevision excludes old pods while a Deployment rolls between templates.
func (r *ModelDeploymentReconciler) readyForRevision(ctx context.Context, dep *appsv1.Deployment) (int32, error) {
	status := dep.Status
	if status.ObservedGeneration != dep.Generation || status.UpdatedReplicas == 0 || status.ReadyReplicas == 0 {
		return 0, nil
	}
	if status.UpdatedReplicas == status.Replicas {
		return status.ReadyReplicas, nil
	}
	var sets appsv1.ReplicaSetList
	if err := r.List(ctx, &sets, client.InNamespace(dep.Namespace), client.MatchingLabels(dep.Spec.Selector.MatchLabels)); err != nil {
		return 0, err
	}
	var ready int32
	for i := range sets.Items {
		rs := &sets.Items[i]
		if metav1.IsControlledBy(rs, dep) && rs.Spec.Template.Annotations[workload.AnnotationHash] == dep.Spec.Template.Annotations[workload.AnnotationHash] {
			ready += rs.Status.ReadyReplicas
		}
	}
	return ready, nil
}

// applyDeployment creates or updates one track's Deployment and returns it with its observed status.
func (r *ModelDeploymentReconciler) applyDeployment(ctx context.Context, md *v1alpha1.ModelDeployment, track workload.Track, m workload.Model, replicas int32) (*appsv1.Deployment, error) {
	desired := workload.BuildDeployment(md, track, m, replicas, r.RegistryURI)
	hash := workload.SpecHash(desired)
	desired.Spec.Template.Annotations[workload.AnnotationHash] = hash

	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		if dep.ResourceVersion != "" && !metav1.IsControlledBy(dep, md) {
			return fmt.Errorf("existing %s is not owned by this ModelDeployment", dep.Name)
		}
		if dep.ResourceVersion == "" { // not created yet
			dep.Spec = desired.Spec
		} else {
			if dep.Annotations[workload.AnnotationHash] != hash || dep.Spec.Template.Annotations[workload.AnnotationHash] != hash {
				dep.Spec.Template = desired.Spec.Template
				dep.Spec.Strategy = desired.Spec.Strategy
			}
			if track == workload.Canary {
				dep.Spec.Replicas = desired.Spec.Replicas // the operator sizes the canary; the autoscaler sizes stable
			}
		}
		dep.Labels = desired.Labels
		if dep.Annotations == nil {
			dep.Annotations = map[string]string{}
		}
		dep.Annotations[workload.AnnotationHash] = hash
		return controllerutil.SetControllerReference(md, dep, r.Scheme, controllerutil.WithBlockOwnerDeletion(false))
	})
	return dep, err
}

func (r *ModelDeploymentReconciler) applyService(ctx context.Context, md *v1alpha1.ModelDeployment) error {
	desired := workload.BuildService(md)
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		if svc.ResourceVersion != "" && !metav1.IsControlledBy(svc, md) {
			return fmt.Errorf("existing %s is not owned by this ModelDeployment", svc.Name)
		}
		svc.Labels = desired.Labels
		svc.Spec.Type = desired.Spec.Type
		svc.Spec.Selector = desired.Spec.Selector
		if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != desired.Spec.Ports[0].Port || svc.Spec.Ports[0].TargetPort != desired.Spec.Ports[0].TargetPort {
			svc.Spec.Ports = desired.Spec.Ports // keeps the cluster IP the API server assigned
		}
		return controllerutil.SetControllerReference(md, svc, r.Scheme, controllerutil.WithBlockOwnerDeletion(false))
	})
	return err
}

func (r *ModelDeploymentReconciler) applyHPA(ctx context.Context, md *v1alpha1.ModelDeployment) error {
	desired := workload.BuildHPA(md)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, hpa, func() error {
		if hpa.ResourceVersion != "" && !metav1.IsControlledBy(hpa, md) {
			return fmt.Errorf("existing %s is not owned by this ModelDeployment", hpa.Name)
		}
		hpa.Labels = desired.Labels
		if !equality.Semantic.DeepEqual(hpa.Spec, desired.Spec) {
			hpa.Spec = desired.Spec
		}
		return controllerutil.SetControllerReference(md, hpa, r.Scheme, controllerutil.WithBlockOwnerDeletion(false))
	})
	return err
}

func (r *ModelDeploymentReconciler) deleteCanary(ctx context.Context, md *v1alpha1.ModelDeployment) error {
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: workload.DeploymentName(md, workload.Canary), Namespace: md.Namespace}}
	if err := r.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(dep, md) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, dep, client.Preconditions{UID: &dep.UID, ResourceVersion: &dep.ResourceVersion}))
}

func (r *ModelDeploymentReconciler) setAvailability(md *v1alpha1.ModelDeployment) {
	if md.Status.ReadyReplicas >= 1 {
		r.setCondition(md, v1alpha1.ConditionAvailable, metav1.ConditionTrue, "StableReady", "the stable version has a ready pod")
		return
	}
	r.setCondition(md, v1alpha1.ConditionAvailable, metav1.ConditionFalse, "NoReadyPods", "no stable pod is ready yet")
}

func phaseOf(md *v1alpha1.ModelDeployment) string {
	st := &md.Status
	switch {
	case st.ReadyReplicas == 0:
		return v1alpha1.PhaseProgressing
	case md.Spec.Canary != nil && st.CanaryVersion == "" && st.RolledBackVersion != "":
		return v1alpha1.PhaseRolledBack
	case md.Spec.Canary != nil && st.CanaryVersion != "" && st.CanaryUnhealthySince != nil:
		return v1alpha1.PhaseProgressing
	default:
		return v1alpha1.PhaseAvailable
	}
}

func clearCanary(st *v1alpha1.ModelDeploymentStatus) {
	st.CanaryVersion, st.CanaryReadyReplicas, st.CanaryStartedAt, st.CanaryUnhealthySince = "", 0, nil, nil
}

func replicasOf(dep *appsv1.Deployment, fallback int32) int32 {
	if dep.Spec.Replicas != nil {
		return *dep.Spec.Replicas
	}
	return fallback
}

func registryReason(err error) string {
	if errors.Is(err, registry.ErrNotFound) {
		return "NotFound"
	}
	return "Unavailable"
}

func (r *ModelDeploymentReconciler) setCondition(md *v1alpha1.ModelDeployment, kind string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type: kind, Status: status, Reason: reason, Message: message, ObservedGeneration: md.Generation,
	})
}

func (r *ModelDeploymentReconciler) event(md *v1alpha1.ModelDeployment, kind, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(md, kind, reason, message)
	}
}

func (r *ModelDeploymentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager registers the controller. Spec changes reconcile the resource, and so does any change to
// the objects it owns.
func (r *ModelDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.ModelDeployment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
		Complete(r)
}
