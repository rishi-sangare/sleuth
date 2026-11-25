# Week 5: embeddings and hybrid search

## What got built

- `internal/chunks` + `sleuth chunks`: cuts the corpus into one chunk per
  function, method or type body.
  - Boundaries come from the SCIP code graph (definitions with an enclosing
    range), so Go and TypeScript chunk the same way with no extra parser.
  - Tests, fixtures, vendored and generated code are skipped, as are bodies
    under 3 lines.
  - Each chunk is capped at 60 lines / 2,400 characters and starts with a
    `repo/path` and `kind name` header.
  - Result: 101,432 chunks, 61k of them from kubernetes.
- `embed/embed.py`: embeds the chunks with **Qwen3-Embedding-0.6B** (fp16 on
  the M5 Pro's GPU, ~50 chunks/s, 33 min) and COPYs them into Postgres as
  `halfvec(1024)` with an HNSW index (264 MB index, 550 MB table).
- `embed/server.py`: a small HTTP server on :6071 that embeds queries with the
  model's query prompt (~200 ms per query).
- `internal/retrieve`:
  - `Keyword` (Zoekt BM25)
  - `Dense` (pgvector nearest chunks, rolled up to files)
  - `Hybrid` (reciprocal rank fusion, k=60). If one side fails, it returns the
    other side's results plus the error, instead of failing outright.
- `nls_search` tool for the agent: plain-language search that returns files
  and the functions that matched (no code, so the agent still has to read).
  It's added only when the embedding server is up, so the agent never gets a
  tool that can only fail.
- Eval systems `dense` and `hybrid`; keyword extraction moved into `retrieve`.

## Problems on the way

1. **CodeRankEmbed wouldn't load.** Its custom model code breaks on the current
   `transformers` (`get_extended_attention_mask` was removed). Rather than pin
   an old library, I switched to Qwen3-Embedding-0.6B, which `transformers`
   supports natively. That's a bigger model (600M vs 137M), so embedding is
   slower, but there's no custom code to rot.
2. **The HNSW index build died with "No space left on device"** after all
   101k embeddings had loaded. The disk was fine. Docker gives Postgres only
   64 MB of `/dev/shm`, and a parallel index build puts its working memory
   there. Building with one worker and 512 MB of normal memory took 23 s.
   `embed.py` now does that.

## Results (311 items, 95% repo-bootstrap intervals)

| System | Acc@1 | Acc@5 | Any@5 | Recall@10 | MRR |
|---|---|---|---|---|---|
| BM25 | 0.22 [0.16-0.28] | 0.39 [0.29-0.49] | 0.56 [0.44-0.66] | 0.54 [0.43-0.64] | 0.45 |
| Dense | **0.32** [0.22-0.41] | **0.56** [0.47-0.65] | **0.74** [0.64-0.81] | **0.76** [0.68-0.82] | **0.59** |
| Hybrid (RRF) | 0.28 [0.21-0.36] | 0.52 [0.46-0.60] | 0.70 [0.64-0.76] | 0.69 [0.65-0.74] | 0.58 |

Without the 135 leaky items: BM25 0.30, dense 0.47, hybrid 0.41 Acc@5.

Paired differences in Acc@5 (same items, repo bootstrap):

| Comparison | Difference | 95% interval | Real? |
|---|---|---|---|
| dense − BM25 | +0.170 | [+0.062, +0.275] | yes |
| hybrid − BM25 | +0.135 | [+0.058, +0.209] | yes |
| dense − hybrid | +0.035 | [−0.015, +0.080] | **no, within noise** |

Acc@5 per repo:

| Repo | n | BM25 | Dense | Hybrid |
|---|---:|---:|---:|---:|
| **kubernetes** | 30 | **0.07** | **0.53** | 0.43 |
| prometheus | 30 | 0.50 | 0.60 | 0.67 |
| etcd | 30 | 0.23 | 0.57 | 0.43 |
| containerd | 30 | 0.37 | 0.27 | 0.37 |
| grpc-go | 30 | 0.33 | 0.40 | 0.40 |
| caddy | 30 | 0.43 | 0.80 | 0.67 |
| hugo | 30 | 0.40 | 0.50 | 0.47 |
| cli | 30 | 0.30 | 0.60 | 0.50 |
| hono | 30 | 0.67 | 0.63 | 0.57 |
| vitest | 30 | 0.33 | 0.50 | 0.53 |
| gin | 10 | 1.00 | 1.00 | 1.00 |
| cobra | 1 | 1.00 | 1.00 | 1.00 |

## What it means

- **Embeddings fix the big-repo problem for retrieval.** Kubernetes goes from
  7% to 53%. Keyword search drowns in 30k files where every term appears
  somewhere; meaning-based search over function bodies doesn't.
- **Hybrid isn't automatically better.** RRF gives both lists equal weight,
  and BM25 is much weaker here, so fusion pulls dense down on most repos. It
  helps on prometheus, containerd and vitest, where the issues name exact
  identifiers. The overall gap isn't significant either way. The interview
  answer: "I measured it, the difference is within noise, and the paired
  intervals say so."
- Dense is worse than BM25 on containerd (0.27 vs 0.37) and hono. Worth looking
  at those items: they may be issues full of exact error strings.
- Published numbers on SWE-bench Lite are BM25 ~62 and embeddings ~80-85 (file
  Acc@5). Ours are lower on fresher issues, Go/TS, and a strict all-gold-files
  metric, but the ordering is the same.

## Not done

- **No reranker yet** (Qwen3-Reranker-0.6B was planned). Dense alone already
  leaves room: Recall@10 is 0.76 but Acc@1 is 0.32, which is exactly the gap a
  reranker closes. It's the next step for retrieval.
- **The repo-size agent experiment** (agent with and without SCIP tools, by repo
  size) needs agent runs, so it waits on the API key.
- `nls_search` uses hybrid. Given these numbers, dense alone could be the
  default; decide after seeing agent traces (agent queries are shorter and
  more identifier-heavy than issue text, which may favour hybrid).

## Your part this week

1. **Read `internal/retrieve/retrieve.go`** and explain RRF in two sentences. Then
   say why it needs no score normalisation between BM25 and cosine similarity.
2. **Try weighted RRF**: give dense twice the weight of BM25 in `Fuse`. Run
   `./sleuth eval run -system hybrid -label hybrid-w2` and compare. Careful: if
   you tune the weight on all 311 items and report the result on the same
   items, you're overfitting. Split the items by repo first (tune on 6, test on 6).
3. **Look at the containerd items** where BM25 beats dense:
   `python3 -c` over `eval/results/*.jsonl`. Write down why.
4. Once your API key is set, run the agent with and without `nls_search`
   (`-nls=false`) on the same 30 items.
