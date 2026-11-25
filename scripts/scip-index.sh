#!/usr/bin/env bash
# Build SCIP indexes (precise definitions and references) for every repo.
#
# Go: many repos here are split into several modules (etcd has 13, kubernetes
# 39). scip-go indexes one module at a time, so we run it in every directory
# that has a go.mod and write one file per module:
#   data/scip/<repo>/<module dir with / replaced by __>.scip   ("." = root)
# Paths inside each file are relative to that module dir; `sleuth scip load`
# adds the module dir back so every path is relative to the repo root.
#
# TypeScript: one scip-typescript run per repo, without npm install
# (--infer-tsconfig). Types from dependencies are missing, but symbols
# defined inside the repo still resolve.
#
# Usage: scripts/scip-index.sh [repo ...]
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GOBIN="$(go env GOPATH)/bin"

go_repos="cobra gin caddy grpc-go etcd hugo cli prometheus containerd kubernetes"
ts_repos="hono vitest"
repos="${*:-$go_repos $ts_repos}"

for r in $repos; do
  dir="$ROOT/data/repos/$r"
  out="$ROOT/data/scip/$r"
  rm -rf "$out" && mkdir -p "$out"
  start=$(date +%s)
  if [[ " $ts_repos " == *" $r "* ]]; then
    (cd "$dir" && scip-typescript index --infer-tsconfig --output "$out/..scip") >"$out/index.log" 2>&1
    echo "$r  ts  exit=$?  $(( $(date +%s) - start ))s"
    continue
  fi
  ok=0; fail=0
  while IFS= read -r gomod; do
    mdir="$(dirname "$gomod")"
    rel="${mdir#$dir}"; rel="${rel#/}"; [[ -z "$rel" ]] && rel="."
    name="${rel//\//__}"
    if (cd "$mdir" && "$GOBIN/scip-go" --output "$out/$name.scip") >>"$out/index.log" 2>&1; then
      ok=$((ok+1))
    else
      fail=$((fail+1)); echo "  failed: $rel" >>"$out/index.log"
    fi
  done < <(find "$dir" -name go.mod -not -path '*/vendor/*' -not -path '*/testdata/*' -not -path '*/node_modules/*' | sort)
  echo "$r  go  modules ok=$ok failed=$fail  $(( $(date +%s) - start ))s  $(du -sh "$out" | cut -f1)"
done
