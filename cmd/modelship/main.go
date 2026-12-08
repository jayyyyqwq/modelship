// Command modelship is a Kubernetes operator that serves models from an MLflow registry.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/jayyyyqwq/modelship/api/v1alpha1"
	"github.com/jayyyyqwq/modelship/internal/controller"
	"github.com/jayyyyqwq/modelship/internal/demo"
	"github.com/jayyyyqwq/modelship/internal/registry"
)

var version = "dev"

const usage = `usage: modelship <command>

  manager   run the operator against the current cluster (see 'modelship manager -h')
  demo      watch the reconciler handle a rollout, a moved alias and a failed canary, offline
  version   print the version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "manager":
		err = runManager(os.Args[2:])
	case "demo":
		err = demo.Run(os.Stdout)
	case "version":
		fmt.Println("modelship", version)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "modelship:", err)
		os.Exit(1)
	}
}

func runManager(args []string) error {
	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var (
		mlflowURI    = fs.String("mlflow-uri", os.Getenv("MLFLOW_TRACKING_URI"), "MLflow tracking server URL (or MLFLOW_TRACKING_URI)")
		metricsAddr  = fs.String("metrics-bind-address", ":8080", "address for Prometheus metrics")
		probeAddr    = fs.String("health-probe-bind-address", ":8081", "address for /healthz and /readyz")
		leaderElect  = fs.Bool("leader-elect", false, "elect a leader so only one replica reconciles")
		resolveEvery = fs.Duration("resolve-every", time.Minute, "how often registry aliases are looked up again")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *mlflowURI == "" {
		return fmt.Errorf("--mlflow-uri (or MLFLOW_TRACKING_URI) is required")
	}
	if *resolveEvery < 10*time.Second {
		return fmt.Errorf("--resolve-every must be at least 10s")
	}
	reg, err := registry.NewMLflow(*mlflowURI, os.Getenv("MLFLOW_TRACKING_TOKEN"))
	if err != nil {
		return err
	}

	ctrl.SetLogger(zap.New())
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect,
		LeaderElectionID:       "modelship.modelship.dev",
	})
	if err != nil {
		return err
	}
	if err := (&controller.ModelDeploymentReconciler{
		Client:       mgr.GetClient(),
		Scheme:       mgr.GetScheme(),
		Registry:     reg,
		Recorder:     mgr.GetEventRecorderFor("modelship"),
		RegistryURI:  *mlflowURI,
		ResolveEvery: *resolveEvery,
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
