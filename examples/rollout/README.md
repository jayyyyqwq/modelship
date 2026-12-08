# Rollout on a disposable cluster

Run from the repository root with Docker Desktop, k3d, kubectl, uv and Python 3.10 or newer. These commands use Bash. The registry listens on loopback. The test cluster reaches it through Docker Desktop's host DNS name.

In a separate terminal, start MLflow from a fresh working directory. Keep that terminal running until cleanup.

```sh
uvx --from 'mlflow==3.17.2' mlflow server --host 127.0.0.1 --port 18508 --workers 1 \
  --backend-store-uri sqlite:///registry.db \
  --allowed-hosts 'localhost:18508,host.docker.internal:18508'
```

Register two versions, upload the stable linear model and create a single-node cluster. The challenger points to an absent artifact. Use a dedicated kubeconfig to isolate this exercise.

```sh
python examples/rollout/seed.py
k3d cluster create modelship-demo --agents 0 --no-lb --servers-memory 1200m \
  --api-port 127.0.0.1:16448 --kubeconfig-update-default=false --kubeconfig-switch-context=false \
  --k3s-arg '--disable=traefik,servicelb,metrics-server,local-storage@server:0'
export KUBECONFIG="$(mktemp)"
k3d kubeconfig get modelship-demo > "$KUBECONFIG"
docker build -t modelship-manager:demo .
docker build -t modelship-linear:demo examples/rollout
k3d image import -c modelship-demo modelship-manager:demo modelship-linear:demo
sed -e 's|ghcr.io/jayyyyqwq/modelship:latest|modelship-manager:demo|' \
    -e 's|http://mlflow.mlflow.svc.cluster.local:5000|http://host.docker.internal:18508|' \
    -e 's/replicas: 2/replicas: 1/' deploy/install.yaml | kubectl apply -f -
kubectl rollout status -n modelship-system deploy/modelship --timeout=180s
kubectl apply -f examples/rollout/stable.yaml
kubectl wait --for=jsonpath='{.status.phase}'=Available modeldeployment/linear --timeout=180s
```

Send a prediction through the cluster Service, request a canary, then repeat the same prediction after rollback. Input 3 should return prediction 7 and version 1 both times. The Kubernetes event records which candidate failed.

```sh
predict() {
  kubectl exec deploy/linear -- python -c 'import json,urllib.request as u;print(u.urlopen("http://linear:8080/predict",json.dumps({"x":3}).encode()).read().decode())'
}
predict
kubectl patch modeldeployment linear --type=merge \
  -p '{"spec":{"canary":{"model":{"name":"linear","alias":"challenger"},"percent":10,"progressDeadlineSeconds":30}}}'
kubectl wait --for=jsonpath='{.status.phase}'=RolledBack modeldeployment/linear --timeout=180s
kubectl get events --field-selector reason=CanaryRolledBack
kubectl get deploy,svc,hpa
predict
k3d cluster delete modelship-demo
```

Stop the MLflow terminal with Ctrl+C. This run checks registry resolution, artifact loading, serving and rollback. The metrics server is disabled, so HPA scaling under load is outside this exercise.
