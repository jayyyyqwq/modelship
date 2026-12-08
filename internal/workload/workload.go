// Package workload builds the Kubernetes objects a ModelDeployment turns into. It has no client and no
// side effects, so everything the operator would create can be inspected and tested without a cluster.
package workload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/jayyyyqwq/modelship/api/v1alpha1"
)

// Labels and annotations the operator sets.
const (
	LabelName         = "app.kubernetes.io/name"
	LabelManagedBy    = "app.kubernetes.io/managed-by"
	LabelTrack        = "modelship.dev/track"
	AnnotationVersion = "modelship.dev/model-version"
	AnnotationHash    = "modelship.dev/spec-hash"
	ManagedBy         = "modelship"
	ContainerName     = "model"
	PortName          = "http"
)

// Track says which version a Deployment serves.
type Track string

const (
	Stable Track = "stable"
	Canary Track = "canary"
)

// Model is a resolved model version a pod should load.
type Model struct {
	Name    string
	Version string
	URI     string
}

// Validate checks a spec the way the CRD does, so a spec that slipped past admission (or an older CRD) is
// reported clearly instead of producing broken objects.
func Validate(spec v1alpha1.ModelDeploymentSpec) error {
	var problems []string
	if strings.TrimSpace(spec.Image) == "" {
		problems = append(problems, "image is required")
	}
	problems = append(problems, validateRef("model", spec.Model)...)
	if spec.Port < 1 || spec.Port > 65535 {
		problems = append(problems, "port must be between 1 and 65535")
	}
	if !strings.HasPrefix(spec.HealthPath, "/") {
		problems = append(problems, "healthPath must start with /")
	}
	if spec.Replicas.Min < 1 || spec.Replicas.Max < spec.Replicas.Min {
		problems = append(problems, "replicas need 1 <= min <= max")
	}
	if t := spec.Replicas.TargetCPUUtilization; t < 1 || t > 100 {
		problems = append(problems, "replicas.targetCPUUtilization must be between 1 and 100")
	}
	if c := spec.Canary; c != nil {
		problems = append(problems, validateRef("canary.model", c.Model)...)
		if c.Percent < 1 || c.Percent > 50 {
			problems = append(problems, "canary.percent must be between 1 and 50")
		}
		if c.ProgressDeadlineSeconds < 10 {
			problems = append(problems, "canary.progressDeadlineSeconds must be at least 10")
		}
		if c.Model.Name == spec.Model.Name && c.Model.Version != "" && c.Model.Version == spec.Model.Version {
			problems = append(problems, "canary.model is the same version as model")
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func validateRef(field string, ref v1alpha1.ModelRef) []string {
	var problems []string
	if strings.TrimSpace(ref.Name) == "" {
		problems = append(problems, field+".name is required")
	}
	if (ref.Version == "") == (ref.Alias == "") {
		problems = append(problems, field+" needs exactly one of version and alias")
	}
	return problems
}

// DeploymentName is the Deployment for a track.
func DeploymentName(md *v1alpha1.ModelDeployment, track Track) string {
	if track == Canary {
		return md.Name + "-canary"
	}
	return md.Name
}

// ServiceSelector matches the pods of both tracks, which is what spreads traffic across them.
func ServiceSelector(md *v1alpha1.ModelDeployment) map[string]string {
	return map[string]string{LabelName: md.Name, LabelManagedBy: ManagedBy}
}

// podLabels are the labels on a track's pods; the Deployment selector uses all of them.
func podLabels(md *v1alpha1.ModelDeployment, track Track) map[string]string {
	return map[string]string{LabelName: md.Name, LabelManagedBy: ManagedBy, LabelTrack: string(track)}
}

// CanaryReplicas is how many canary pods give the canary roughly percent of all pods when stable runs
// stable pods: ceil(stable * percent / (100 - percent)), and at least one.
func CanaryReplicas(stable, percent int32) int32 {
	if percent < 1 {
		return 0
	}
	if percent >= 100 {
		percent = 99
	}
	if stable < 1 {
		stable = 1
	}
	n := (stable*percent + (100 - percent) - 1) / (100 - percent)
	if n < 1 {
		n = 1
	}
	return n
}

// BuildDeployment returns the Deployment for one track. registryURI, if not empty, is passed to the pods so
// the serving container can fetch the model.
func BuildDeployment(md *v1alpha1.ModelDeployment, track Track, m Model, replicas int32, registryURI string) *appsv1.Deployment {
	labels := podLabels(md, track)
	env := []corev1.EnvVar{
		{Name: "MODELSHIP_MODEL_NAME", Value: m.Name},
		{Name: "MODELSHIP_MODEL_VERSION", Value: m.Version},
		{Name: "MODELSHIP_MODEL_URI", Value: m.URI},
		{Name: "MODELSHIP_TRACK", Value: string(track)},
	}
	if registryURI != "" {
		env = append(env, corev1.EnvVar{Name: "MLFLOW_TRACKING_URI", Value: registryURI})
	}
	probe := func() *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: md.Spec.HealthPath, Port: intstr.FromString(PortName),
		}}}
	}
	ready, live, startup := probe(), probe(), probe()
	ready.PeriodSeconds = 5
	live.PeriodSeconds, live.FailureThreshold = 10, 3
	// Loading a model can be slow: allow up to five minutes before liveness takes over.
	startup.PeriodSeconds, startup.FailureThreshold = 5, 60

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DeploymentName(md, track),
			Namespace: md.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			// Never drop below the current capacity while a new model version rolls out.
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: map[string]string{AnnotationVersion: m.Version},
				},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  ContainerName,
						Image: md.Spec.Image,
						Ports: []corev1.ContainerPort{{Name: PortName, ContainerPort: md.Spec.Port}},
						Env:   env,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						ReadinessProbe: ready,
						LivenessProbe:  live,
						StartupProbe:   startup,
						Resources:      md.Spec.Resources,
					}},
				},
			},
		},
	}
}

// BuildService returns the Service in front of both tracks.
func BuildService(md *v1alpha1.ModelDeployment) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      md.Name,
			Namespace: md.Namespace,
			Labels:    map[string]string{LabelName: md.Name, LabelManagedBy: ManagedBy},
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: ServiceSelector(md),
			Ports: []corev1.ServicePort{{
				Name:       PortName,
				Port:       md.Spec.Port,
				TargetPort: intstr.FromString(PortName),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// BuildHPA returns the autoscaler for the stable Deployment. The canary is sized from the stable pod count
// instead, so it tracks whatever the autoscaler decides.
func BuildHPA(md *v1alpha1.ModelDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      md.Name,
			Namespace: md.Namespace,
			Labels:    map[string]string{LabelName: md.Name, LabelManagedBy: ManagedBy},
		},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: "apps/v1", Kind: "Deployment", Name: DeploymentName(md, Stable),
			},
			MinReplicas: ptr.To(md.Spec.Replicas.Min),
			MaxReplicas: md.Spec.Replicas.Max,
			Metrics: []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{
					Name: corev1.ResourceCPU,
					Target: autoscalingv2.MetricTarget{
						Type:               autoscalingv2.UtilizationMetricType,
						AverageUtilization: ptr.To(md.Spec.Replicas.TargetCPUUtilization),
					},
				},
			}},
		},
	}
}

// Describe is a one-line summary used in logs and events.
func Describe(m Model) string {
	return fmt.Sprintf("%s version %s", m.Name, m.Version)
}

// SpecHash fingerprints the parts of a Deployment the operator manages (pod template and strategy). It is
// stored on the Deployment so the controller can tell "I need to change this" from "the API server merely
// added defaults", and so avoids rewriting objects on every reconcile.
func SpecHash(d *appsv1.Deployment) string {
	raw, _ := json.Marshal(struct {
		Template corev1.PodTemplateSpec
		Strategy appsv1.DeploymentStrategy
	}{d.Spec.Template, d.Spec.Strategy})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}
