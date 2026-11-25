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
| 2 | SCIP code navigation in Postgres | next |
| 3 | Agent loop | |
| 4 | Eval set + baselines | |
| 5 | Hybrid retrieval | |
| 6 | Query model (fine-tune) | |
| 7 | Serving, rollout, observability | |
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

Run the tests with `go test ./...`. They use a fake Zoekt server and a tiny
local git repo, so they need no network and no index.

## Layout

```
cmd/sleuth/          CLI: corpus sync, index, search
internal/corpus/     repos.yaml loading, cloning at pinned tags, lock file
internal/zoekt/      client for the zoekt-webserver JSON API
corpus/repos.yaml    the 12 repos and their tags
corpus/lock.json     tag -> exact commit, written by `corpus sync`
notes/               weekly notes: what was built, what was learned
data/                clones and index (git-ignored)
```
