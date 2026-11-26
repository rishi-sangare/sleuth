# Sleuth

A code research agent over 12 real open-source repos, built to be measured.
You ask a question about the code, it searches, follows definitions and
references, reads what it needs, and answers with `file:line` citations that
are checked against the code.

Architecture and the 8-week plan: https://claude.ai/artifact/HW7mensiC3Xb38B1WN1tRu

## Status

| Week | Part | State |
|---|---|---|
| 1 | Corpus pinned, Zoekt index, `sleuth search` | done |
| 2 | SCIP code navigation in Postgres, read/list tools | done |
| 3 | Agent loop, budgets, citation check, run log | done (first real runs pending API key) |
| 4 | Eval set (311 items), metrics, BM25 baseline | done (agent + memorize runs pending API key) |
| 5 | Embeddings (101k chunks), dense + hybrid search, nls_search | done: dense Acc@5 0.56 vs BM25 0.39 |
| 6 | Query model: 3k generated queries, LoRA 1.5B on MLX | done: same-results 0.40 vs 0.17 (8-shot); 0.87-0.90 on seen shapes, 0.12 on held-out or-shape |
| 7 | Serving (llama.cpp + grammar), cascade, shadow/canary rollout, OTel + Grafana | done: Q8 = bf16 accuracy at half the size; cascade 0.94 on valid; rollout promotes a better model, holds a bad one |
| 8 | UI, MCP server, hardening, write-up | |

## Run it

Needs Go 1.24+, git, universal-ctags (`brew install go universal-ctags`) and
the Zoekt tools:

```bash
go install github.com/sourcegraph/zoekt/cmd/zoekt-git-index@latest
go install github.com/sourcegraph/zoekt/cmd/zoekt-webserver@latest
```

```bash
go build -o sleuth ./cmd/sleuth
./sleuth corpus sync        # clone 12 repos at pinned tags (~740 MB, ~1 min)
./sleuth index              # build the Zoekt index (~1 GB, ~20 s on an M5 Pro)
./scripts/serve.sh          # search server on :6070 (leave it running)
./sleuth search 'repo:^cobra$ sym:ExecuteC'
```

Code navigation (week 2) also needs Postgres, the SCIP indexers and Node:

```bash
docker run -d --name sleuth-pg -e POSTGRES_USER=sleuth -e POSTGRES_PASSWORD=sleuth \
  -e POSTGRES_DB=sleuth -p 5433:5432 -v sleuth-pgdata:/var/lib/postgresql/data pgvector/pgvector:pg17
go install github.com/scip-code/scip-go/cmd/scip-go@latest
npm install -g @sourcegraph/scip-typescript
```

```bash
./scripts/scip-index.sh                       # SCIP per Go module / TS repo -> data/scip/
./sleuth scip load                            # into Postgres
./sleuth def caddy cmd/main.go:72:36          # jumps into cobra
./sleuth refs cobra command.go:1070:19        # every caller, across repos
./sleuth def -name ExecuteC -repo cobra
./sleuth read cobra command.go:1070-1073
./sleuth ls etcd server/lease -glob '*.go'
```

Embeddings (week 5) need Python 3.12 and uv:

```bash
cd embed && uv venv --python 3.12 .venv && uv pip install --python .venv/bin/python torch sentence-transformers "psycopg[binary]" pgvector numpy && cd ..
./sleuth chunks                               # 101k function bodies -> data/chunks.jsonl
embed/.venv/bin/python embed/embed.py          # ~35 min on an M5 Pro
embed/.venv/bin/python embed/server.py &       # query embeddings on :6071
./sleuth eval run -system dense && ./sleuth eval report
```

Serving the query model (week 7) needs llama.cpp (`brew install llama.cpp`),
the GGUF files (conversion steps in notes/week-07.md) and Docker for the
observability stack:

```bash
scripts/serve-qmodel.sh Q8_0 6073 &            # fine-tuned 1.5B, grammar-constrained per request
train/.venv/bin/python -m mlx_lm server --model mlx-community/Qwen2.5-7B-Instruct-4bit --port 6076 &
scripts/observability.sh                       # Grafana on http://localhost:3000
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
./sleuth qassist "where is ServeHTTP on the Handler type in caddy"
./sleuth rollout -traffic healthy              # shadow -> 5% -> 25% -> 100%, with rollback checks
```

Run the tests with `go test ./...`. They use a fake Zoekt server, tiny local
git repos and a hand-built SCIP index loaded into a throwaway Postgres schema.
Tests that need Postgres skip themselves if the container isn't running.

## Layout

```
cmd/sleuth/          CLI: search, nav, ask, eval, qgen/qeval, qpredict/qcascade/qassist/rollout
internal/corpus/     repos.yaml loading, cloning at pinned tags, lock file
internal/zoekt/      client for the zoekt-webserver JSON API
internal/store/      Postgres connection + schema.sql
internal/scipload/   streams SCIP files into Postgres (COPY + set-based inserts)
internal/nav/        go to definition, find references (cross-repo via version-free keys)
internal/files/      read_file / list_files over the pinned checkouts
internal/llm/        Provider/Session interface + Claude (anthropic-sdk-go)
internal/tools/      the 5 agent tools: keyword_search, go_to_definition, find_references, read_file, list_files
internal/agent/      the loop: budgets, thrash guard, evidence ledger, citation check + repair
internal/runlog/     saves every run and step to Postgres
internal/evalset/    mines issue -> fixing PR -> changed files from GitHub, cleaning rules
internal/chunks/     function-level chunks from SCIP definitions
internal/retrieve/   keyword (BM25), dense (pgvector), hybrid (RRF) file ranking
internal/qlang/      query language: Zoekt-parser validation, normaliser, mistake classifier, grammar.gbnf
internal/qgen/       builds validated training queries from the corpus (10 shapes, 3 tiers)
internal/qassist/    served query model: OpenAI-compatible client (grammar, logprobs), Claude, cascade
internal/rollout/    shadow -> canary -> full controller with judged-disagreement rollback
internal/telemetry/  OpenTelemetry traces + metrics (GenAI conventions), provider wrapper for the agent
observability/       Grafana dashboard provisioning
scripts/             serve.sh (Zoekt), serve-qmodel.sh (llama-server), observability.sh, scip-index.sh
train/               describe.py (local LLM writes requests), prep.py (split), lora.yaml, predict.py
embed/               embed.py (Qwen3-Embedding -> pgvector), server.py (query embeddings on :6071)
internal/eval/       metrics (Acc@k, Recall@k, MRR), repo-level bootstrap, bm25/agent/memorize systems
eval/                localization.jsonl (311 items), handwritten.yaml, results/
corpus/repos.yaml    the 12 repos and their tags
corpus/lock.json     tag -> exact commit, written by `corpus sync`
notes/               weekly notes: what was built, what was learned
data/                clones and index (git-ignored)
```
