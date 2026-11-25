# Week 1: corpus and search

## What got built

- `corpus/repos.yaml`: 12 repos, each pinned to its latest release tag on 26 Nov 2026.
- `sleuth corpus sync`: clones each repo at its tag (shallow) and writes the exact
  commit to `corpus/lock.json`. Every eval question will refer to these commits.
- `sleuth index`: runs `zoekt-git-index` per repo with ctags symbols required.
- `internal/zoekt`: a client for Zoekt's JSON API. It returns typed errors: a bad
  query (`ErrBadQuery`), an unreachable server, and a server error are all
  different from "no results". The agent will need that distinction in week 3.
- `sleuth search`: ranked results with line numbers, optional BM25 (`-bm25`).
- Tests: config validation, cloning a throwaway local repo, and the Zoekt client
  against a fake server (base64 lines, 400 vs 500, empty query, server down).

## Numbers

Clone: 738 MB, about 1 minute. Index: 1.0 GB, 19 s. A search takes 0–3 ms.

Lines of Go/TypeScript per repo (vendored code counted separately):

| Repo | Lines | Vendored |
|---|---:|---:|
| kubernetes | 3,891,685 | 1,464,057 |
| prometheus | 447,988 | 0 |
| cli | 346,470 | 30 |
| grpc-go | 346,179 | 0 |
| containerd | 279,686 | 1,260,576 |
| hugo | 234,120 | 0 |
| vitest | 224,891 | 0 |
| etcd | 220,979 | 0 |
| caddy | 122,475 | 0 |
| hono | 96,129 | 0 |
| gin | 23,672 | 0 |
| cobra | 16,656 | 0 |

Sourcegraph found their tools helped agents above about 400K lines and slightly hurt
below. Here only kubernetes (and prometheus, just) are above that line. If the
repo-size experiment in week 5 needs more big repos, add one or two.

## Things that surprised me (good interview material)

1. **Quoted strings in Zoekt are regexes, and backslashes get unescaped twice.**
   `"func (c"` fails with "missing closing )". To search for the literal text
   `func (c *Command) ExecuteC` you need `"func \\(c \\*Command\\) ExecuteC"`:
   Zoekt first turns `\\` into `\`, then reads `\(` as a regex escape.
   This matters again in week 6: the query model has to get escaping right, and
   it's an obvious error category.
2. **Unquoted spaces mean AND, and parentheses group.** `func (c \*Command) ExecuteC`
   unquoted matched 1,752 lines because it became several separate terms.
3. **Vendored copies show up as duplicates.** cobra's `command.go` also appears at
   `kubernetes/vendor/github.com/spf13/cobra/command.go`. For the eval, a hit in
   the vendored copy shouldn't count as finding the real file. Decide in week 2:
   exclude `vendor/` from the index, or keep it and filter in the tools.
4. **Homebrew installs universal-ctags as `ctags`**, but Zoekt looks for
   `universal-ctags` or `$CTAGS_COMMAND`. `sleuth index` now sets it.
5. **Clones are shallow (depth 1).** Fine for search; `commit_search` and
   `diff_search` need history, so those repos get deepened later.

## Your part this week

1. **Go basics.** Do the Go tour (go.dev/tour): Basics, Methods and interfaces,
   Concurrency. About 4 hours.
2. **Read the code in this order** and make sure you can explain each line:
   `internal/corpus/corpus.go` → `internal/zoekt/client.go` → `cmd/sleuth/main.go`.
   Then read the tests and change one so it fails, to see what the output looks like.
3. **Learn the query language** with the server running. Try these and write down
   what each one returns and why:
   - `repo:^cobra$ sym:ExecuteC`
   - `lang:go sym:NewServer repo:grpc-go` with and without `-bm25`
   - `file:_test\.go$ "context deadline exceeded"`
   - `case:yes Lease repo:etcd`
   - `"func \\(c \\*Command\\) ExecuteC"`
   - `-file:vendor/ sym:Execute`
   - `type:file kubectl`
   - one query of your own that returns nothing, and work out why
4. **Read how ranking works:** Sourcegraph's BM25F post
   (sourcegraph.com/blog/keeping-it-boring-and-relevant-with-bm25f). In a
   paragraph, explain why filename and symbol matches get boosted.
5. **Decide** what to do about `vendor/` (point 3 above), and whether to add
   another repo over 400K lines.
6. **Write 5 real questions** you'd want Sleuth to answer, one per repo you
   find most interesting. These are the start of the 60 hand-written eval questions.
