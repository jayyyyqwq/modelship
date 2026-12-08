#!/usr/bin/env bash
# Install everything modelship needs and make sure it builds.
set -euo pipefail
cd "$(dirname "$0")"

command -v go >/dev/null || { echo "Go 1.24+ is required: https://go.dev/dl/" >&2; exit 1; }
echo "installing dependencies"
go mod download
echo "checking the build"
go build ./...

echo "setup done. next: ./run.sh"
