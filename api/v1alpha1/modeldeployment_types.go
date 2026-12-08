package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Phases a ModelDeployment moves through.
const (
	PhasePending     = "Pending"     // nothing is running yet
	PhaseProgressing = "Progressing" // pods are starting, or a canary is being checked
	PhaseAvailable   = "Available"   // the stable version is serving
	PhaseDegraded    = "Degraded"    // the spec is invalid, or the registry has never answered
	PhaseRolledBack  = "RolledBack"  // a canary missed its deadline and was removed
)

// Condition types reported in status.conditions.
const (
	ConditionSpecValid        = "SpecValid"
	ConditionRegistryResolved = "RegistryResolved"
	ConditionAvailable        = "Available"
	ConditionCanaryHealthy    = "CanaryHealthy"
)

// ModelRef names a model in the registry. Set exactly one of Version and Alias.
// +kubebuilder:validation:XValidation:rule="has(self.version) != has(self.alias)",message="set exactly one of version and alias"
type ModelRef struct {
	// Name of the registered model.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Version pins an exact registry version, for example "7".
	// +optional
	Version string `json:"version,omitempty"`

	// Alias follows a registry alias, for example "champion". When the alias
	// moves to another version the operator rolls the Deployment forward.
	// +optional
	Alias string `json:"alias,omitempty"`
}

// Replicas bounds autoscaling of the stable version.
// +kubebuilder:validation:XValidation:rule="self.min <= self.max",message="min must not exceed max"
type Replicas struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Min int32 `json:"min,omitempty"`

	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	Max int32 `json:"max,omitempty"`

	// TargetCPUUtilization is the average CPU, as a percentage of the request, that the autoscaler aims for.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=70
	TargetCPUUtilization int32 `json:"targetCPUUtilization,omitempty"`
}

// Canary runs a second model version next to the stable one, with a share of the pods.
type Canary struct {
	// Model is the candidate version.
	Model ModelRef `json:"model"`

	// Percent of pods, and so roughly of traffic, that serve the candidate.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=10
	Percent int32 `json:"percent,omitempty"`

	// ProgressDeadlineSeconds is how long the candidate has to get a pod ready before it is rolled back.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:default=180
	ProgressDeadlineSeconds int32 `json:"progressDeadlineSeconds,omitempty"`
}

// ModelDeploymentSpec describes a served model.
type ModelDeploymentSpec struct {
	// Image of the serving container. It must listen on Port and answer HealthPath.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Model to serve. The operator resolves it against the registry configured on the operator.
	Model ModelRef `json:"model"`

	// Port the serving container listens on.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	Port int32 `json:"port,omitempty"`

	// HealthPath is the HTTP path used for readiness and liveness probes.
	// +kubebuilder:default="/healthz"
	HealthPath string `json:"healthPath,omitempty"`

	// +kubebuilder:default={min:1,max:3,targetCPUUtilization:70}
	Replicas Replicas `json:"replicas,omitempty"`

	// Resources of the serving container. Set CPU requests, or CPU-based autoscaling has nothing to measure.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Canary, when set, runs a candidate version alongside the stable one.
	// +optional
	Canary *Canary `json:"canary,omitempty"`
}

// ModelDeploymentStatus is what the operator observed.
type ModelDeploymentStatus struct {
	// Phase summarises the state; see the Phase constants.
	Phase string `json:"phase,omitempty"`

	// ResolvedVersion and ResolvedURI are the stable model the pods were told to load.
	ResolvedVersion string `json:"resolvedVersion,omitempty"`
	ResolvedURI     string `json:"resolvedURI,omitempty"`

	// ReadyReplicas of the stable Deployment.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// CanaryVersion is the candidate currently running, if any.
	CanaryVersion       string `json:"canaryVersion,omitempty"`
	CanaryReadyReplicas int32  `json:"canaryReadyReplicas,omitempty"`

	// CanaryStartedAt is when the current candidate was first deployed; the progress deadline counts from here.
	CanaryStartedAt *metav1.Time `json:"canaryStartedAt,omitempty"`

	// CanaryUnhealthySince is when the candidate last had no ready pod. The deadline counts from here, so a
	// healthy candidate that restarts briefly is not rolled back. It is cleared as soon as a pod is ready.
	CanaryUnhealthySince *metav1.Time `json:"canaryUnhealthySince,omitempty"`

	// RolledBackVersion is a candidate that missed its deadline. It is not retried until the spec asks for another.
	RolledBackVersion string `json:"rolledBackVersion,omitempty"`

	// ObservedGeneration is the spec generation the status describes.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=md
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.resolvedVersion`
// +kubebuilder:printcolumn:name="Canary",type=string,JSONPath=`.status.canaryVersion`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ModelDeployment serves one registered model version, optionally with a canary.
type ModelDeployment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelDeploymentSpec   `json:"spec,omitempty"`
	Status ModelDeploymentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelDeploymentList is a list of ModelDeployments.
type ModelDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ModelDeployment{}, &ModelDeploymentList{})
}
