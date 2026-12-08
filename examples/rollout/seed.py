"""Populate an empty local MLflow registry for the rollout example."""

import json
from pathlib import Path
from urllib.request import Request, urlopen

BASE = "http://localhost:18508"


def send(path: str, body: dict, method: str = "POST") -> dict:
    request = Request(BASE + path, data=json.dumps(body).encode(), method=method,
                      headers={"Content-Type": "application/json"})
    with urlopen(request, timeout=15) as response:
        return json.loads(response.read() or b"{}")


def main() -> None:
    api = "/api/2.0/mlflow"
    send(api + "/registered-models/create", {"name": "linear"})
    run = send(api + "/runs/create", {"experiment_id": "0"})["run"]["info"]
    root = run["artifact_uri"]
    if not root.startswith("mlflow-artifacts:/"):
        raise ValueError("Start MLflow with proxied artifact serving")
    weights = json.loads(Path(__file__).with_name("linear.json").read_text())
    route = root.removeprefix("mlflow-artifacts:/")
    send("/api/2.0/mlflow-artifacts/artifacts/" + route + "/linear.json", weights, "PUT")
    for alias, filename in (("champion", "linear.json"), ("challenger", "missing.json")):
        version = send(api + "/model-versions/create", {
            "name": "linear", "source": root + "/" + filename, "run_id": run["run_id"],
        })["model_version"]["version"]
        send(api + "/registered-models/alias", {"name": "linear", "alias": alias, "version": version})
        print(f"{alias} -> {version}")


if __name__ == "__main__":
    main()
