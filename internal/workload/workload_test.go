package workload

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jayyyyqwq/modelship/api/v1alpha1"
)

func sample() *v1alpha1.ModelDeployment {
	return &v1alpha1.ModelDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "fraud", Namespace: "ml"},
		Spec: v1alpha1.ModelDeploymentSpec{
			Image:      "ghcr.io/acme/model-server:1.4",
			Model:      v1alpha1.ModelRef{Name: "fraud", Alias: "champion"},
			Port:       8080,
			HealthPath: "/healthz",
			Replicas:   v1alpha1.Replicas{Min: 2, Max: 6, TargetCPUUtilization: 65},
		},
	}
}

func TestCanaryReplicasGivesTheRequestedShareOfAllPods(t *testing.T) {
	cases := []struct{ stable, percent, want int32 }{
		{4, 20, 1},    // 1 of 5 pods = 20%
		{8, 20, 2},    // 2 of 10
		{10, 10, 2},   // ceil(1.11): 2 of 12, the closest share at or above 10%
		{3, 10, 1},    // never zero
		{1, 50, 1},    // 1 of 2
		{6, 50, 6},    // equal numbers
		{0, 10, 1},    // no stable pods yet still gets one canary pod
		{4, 0, 0},     // no canary requested
		{4, 100, 396}, // clamped to 99 so the maths cannot divide by zero
	}
	for _, c := range cases {
		if got := CanaryReplicas(c.stable, c.percent); got != c.want {
			t.Errorf("CanaryReplicas(%d, %d) = %d, want %d", c.stable, c.percent, got, c.want)
		}
	}
}

func TestStableDeploymentCarriesTheResolvedModel(t *testing.T) {
	md := sample()
	dep := BuildDeployment(md, Stable, Model{Name: "fraud", Version: "7", URI: "s3://m/7"}, 2, "http://mlflow:5000")

	if dep.Name != "fraud" || dep.Namespace != "ml" || *dep.Spec.Replicas != 2 {
		t.Fatalf("unexpected deployment %s/%s replicas %d", dep.Namespace, dep.Name, *dep.Spec.Replicas)
	}
	env := map[string]string{}
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	want := map[string]string{
		"MODELSHIP_MODEL_NAME": "fraud", "MODELSHIP_MODEL_VERSION": "7", "MODELSHIP_MODEL_URI": "s3://m/7",
		"MODELSHIP_TRACK": "stable", "MLFLOW_TRACKING_URI": "http://mlflow:5000",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	if dep.Spec.Template.Annotations[AnnotationVersion] != "7" {
		t.Error("the pod template must record the model version")
	}
}

func TestRegistryURIIsOmittedWhenNotConfigured(t *testing.T) {
	dep := BuildDeployment(sample(), Stable, Model{Name: "fraud", Version: "7", URI: "u"}, 1, "")
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "MLFLOW_TRACKING_URI" {
			t.Fatal("MLFLOW_TRACKING_URI should not be set")
		}
	}
}

func TestSelectorsKeepTheTracksApartButTheServiceSpansBoth(t *testing.T) {
	md := sample()
	stable := BuildDeployment(md, Stable, Model{Version: "7"}, 1, "")
	canary := BuildDeployment(md, Canary, Model{Version: "8"}, 1, "")

	if canary.Name != "fraud-canary" {
		t.Fatalf("canary name %q", canary.Name)
	}
	if stable.Spec.Selector.MatchLabels[LabelTrack] != "stable" || canary.Spec.Selector.MatchLabels[LabelTrack] != "canary" {
		t.Fatal("each Deployment must select only its own track, or they would adopt each other's pods")
	}
	svc := BuildService(md)
	for k, v := range svc.Spec.Selector {
		if stable.Spec.Template.Labels[k] != v || canary.Spec.Template.Labels[k] != v {
			t.Errorf("service selector %s=%s must match both tracks", k, v)
		}
	}
	if _, ok := svc.Spec.Selector[LabelTrack]; ok {
		t.Error("the service must not select by track")
	}
}

func TestRolloutNeverReducesCapacity(t *testing.T) {
	dep := BuildDeployment(sample(), Stable, Model{Version: "7"}, 3, "")
	ru := dep.Spec.Strategy.RollingUpdate
	if ru.MaxUnavailable.IntValue() != 0 || ru.MaxSurge.IntValue() != 1 {
		t.Fatalf("maxUnavailable=%v maxSurge=%v", ru.MaxUnavailable, ru.MaxSurge)
	}
}

func TestPodsRunWithTheRestrictedSecurityProfile(t *testing.T) {
	spec := BuildDeployment(sample(), Stable, Model{Version: "7"}, 1, "").Spec.Template.Spec
	c := spec.Containers[0]
	if !*spec.SecurityContext.RunAsNonRoot || *spec.AutomountServiceAccountToken {
		t.Error("pods must run as non-root without a service account token")
	}
	if *c.SecurityContext.AllowPrivilegeEscalation || len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Error("containers must drop all capabilities and forbid privilege escalation")
	}
	if spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Error("seccomp profile must be RuntimeDefault")
	}
}

func TestProbesAllowForSlowModelLoading(t *testing.T) {
	c := BuildDeployment(sample(), Stable, Model{Version: "7"}, 1, "").Spec.Template.Spec.Containers[0]
	if c.StartupProbe.PeriodSeconds*c.StartupProbe.FailureThreshold < 300 {
		t.Error("startup probe should tolerate five minutes of model loading")
	}
	for name, p := range map[string]*corev1.Probe{"ready": c.ReadinessProbe, "live": c.LivenessProbe, "startup": c.StartupProbe} {
		if p.HTTPGet == nil || p.HTTPGet.Path != "/healthz" {
			t.Errorf("%s probe should GET /healthz", name)
		}
	}
}

func TestHPATargetsTheStableDeploymentWithTheSpecBounds(t *testing.T) {
	hpa := BuildHPA(sample())
	if hpa.Spec.ScaleTargetRef.Name != "fraud" || hpa.Spec.ScaleTargetRef.Kind != "Deployment" {
		t.Fatalf("scale target %+v", hpa.Spec.ScaleTargetRef)
	}
	if *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 6 {
		t.Fatalf("bounds %d..%d", *hpa.Spec.MinReplicas, hpa.Spec.MaxReplicas)
	}
	if *hpa.Spec.Metrics[0].Resource.Target.AverageUtilization != 65 {
		t.Fatal("CPU target not copied")
	}
}

func TestValidate(t *testing.T) {
	canary := func(c v1alpha1.Canary) func(*v1alpha1.ModelDeploymentSpec) {
		return func(s *v1alpha1.ModelDeploymentSpec) { s.Canary = &c }
	}
	okCanary := v1alpha1.Canary{Model: v1alpha1.ModelRef{Name: "fraud", Version: "8"}, Percent: 10, ProgressDeadlineSeconds: 60}

	cases := []struct {
		name   string
		mutate func(*v1alpha1.ModelDeploymentSpec)
		want   string // substring of the error; empty means valid
	}{
		{"valid", func(*v1alpha1.ModelDeploymentSpec) {}, ""},
		{"valid with canary", canary(okCanary), ""},
		{"no image", func(s *v1alpha1.ModelDeploymentSpec) { s.Image = " " }, "image is required"},
		{"no model name", func(s *v1alpha1.ModelDeploymentSpec) { s.Model.Name = "" }, "model.name is required"},
		{"neither version nor alias", func(s *v1alpha1.ModelDeploymentSpec) { s.Model.Alias = "" }, "exactly one of version and alias"},
		{"both version and alias", func(s *v1alpha1.ModelDeploymentSpec) { s.Model.Version = "3" }, "exactly one of version and alias"},
		{"bad port", func(s *v1alpha1.ModelDeploymentSpec) { s.Port = 0 }, "port must be"},
		{"health path", func(s *v1alpha1.ModelDeploymentSpec) { s.HealthPath = "healthz" }, "healthPath must start with /"},
		{"min above max", func(s *v1alpha1.ModelDeploymentSpec) { s.Replicas.Min = 9 }, "1 <= min <= max"},
		{"cpu target", func(s *v1alpha1.ModelDeploymentSpec) { s.Replicas.TargetCPUUtilization = 0 }, "targetCPUUtilization"},
		{"canary percent", canary(v1alpha1.Canary{Model: okCanary.Model, Percent: 80, ProgressDeadlineSeconds: 60}), "canary.percent"},
		{"canary deadline", canary(v1alpha1.Canary{Model: okCanary.Model, Percent: 10, ProgressDeadlineSeconds: 1}), "progressDeadlineSeconds"},
		{"canary model", canary(v1alpha1.Canary{Percent: 10, ProgressDeadlineSeconds: 60}), "canary.model.name is required"},
		{"canary same as stable", func(s *v1alpha1.ModelDeploymentSpec) {
			s.Model = v1alpha1.ModelRef{Name: "fraud", Version: "8"}
			s.Canary = &okCanary
		}, "same version"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := sample()
			c.mutate(&md.Spec)
			err := Validate(md.Spec)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("got %v, want it to mention %q", err, c.want)
			}
		})
	}
}

func TestValidateReportsEveryProblemAtOnce(t *testing.T) {
	md := sample()
	md.Spec.Image = ""
	md.Spec.Port = 0
	err := Validate(md.Spec)
	if err == nil || !strings.Contains(err.Error(), "image") || !strings.Contains(err.Error(), "port") {
		t.Fatalf("got %v", err)
	}
}
