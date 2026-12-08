"""Small inference fixture for the Kubernetes rollout test."""

import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.request import urlopen
from urllib.parse import urlparse


class Handler(BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
        else:
            self.send_error(404)

    def do_POST(self) -> None:
        if self.path != "/predict":
            self.send_error(404)
            return
        try:
            size = int(self.headers.get("Content-Length", "0"))
            if not 0 < size <= 1024:
                raise ValueError
            x = float(json.loads(self.rfile.read(size))["x"])
        except (ValueError, KeyError, TypeError):
            self.send_error(400)
            return
        response = json.dumps({"prediction": weights["slope"] * x + weights["bias"],
                               "version": os.environ["MODELSHIP_MODEL_VERSION"]}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(response)))
        self.end_headers()
        self.wfile.write(response)


if __name__ == "__main__":
    uri = urlparse(os.environ["MODELSHIP_MODEL_URI"])
    if uri.scheme != "mlflow-artifacts" or uri.netloc or ".." in uri.path.split("/"):
        raise ValueError("Expected an artifact in the test registry")
    endpoint = os.environ["MLFLOW_TRACKING_URI"] + "/api/2.0/mlflow-artifacts/artifacts"
    with urlopen(endpoint + uri.path, timeout=5) as artifact:
        weights = json.load(artifact)
    HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
