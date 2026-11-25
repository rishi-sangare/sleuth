# Week 4: the eval set and the first baseline

## What got built

- `internal/evalset`: mines GitHub for issues that were closed by a merged PR,
  using `gh api graphql` (`closingIssuesReferences` plus each PR's changed files).
  The issue is the question; the source files the fix changed are the gold answer.
- Cleaning rules, each from published work:
  - issues created on or after 2025-07-01 (fresher than most training data)
  - fixes merged before each repo's pinned commit, so the fix is in our snapshot
  - only source files count as gold: tests, testdata, docs, generated code
    (`.pb.go`, `zz_generated*`), `go.mod`, vendored code and deleted files are
    removed
  - drop PRs with more than 5 gold files (refactors, not localization)
  - tag "leaky" when the issue text already names a gold file
- `internal/eval`:
  - metrics: Acc@k (all gold files in the top k, LocAgent's definition), Any@5,
    Recall@k, MRR
  - bootstrap 95% intervals that resample whole repos, not items
- Three systems:
  - **bm25**: issue → keywords → Zoekt BM25, no LLM. The floor.
  - **agent**: the full Sleuth agent. Its ranking is the order files are first
    cited, verified citations first.
  - **memorize**: Claude with no tools, guessing paths from the issue text
    alone. It measures how much a model already knows about these repos
    ("The SWE-Bench Illusion" check).
- CLI: `sleuth eval mine`, `sleuth eval run -system …`, `sleuth eval report`.
  - Runs can be resumed: rerunning skips items that already succeeded.
  - A total cost cap (`-max-total-cost`, default $5) stops new items from starting.
  - Agent runs are also saved to Postgres with their full traces.
- `eval/handwritten.yaml`: the format for your 60 hand-written questions, with
  one worked example checked against the code.

## The data

311 items, all files in `eval/localization.jsonl`; rejections with reasons in
`eval/localization.rejected.jsonl`.

| Repo | Items | Leaky |
|---|---:|---:|
| kubernetes, prometheus, etcd, containerd, grpc-go, caddy, hugo, cli, hono, vitest | 30 each | 8-19 |
| gin | 10 | 4 |
| cobra | 1 | 1 |

- 135 of 311 (43%) are leaky. That is a lot, so every result is reported both
  with and without them.
- Gold size: 208 items have 1 file, 62 have 2, 23 have 3, 18 have 4-5.
- Most common rejections:
  - 728 over the 30-per-repo cap
  - 272 issues older than the cutoff
  - 237 with no source file left after cleaning (doc and test-only fixes)
  - 26 issues in another repo
- cobra and gin are small and quiet, so they barely contribute. The repo-level
  bootstrap accounts for that.

## First result: BM25, no LLM

| Subset | n | Acc@1 | Acc@5 | Any@5 | MRR |
|---|---:|---|---|---|---|
| all | 311 | 0.22 [0.16-0.28] | 0.39 [0.29-0.49] | 0.56 [0.44-0.66] | 0.45 [0.35-0.56] |
| not leaky | 176 | 0.15 [0.09-0.23] | 0.30 [0.22-0.40] | 0.49 [0.39-0.60] | 0.40 [0.32-0.50] |

Acc@5 per repo:

| Repo | n | Acc@5 |
|---|---:|---:|
| gin | 10 | 1.00 |
| hono | 30 | 0.67 |
| prometheus | 30 | 0.50 |
| caddy | 30 | 0.43 |
| hugo | 30 | 0.40 |
| containerd | 30 | 0.37 |
| grpc-go | 30 | 0.33 |
| vitest | 30 | 0.33 |
| cli | 30 | 0.30 |
| etcd | 30 | 0.23 |
| **kubernetes** | 30 | **0.07** |

- Keyword search falls apart on the giant repo: 7% on kubernetes, compared with
  40-67% on mid-size repos. That's the same pattern Sourcegraph reported, and
  it's the gap the agent has to close.
- For reference, LocAgent reports BM25 file Acc@5 of 61.7 on SWE-bench Lite.
  Ours is lower: fresher issues, Go and TypeScript instead of Python, and a
  stricter all-gold-files metric on multi-file fixes.

A bug found on the way: 4 issues produced queries Zoekt rejected (a keyword
starting with `-` reads as negation; quotes broke the query). Keywords are now
reduced to plain identifier characters, and there's a test for it.

## Known limitations (say these out loud in an interview)

- **One snapshot.** SWE-bench checks out the commit *before* the fix. We use one
  pinned commit per repo, so the fixed code is what the agent sees. For
  localization that's acceptable (the files are the same), but the agent might
  spot the fix itself. A per-item base commit would be the next step.
- **PR diffs are noisy gold.** Research finds up to 15% of bug-fix commits
  contain unrelated changes. That needs a hand review (below).
- **File level only.** Function-level gold, mapping diff hunks to functions
  with `go/ast`, is planned but not built.

## Your part this week

1. **Set `ANTHROPIC_API_KEY`**, then run these in order (each shows its cost
   as it goes and stops at the cap):
   - `./sleuth eval run -system memorize -max-total-cost 3`
     (~$0.01 per item: is the model guessing from memory?)
   - `./sleuth eval run -system agent -label agent-medium -n 30 -max-total-cost 10`
     (first 30 items: measure the real cost per item before running all 311)
   - `./sleuth eval report`
2. **Hand-review 50 items.** Open `eval/localization.jsonl` and check whether the
   gold files are really where the fix belongs. Write down how many look wrong:
   that's your noise estimate.
3. **Write 15 questions** into `eval/handwritten.yaml` (you have 10 drafts from
   weeks 1-2), following the worked example.
4. **Explain** why the bootstrap resamples repos instead of items, and what
   happens to the interval width if you resample items instead. Try it: change
   `Bootstrap` and compare.
