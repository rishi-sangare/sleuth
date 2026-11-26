#!/usr/bin/env bash
# Local observability stack: Grafana's all-in-one OpenTelemetry image
# (OTel Collector -> Tempo traces, Prometheus metrics, Loki logs, Grafana).
#
#   scripts/observability.sh            # start (Grafana on http://localhost:3000)
#   export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
#   ./sleuth rollout ...                # spans and metrics flow in
#
# The Sleuth dashboard is provisioned from observability/grafana/.
# Local dev only: anonymous admin access, nothing exposed beyond localhost.
set -euo pipefail
cd "$(dirname "$0")/.."
docker rm -f sleuth-lgtm >/dev/null 2>&1 || true
exec docker run -d --name sleuth-lgtm \
  -p 127.0.0.1:3000:3000 -p 127.0.0.1:4317:4317 -p 127.0.0.1:4318:4318 \
  -v "$PWD/observability/grafana/dashboards.yaml:/otel-lgtm/grafana/conf/provisioning/dashboards/sleuth.yaml:ro" \
  -v "$PWD/observability/grafana/dashboards:/var/lib/sleuth-dashboards:ro" \
  grafana/otel-lgtm:latest
