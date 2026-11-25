# Week 2: precise code navigation

## What got built

- `scripts/scip-index.sh`: runs `scip-go` in every Go module and
  `scip-typescript` per TypeScript repo, writing `data/scip/<repo>/<module>.scip`.
- `internal/store/schema.sql`: four tables (repos, documents, symbols,
  occurrences). Read the comments in the file; they explain each choice.
- `internal/scipload`: streams SCIP files into Postgres. Rows are buffered,
  bulk-loaded with COPY into temporary staging tables, then moved into the
  real tables with three set-based INSERTs per batch. One transaction per repo,
  so a failed load leaves the old data in place.
- `internal/nav`: go to definition (by position or by name) and find references.
  Cross-repo works by joining on `symbol_key`, the symbol with its package
  version removed.
- `internal/files`: `read_file` (line ranges, capped at 500 lines, binary files
  refused, paths that escape the repo refused, including symlinks) and
  `list_files` (git-tracked files, vendor skipped by default).
- CLI: `sleuth scip load`, `def`, `refs`, `read`, `ls`.
- Tests: a hand-built SCIP index with two fake repos at different versions,
  loaded into a throwaway Postgres schema. They check cross-repo definition,
  cross-repo references, vendor filtering, lookup by name, blank positions, and
  that reloading doesn't duplicate rows. Plus path-safety and range tests for files.

## Numbers

| Repo | Modules | Files | Occurrences | Definitions | Load |
|---|---:|---:|---:|---:|---:|
| kubernetes | 39 | 13,002 | 6,135,955 | 884,491 | 1m48s |
| prometheus | 5 | 707 | 707,218 | 92,849 | 15s |
| grpc-go | 10 | 1,043 | 540,936 | 84,916 | 9s |
| cli | 4 | 1,090 | 527,209 | 78,807 | 8s |
| etcd | 13 | 1,076 | 396,263 | 64,164 | 7s |
| containerd | 2 | 1,025 | 336,119 | 60,603 | 6s |
| hugo | 3 of 4 | 899 | 307,513 | 58,752 | 6s |
| vitest | ts | 2,216 | 233,499 | 63,867 | 4s |
| hono | ts | 517 | 177,624 | 37,680 | 2s |
| caddy | 1 | 364 | 169,245 | 26,792 | 3s |
| gin | 1 | 92 | 44,696 | 7,457 | 1s |
| cobra | 1 | 35 | 22,132 | 3,864 | 0s |

Total: 9.6M occurrences, 1.48M symbols, 21,876 files, 1.8 GB in Postgres.

Indexing kubernetes took 93 minutes across 39 modules (only 84 s when we
indexed just the root module). Everything else took under 3 minutes.

Query speed: definition by name 40 ms; references to cobra's `Execute` across
all repos about 1 s. That second one is worth fixing before the agent calls it
dozens of times per question (see "your part").

## Cross-repo navigation, checked by hand

- `sleuth def caddy cmd/main.go:72:36` → `cobra/command.go:1070`, body 1070-1073, with the doc comment.
- `sleuth refs cobra command.go:1070:19` → 15 references including caddy's call.
- `-in kubernetes` → 32 references in kubeadm, through kubernetes' own copy of cobra.

## Things that went wrong (good interview material)

1. **The loader stored zero occurrences on the first run.** SCIP has two ways to
   store a position: an old flat `range` field and a newer `typed_range`.
   scip-go writes only the new one; the loader read only the old one. Every file
   loaded with no symbols in it and nothing errored. Fixes:
   - use the library's `SourceRange()`, which reads both
   - count skipped occurrences and print a warning
   - refuse to commit a repo that has files but zero occurrences
   - a test with one occurrence in each format

   The lesson for the agent: an empty result has to be distinguishable from a
   broken one. Sourcegraph made the same change to Deep Search in April 2026.
2. **Multi-module repos.** scip-go indexes one Go module at a time. etcd has 13,
   kubernetes 39. The first run indexed only the root of each, so most of etcd
   was missing. Now every `go.mod` gets its own index, and the loader adds the
   module directory back to each path.
3. **Versions break naive cross-repo joins.** caddy depends on cobra v1.10.2;
   kubernetes may use another version. The full SCIP symbol includes the
   version, so the two never match. `symbol_key` drops the version. That's the
   reason it's a column.
4. **Line numbers.** SCIP is 0-based; people, editors and the agent use 1-based.
   Converting only inside `nav` keeps the rest of the code from mixing them up.
5. **`hugo/internal/warpc/genwebp` failed to index.** It's a code generator
   helper, so it's left out and noted.

## Decisions taken (change them if you disagree)

- **vendor/**: SCIP doesn't index vendored code, so navigation is clean.
  `refs`, `ls` and (week 3) search skip `vendor/` by default; `-vendor` includes it.
- **TypeScript without `npm install`**: symbols inside hono and vitest resolve,
  types from their dependencies don't. Fine for now.

## Your part this week

1. **Defend the schema.** Read `internal/store/schema.sql` and answer in this file:
   - why `occurrences` has no primary key
   - why there are exactly two indexes on it
   - what breaks if `symbol_key` is removed
   - why local symbols are made unique per file
2. **Make references fast.** Run
   `EXPLAIN ANALYZE` on the reference query for cobra's `Execute` (copy it from
   `internal/nav/nav.go`, function `References`) and find where the 1 s goes.
   Hint: the `count(*)` and the page of results run the same join twice. Try
   an index on `symbols(symbol_key, id)` or counting per symbol first.
3. **Read** `internal/scipload/load.go` end to end. Explain the staging-table
   pattern: why COPY into a temp table and then INSERT … SELECT, instead of
   inserting each row.
4. **Try 10 navigations** across repos you find interesting, e.g. where etcd
   uses grpc-go's `NewServer`, or what in prometheus calls `cobra`. Note any
   that give wrong or surprising answers; those become eval cases.
5. **Write 5 more real questions** for the eval set (10 so far, if you did week 1's).
