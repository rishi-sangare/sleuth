# Week 6: the query model

Goal: a small model that turns a plain-English request into a Zoekt query,
the same job as Sourcegraph's Query Assist. Owning the whole lifecycle is the
point: dataset, baselines, training, error analysis. (Serving and rollout are
week 7.)

## What got built

- `internal/qlang`:
  - `Valid` is Zoekt's own parser, so "valid" means exactly what Zoekt accepts.
  - `Normalize` sorts top-level clauses, so reordered queries compare equal.
  - `Mistake` classifies wrong predictions into 15 categories.
  - `grammar.gbnf` describes the query language for constrained decoding in
    week 7.
- `internal/qgen` + `sleuth qgen`: **query first, English second.** It samples
  real material from the corpus and fills 10 query shapes in 3 tiers:
  - material: symbols, directories, error-message literals pulled from code,
    Go method receivers
  - tier 1, one filter: symbol in a repo, symbol in any repo, exact error
    string, file by name
  - tier 2, two filters: error string excluding tests, term under a directory,
    exact case excluding tests, symbol under a directory
  - tier 3, regex and boolean: a Go method on a receiver type
    (`"func \\(\\w+ \\*?T\\) M\\("`), and `(A or B)` under a directory
  - Every query is parsed and run on Zoekt. It's kept only if it returns 1-200
    files, so every training target is valid and executable by construction.
  - Result: 3,000 queries, with the result files of each saved as execution gold.
- `train/describe.py`: a **local** Qwen2.5-7B-Instruct (4-bit, MLX) writes two
  requests per query, one short and one conversational. No API key or cost;
  about 15 minutes on the M5 Pro.
- `train/prep.py`: the split, decided before training:
  - **test** = two held-out repos (etcd, vitest), one held-out shape
    (`or_terms`) and 15% of cross-repo queries
  - **valid** = 5% of the rest
  - both phrasings of one query always land in the same split
- `train/lora.yaml`: LoRA on Qwen2.5-Coder-1.5B-Instruct (bf16):
  - rank 16 on the top 16 of 28 layers (10.5M trainable parameters, 0.7%)
  - prompt masked, learning rate 1e-4, batch 8, 1,000 steps
  - about 12 minutes on the M5 Pro
- `train/predict.py` + `sleuth qeval`: greedy predictions on the test set. Each
  is scored on four things:
  - valid syntax
  - exact match after normalising
  - **same result files when run on Zoekt** (the main metric)
  - Jaccard and recall of the result files

## Data quality: what the generator got wrong and how it was fixed

The first version of the describer had two problems on a 32-query sample:
- It copied its own labels into the text ("a short one, like a search box: …").
- It **invented constraints** the query didn't have ("excluding test files" on
  a query with no test filter).

Training on those would teach the model to ignore what users ask for. Fixes:
- The prompt now lists exactly the constraints the query has, computed from
  the query itself.
- Labels are stripped from the output.
- A check rejects any request that mentions a test or case constraint the
  query lacks.

Of 3,000 queries, 2,620 got at least one usable request. Rejections:

| Reason | Count |
|---|---:|
| misses the key fact | 663 |
| no usable request | 380 |
| invented a test-file constraint | 285 |
| contains query syntax | 14 |

Known noise that remains:
- The test-constraint check also rejects legitimate requests about symbols
  with "test" in their name.
- Many requests are stilted ("only Go code where X is defined"). Real users
  write messier text.

Splits: 3,910 train, 223 valid, 901 test examples.

## Training

| Step | 1 | 100 | 200 | 300 | 400 | **500** | 600 | 700 | 800 | 900 | 1000 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| Val loss | 2.756 | 0.273 | 0.122 | 0.097 | 0.085 | **0.084** | 0.088 | 0.090 | 0.097 | 0.090 | 0.085 |

Validation loss bottoms out at step 500 and then drifts. **Step 500 was picked
on validation loss only**; the test set was never used to choose anything.

## Results (901 test examples)

| Setup | Valid | Exact | **Same files** | Jaccard | ms/query |
|---|---:|---:|---:|---:|---:|
| Base 1.5B, zero-shot | 0.981 | 0.000 | 0.008 | 0.013 | 70 |
| Base 1.5B, 8 examples in prompt | 0.998 | 0.143 | 0.172 | 0.198 | 91 |
| **LoRA 1.5B (step 500)** | **0.999** | **0.307** | **0.398** | **0.596** | **56** |

By test group (same files):

| Group | n | Zero-shot | 8-shot | **LoRA** |
|---|---:|---:|---:|---:|
| Held-out repos (etcd, vitest) | 171 | 0.04 | 0.32 | **0.87** |
| Cross-repo queries | 161 | 0.00 | 0.60 | **0.90** |
| Held-out shape `(A or B)` | 569 | 0.00 | 0.01 | **0.12** |

## What it means

- **On shapes it has seen, the fine-tuned model is right ~87-90% of the time,
  including on repos it never saw** (etcd, vitest). So it learned the query
  language, not repo-specific paths.
- **On the shape it never saw, it fails (12%), and the error analysis says
  exactly how.** Of 490 or-shape mistakes, nearly all are "missing or filter":
  given "find A or B under staging/src/ in kubernetes", it writes
  `A file:^staging/src/ repo:^kubernetes$` and drops B. Every training target
  had one identifier, so it learned "one term". The system prompt explains
  `(a or b)`, but 1,000 steps of one-term examples outweigh one sentence of
  instructions.
  - The lesson: fine-tuning narrows a model to its training distribution.
    Composition doesn't come for free. The fix is data (include a few or-queries
    from other repos), and the held-out test shows how big the gap is before
    you fix it.
- It's also the fastest setup (56 ms per query in a batch, because the prompt
  is shorter than the 8-shot one) and almost always valid even without
  constrained decoding.
- Remaining non-or mistakes are small: regex details on Go methods (25), a
  missing directory filter (12), and one invented repo name.

## Not done (and why)

- **A Claude baseline** (few-shot) needs your API key: `predict.py` would need a
  small Claude branch. It's the comparison that decides whether a 1.5B model is
  worth serving at all.
- **0.5B and 3B sizes.** Same config, change `model:`. Cheap to run; not run yet.
- **Constrained decoding** with the GBNF grammar happens at serving time
  (llama.cpp, week 7), along with 8-bit vs 4-bit quantisation.

## Your part this week

1. **Fix the or-shape gap the right way.** Add or-queries to training for a few
   repos, keep etcd and vitest held out, retrain, and re-score.
   - Report the before/after on the held-out shape *and* check the other groups
     didn't get worse.
   - Rule: don't touch the test split.
2. **Read 30 random training examples** in `train/data/train.jsonl` and count how
   many requests a real developer might actually type. That's your data-quality
   number.
3. **Explain in your own words**:
   - why the query is generated first and the English second
   - why validation loss picked step 500 and not step 1000
   - why "same files" is a better metric than exact match (hint: `repo:cobra`
     vs `repo:^cobra$`)
4. Try the 0.5B model (`model: mlx-community/Qwen2.5-Coder-0.5B-Instruct-bf16`):
   how much accuracy do you lose for a 3x smaller model?
