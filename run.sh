#!/usr/bin/env bash
# Builds and runs the orq dashboard server on http://127.0.0.1:8090.
set -euo pipefail
cd "$(dirname "$0")"
go build -o server ./cmd/server
exec ./server
