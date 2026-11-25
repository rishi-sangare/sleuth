#!/usr/bin/env bash
# Start the Zoekt search server on :6070 with the JSON API enabled.
# Run from the repo root after `./sleuth corpus sync` and `./sleuth index`.
set -euo pipefail
GOBIN="$(go env GOPATH)/bin"
exec "$GOBIN/zoekt-webserver" -index data/index -rpc -listen :6070
