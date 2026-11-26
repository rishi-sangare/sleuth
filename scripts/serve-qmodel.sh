#!/usr/bin/env bash
# Serve a query-model GGUF with llama-server (OpenAI-compatible API).
#
#   scripts/serve-qmodel.sh [quant] [port]
#   scripts/serve-qmodel.sh Q8_0 6073        # the default: what Sleuth uses
#   scripts/serve-qmodel.sh Q4_K_M 6074      # for the quantisation comparison
#
# The grammar is not set here: the client sends it with each request, so the
# repo list in it can follow the corpus without restarting the server.
# --metrics exposes Prometheus metrics at /metrics.
set -euo pipefail
QUANT="${1:-Q8_0}"
PORT="${2:-6073}"
MODEL="train/models/qmodel-1.5b-${QUANT}.gguf"
[ -f "$MODEL" ] || { echo "missing $MODEL (see notes/week-07.md for the conversion steps)"; exit 1; }
exec llama-server -m "$MODEL" --alias "qmodel-1.5b-${QUANT}" \
  --port "$PORT" -ngl 99 -c 8192 -np 8 --metrics --no-webui
