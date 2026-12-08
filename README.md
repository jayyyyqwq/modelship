# ModelShip

A Kubernetes controller that reconciles model deployments from MLflow registry aliases.

On a single-node k3s cluster, ModelShip resolved an MLflow champion alias and served prediction 7 for input 3. A challenger with a missing artifact triggered rollback after its 30-second deadline. The stable Service returned the same prediction afterward. [Reproduce the rollout](examples/rollout/README.md)

## Quickstart

The local demo moves a stable alias, scales the workload, and rolls back an unready canary against a fake cluster.

```sh
go run ./cmd/modelship demo
```

Run `bash run.sh` for checks followed by the demo.

A Kubernetes operator that serves models straight from an MLflow registry. You declare *which* model (a version, or an alias like `champion`); modelship resolves it, runs it, scales it, canaries a challenger next to it, and rolls the canary back if it never becomes healthy.

```mermaid
flowchart LR
    U[ModelDeployment] --> R{Reconciler}
    M[(MLflow registry)] -- resolve version / alias --> R
    R --> D[Deployment: stable]
    R --> C[Deployment: canary]
    R --> S[Service]
    R --> H[HPA]
    D --> S
    C --> S
    C -. unhealthy past deadline .-> RB[Rollback + Warning event]
    R -- status + conditions --> U
```

[Registry reconciliation and rollback](internal/controller/modeldeployment_controller.go) · [Fake-cluster controller tests](internal/controller/modeldeployment_controller_test.go)

## Demo output

![Local fake-cluster reconciliation showing a failed canary and its rollback](docs/images/demo.png)

## Why

Shipping a new model usually means editing a manifest by hand: copy a version number, bump an image tag, hope. With modelship the registry is the source of truth. Move the `champion` alias in MLflow and the stable Deployment rolls forward with zero unavailable pods; point `challenger` at a new version and a canary share of the traffic goes to it.

## The resource

```yaml
apiVersion: modelship.dev/v1alpha1
kind: ModelDeployment
metadata:
  name: fraud
  namespace: ml
spec:
  image: ghcr.io/acme/model-server:1.4
  model: {name: fraud, alias: champion}   # exactly one of version / alias
  port: 8080
  healthPath: /healthz
  replicas: {min: 2, max: 6, targetCPUUtilization: 70}
  canary:
    model: {name: fraud, alias: challenger}
    percent: 10
    progressDeadlineSeconds: 300
```

The serving container receives `MODELSHIP_MODEL_NAME`, `MODELSHIP_MODEL_VERSION`, `MODELSHIP_MODEL_URI`, `MODELSHIP_TRACK` and `MLFLOW_TRACKING_URI`. The image is yours; modelship does not care how it loads the model.

## Behaviour

| Situation | What modelship does |
|---|---|
| Alias moves in the registry | Stable Deployment rolls forward, `maxUnavailable: 0` |
| Registry says the version is not `READY` | Refuses it, keeps the current one, sets `RegistryResolved=False` |
| Registry is unreachable | Leaves running workloads alone, retries in 30 s |
| Canary configured | Sized from the stable pod count: `ceil(stable * p / (100 - p))`, at least 1 |
| Canary has no ready pod past the deadline | Phase `RolledBack`, canary removed, Warning event |
| Rolled-back version | Not retried until the canary version changes |
| Canary resolves to the same version as stable | Skipped (`SameAsStable`) |
| Autoscaler changes the stable replicas | Respected: replicas are only set at creation |
| Nothing changed | No writes, thanks to a spec-hash annotation |

Pods run as non-root with a RuntimeDefault seccomp profile, all capabilities dropped and no service account token. Services select both tracks, so traffic splits by pod count.

## See it work (no cluster needed)

`run.sh` runs the real reconciler against an in-memory cluster and a fake MLflow server: create, scale, alias move, a canary the registry refuses, and a canary that never gets ready and is rolled back.

```text
== version 6 never gets a ready pod; 125 s later the 120 s deadline has passed: automatic rollback
   phase RolledBack   stable v8  4/4 ready   no canary running
   event: Warning CanaryRolledBack ...
```

## Install on a cluster

Build the controller image and make it available to the cluster.

```bash
docker build -t modelship:local .
```

Set the manager image and its `--mlflow-uri` in [deploy/install.yaml](deploy/install.yaml). The controller can read a bearer token from `MLFLOW_TRACKING_TOKEN`. Update the serving image and model references in [config/samples/fraud.yaml](config/samples/fraud.yaml) before applying it.

```bash
kubectl apply -f deploy/install.yaml
kubectl create namespace ml --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f config/samples/fraud.yaml
```

## Layout

```
api/v1alpha1/        CRD types (kubebuilder markers, generated deepcopy)
internal/registry/   MLflow REST client
internal/workload/   pure builders: Deployment, Service, HPA, validation
internal/controller/ the reconciler
internal/demo/       offline scenario used by run.sh
config/              CRD, RBAC, manager, samples (CRD and RBAC are generated)
```

## Testing

```bash
go test ./...
```

The reconciler is tested against the controller-runtime fake client (about 17 scenarios), the registry client against `httptest`, the builders as plain functions.

## Limits

- The local cluster test used one manager, one stable pod and MLflow 3.17.2. Autoscaling under load and multi-node failover remain unmeasured.
- Traffic splitting is by pod ratio through one Service, not a mesh: it is approximate and not sticky.
- Only MLflow is supported as a registry; the `Registry` interface is the extension point.
- `v1alpha1`: the API may change.

## Licence

MIT.
