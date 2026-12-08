#!/usr/bin/env bash
# One command to check and run modelship.
#   ./run.sh                 # checks, then the default demo
#   SKIP_CHECKS=1 ./run.sh   # demo only
set -euo pipefail
cd "$(dirname "$0")"

if [ "${SKIP_CHECKS:-0}" != "1" ]; then
  echo "== checks"
  go vet ./...
  go test ./...
fi

echo "== run"
go run ./cmd/modelship demo
