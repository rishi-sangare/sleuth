# Week 7: serving, rollout, observability

Goal: take the week 6 query model from "a file of predictions" to something
you could run in production:
- served behind an API, with grammar-constrained decoding
- falling back to a bigger model when it's unsure
- rolled out in stages that undo themselves when something looks wrong
- visible in traces and dashboards

Everything runs locally. No API key needed: the "big model" is Qwen2.5-7B on
your Mac (Claude takes its place automatically when `ANTHROPIC_API_KEY` is
set).

## What got built

| Piece | What it does |
|---|---|
| `train/models/*.gguf` | step-500 adapter fused into the 1.5B, converted to GGUF: bf16 (3.1 GB), Q8_0 (1.6 GB), Q4_K_M (1.0 GB) |
| `scripts/serve-qmodel.sh` | llama-server on :6073 (OpenAI-compatible API, 8 slots, Prometheus `/metrics`) |
| `internal/qlang/grammar.gbnf` + `Grammar()` | the query language as GBNF, with the repo list filled in from the corpus, sent with every request |
| `internal/qassist` | `Chat` (any OpenAI-compatible server, with grammar and token logprobs), `Claude`, and `Cascade` (small first, escalate on error / invalid / low confidence / no results) |
| `internal/rollout` | stage controller: shadow -> 5% -> 25% -> 100%, sticky per-user buckets, automatic promotion and rollback |
| `internal/telemetry` | OpenTelemetry traces and metrics over OTLP, GenAI semantic conventions; also wraps the agent's `llm.Provider` |
| `scripts/observability.sh` + `observability/grafana/` | Grafana + Tempo + Prometheus in one container, with a provisioned "Sleuth: query assist rollout" dashboard |
| `sleuth qpredict / qcascade / rollout / qassist` | measure a served model, replay the cascade policy, replay traffic through a rollout, try one request |

## 1. Serving and quantisation

Fuse -> convert -> quantise:
```
train/.venv/bin/python -m mlx_lm fuse --model mlx-community/Qwen2.5-Coder-1.5B-Instruct-bf16 \
    --adapter-path train/adapters/qwen1.5b-step500 --save-path train/models/qmodel-1.5b-fused
train/.venv-gguf/bin/python train/llama.cpp-src/convert_hf_to_gguf.py train/models/qmodel-1.5b-fused \
    --outtype bf16 --outfile train/models/qmodel-1.5b-bf16.gguf
llama-quantize train/models/qmodel-1.5b-bf16.gguf train/models/qmodel-1.5b-Q8_0.gguf Q8_0
```
One snag: mlx-lm saves the tokenizer config in the newer transformers format
(`extra_special_tokens` as a list), which the converter's transformers can't
read. Renaming the key to `additional_special_tokens` fixed it.

Test set, 901 requests, through llama-server (8 concurrent requests):

| Setup | Size | Valid | Same files | Held-out repos | Cross-repo | Or-shape | req/s |
|---|---:|---:|---:|---:|---:|---:|---:|
| MLX bf16 + adapter (week 6) | 3.1 GB | 0.999 | 0.398 | 0.865 | 0.901 | 0.116 | - |
| GGUF bf16 + grammar | 3.1 GB | 0.999 | 0.395 | 0.871 | 0.894 | 0.111 | 10.5 |
| **GGUF Q8_0 + grammar** | **1.6 GB** | **0.999** | **0.392** | **0.865** | **0.894** | **0.107** | **14.2** |
| GGUF Q8_0, no grammar | 1.6 GB | 0.998 | 0.394 | 0.865 | 0.894 | 0.111 | 13.8 |
| GGUF Q4_K_M + grammar | 1.0 GB | 0.999 | 0.397 | 0.860 | 0.882 | 0.121 | 13.0 |
| Big model: Qwen2.5-7B-Instruct 4-bit, 8-shot | 4.3 GB | 0.994 | 0.468 | - | - | - | 4.7 |

- **Grammar versions:** the bf16, Q4 and Q8-no-grammar rows predate the
  final grammar change (section 2). The like-for-like Q8 run with that same
  grammar (`q8-grammar-v2`) scored 0.394, the same as the others. The
  bolded Q8 row uses the final grammar.
- **The few-shot examples matter a lot.** The same 7B with 8 shots picked
  differently scored 0.396 (MLX, `predict.py`, a random example per shape)
  vs 0.468 (served, the first example of each shape in `train.jsonl`).
  That's 7 points from the choice of examples alone.
- **Quantisation costs nothing measurable here.** Q8 and Q4 are within 1
  point of bf16 on every group; differences of that size are noise at
  n=171-569. Q8 is the default: half the memory of bf16, faster, and no
  sign of damage. Q4 saves another 600 MB, but its held-out groups slip by
  about 1 point. It's worth re-checking on a bigger test set before
  trusting it.
- **Latency:**
  - One request on its own: about 130 ms (8 ms prompt, about 120 ms for
    ~17 generated tokens).
  - 8 at once: 14 requests/s, but each one takes about 550 ms.
  - The week 6 "56 ms" was MLX batch throughput divided by the batch size,
    not a latency.
- **The big model** (7B, 8-shot) is better overall (0.468 vs 0.392) only
  because of the or-shape. On held-out repos it's much worse (0.57 vs
  0.87). The two models are wrong on different requests, so a cascade can
  beat both: the best possible choice per request would get 0.573.

## 2. The grammar, tested for real

Week 6 wrote `grammar.gbnf` and tested the Go side of it, but never sent it
to llama.cpp. Serving it found three bugs, all of them invisible to unit
tests:

1. **It didn't load.** llama.cpp ends a rule at a newline unless it's inside
   parentheses, and the `filter` rule's `| ...` continuation lines broke
   that. Fix: wrap the alternatives in `( ... )`. There's now a test that
   sends the grammar to a running llama-server (`SLEUTH_QMODEL_URL=...
   go test ./internal/qassist`).
2. **`repo:^etcdserver/` got through.**
   - The model put a directory in a repo filter.
   - The `repo:` rule only allows the 12 repo names, but the bare-word rule
     let the whole string through as a plain word, and Zoekt still reads it
     as a repo filter.
   - Fix: no `:` in bare words. "Invented repo name" mistakes went from 2
     to 0.
3. **`retry or backoff file:^balancer/ repo:^grpc-go$`** is valid and wrong.
   - Zoekt's `or` binds looser than the implicit AND, so this means
     "retry anywhere, or backoff in balancer/". The model wrote 32 of these
     on the test set.
   - Fix: `or` is only allowed inside parentheses, and the bare word `or`
     is excluded (GBNF has no "any word except", so it's spelled out
     character by character).

The third fix shows what a grammar can and can't do. With top-level `or`
blocked, the model writes `retry orbackoff ...` with a minimum token logprob
of **-8.5**: it's being pushed off the only answer it knows. The grammar
can't teach it `(a or b)`, which the training data never showed. But it
turns a silent wrong-meaning query into a very unsure one, and the cascade
escalates unsure answers. The real fix is still data (week 6 exercise 1).

Overall the grammar barely moves accuracy (the fine-tuned model was already
99.8% valid). What it buys is a guarantee: no invented repos, no wrong-scope
`or`, nothing Zoekt can't parse except the odd bad regex inside quotes.
`qlang.Valid` stays as the final check.

## 3. The cascade

```
request -> 1.5B (grammar, logprobs) -> valid? confident? finds files? -> serve
                                     \-> otherwise -> big model -> serve
```

`sleuth qcascade` replays saved predictions of both models through the
policy. This is exact because decoding is greedy, so it costs no model calls.
**Thresholds are picked on the validation split and reported on test.**

Validation split (223 requests, the same kinds of queries as training):

| Policy | Escalated | Accuracy |
|---|---:|---:|
| small only | 0 | 0.879 |
| big only | 1.00 | 0.762 |
| escalate if invalid or no files | 0.112 | **0.937** |
| + min token logprob < -1 (default) | 0.112 | **0.937** |
| + min token logprob < -0.25 | 0.229 | 0.915 |
| best possible (oracle) | - | 0.937 |

On validation, "no results" alone reaches the oracle. The min-logprob score
separates right from wrong answers very well (AUROC 0.944).

Test split (901 requests, mostly the held-out or-shape):

| Policy | Escalated | Accuracy |
|---|---:|---:|
| small only | 0 | 0.392 |
| big only | 1.00 | 0.468 |
| **default (picked on valid)** | **0.108** | **0.422** |
| min logprob < -0.25 | 0.400 | 0.463 |
| best possible (oracle) | - | 0.573 |

**The confidence signal degrades under distribution shift.**
- AUROC drops from 0.944 to 0.737.
- The threshold that was right on validation recovers 3 of the 18 available
  points on test.
- On the or-shape, the small model is *confidently* wrong: it writes a
  one-term query with high logprobs. That's what a model does on inputs
  unlike its training data.
- Lowering the threshold to -0.25 would catch more, at 4x the escalations.

That's a cost decision, so it's yours (below). It's also why the rollout
doesn't trust the cascade's own confidence and adds its own checks.

## 4. Rollout

`internal/rollout` decides which model serves each request. `sleuth rollout`
replays thousands of requests through it, using cached model answers
(greedy, so a cached answer is what the model would say) and their recorded
single-request latencies.

Stages:
- **shadow (0%)**: the incumbent serves everything. The candidate runs on the
  side and is compared, never shown.
- **canary 5% -> 25% -> 100%**: users are bucketed by a hash of their id, so
  the same user always gets the same arm. 10% of canary requests are also
  sent to the incumbent so comparison continues.
- Promote after 100 candidate requests at a stage with every check passing.
  Roll back at once (to 0%, done) when a check fails.

Checks, over the last 200 requests per arm (and only once there are 50):

| Check | Threshold | Why it can't be gamed by one request |
|---|---|---|
| bad rate (invalid / error / no files) vs incumbent | +3 points | min 50 samples |
| judged disagreements | candidate must win at least half | min 20 judged |
| escalation rate | under 30% | above that the small model isn't paying for itself |
| p95 latency | under 1.5 s | |
| agreement with incumbent | alert below 80% | **alert only, see below** |

### The first design rolled back a better model

The first version rolled back when the candidate's results matched the
incumbent's less than 80% of the time. On healthy traffic it promoted the
cascade to 100%, where users got **92% right instead of 77%**. Then it rolled
it back, because agreement was 78%.

Agreement assumes the incumbent is right. When the candidate is better, it
disagrees more, so the check punished the improvement.

Fix:
- Low agreement now raises an **alert**.
- A sample of disagreements (50%) goes to a **judge** that says which side
  was right. In production that's an LLM judge (Claude) or a person; in the
  replay, the gold answer plays the judge.
- Rollback depends on the judge.
- A unit test found a follow-up hole: with low agreement and fewer than 20
  verdicts, the controller promoted anyway on "no failures". Now promotion
  waits for verdicts whenever agreement is low.

### Scenarios (4,000 requests each)

Incumbent: the 7B (8-shot). Candidate: the cascade (Q8 1.5B with grammar,
escalating to the 7B). "Served ok" is what users got, checked against gold.
"If inc" and "if cand" are counterfactuals from the cache: what if one arm had
served everything? The controller never sees gold or counterfactuals.

**Healthy traffic** (the kinds of requests it was trained on):

| Requests | Stage | Agreement | Judged (won/lost) | Served ok | If inc | If cand |
|---|---|---:|---:|---:|---:|---:|
| 1-250 | shadow -> 5% at 100 | 0.81 | 12/0 | 0.728 | 0.724 | 0.904 |
| 251-2000 | 5% | ~1.0 | 1/0 | 0.783 | 0.775 | 0.925 |
| 2001-2500 | 5% -> 25% at 2120 | 0.75 | - | 0.778 | 0.742 | 0.914 |
| 2501-2750 | 25% -> 100% at 2542 | 0.73 | 4/0 | 0.908 | 0.772 | 0.920 |
| 2751-4000 | 100%, alert at 3072 | 0.80 | 11/0 | 0.910 | 0.752 | 0.910 |

Promoted all the way. Users went from about 77% to 91% right. The candidate
won all 28 decisive judged disagreements. Agreement still hovered around
the 80% line and raised one alert, which is the case the first design got
wrong.

**Bad release** (candidate = the untuned base 1.5B, same serving setup):
- Held in shadow at request 100: "escalation rate 100% > 30%".
- Grammar-constrained but untrained, it's unsure on every token, so every
  request would go to the big model.
- It was never served to anyone. Shadow agreement was 99%, but only because
  every answer was the big model's. Agreement alone would have promoted it,
  and the escalation check caught it.
- (Its cached answers straddle the final grammar change; with 100%
  escalation that changes nothing.)

**Traffic shift** (from request 2,000, 60% of requests are the held-out
"A or B" shape):

| Requests | Stage | Agreement | Judged (won/lost) | Served ok | If inc | If cand |
|---|---|---:|---:|---:|---:|---:|
| 1-2000 | as healthy | | | 0.776 | 0.769 | 0.923 |
| 2001-2500 | 5% -> 25% at 2208 | 0.33-1.0 | 1/0 | 0.492 | 0.498 | 0.472 |
| 2501-2750 | 25% -> 100% at 2575 | 0.52 | 1/0 | 0.500 | 0.472 | 0.484 |
| 2751-4000 | 100%, alert at 2978 | 0.26-0.51 | 4/4 | 0.474 | 0.497 | 0.474 |

- **What happened:** accuracy fell from 0.78 to about 0.48, agreement
  collapsed, and the controller raised an alert about 1,000 requests after
  the shift. It didn't roll back.
- **Why no rollback was right:** the counterfactuals show both models fall
  to about 0.48-0.50 on this traffic. Rolling back would buy about 2
  points, within noise. The judged disagreements came out 4-4 (most
  disagreements are "both wrong", which counts for neither side).
- **The right fix is retraining** (week 6 exercise 1), not a rollback. A
  rollout controller protects against bad *releases*. Bad *inputs* need
  monitoring, and that's what the alert is for.
- **A weakness it exposed:** verdicts carry over between stages, because
  they're scarce. So the 12 wins from healthy traffic in the shadow stage
  still counted when the 25% -> 100% promotion happened, after the shift
  had started. Expiring verdicts by time, or resetting them when agreement
  drops, would react faster but needs more judging. That trade-off is
  yours.
- Tuning thresholds until this replay "passes" would be overfitting the
  controller to one scenario, so I didn't.

## 5. Observability

`scripts/observability.sh` starts `grafana/otel-lgtm` (OTel Collector,
Tempo, Prometheus, Loki, Grafana) on localhost. Sleuth exports to it when
`OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` is set; otherwise
telemetry is a no-op.

Traces:
- `invoke_agent sleuth` -> `chat claude-...` per model call (agent runs)
- `qassist.request` -> `qassist.cascade` -> `chat qmodel-1.5b-Q8_0`, `zoekt.search`, `chat qwen2.5-7b...`
- Model-call spans use the GenAI conventions: `gen_ai.operation.name`,
  `gen_ai.provider.name`, `gen_ai.request.model`, `gen_ai.response.model`,
  `gen_ai.usage.input_tokens` / `output_tokens`.

Metrics:
- `gen_ai.client.operation.duration`, `gen_ai.client.token.usage` (standard)
- `sleuth.qassist.requests{arm, outcome, served, reason}`,
  `sleuth.qassist.duration{arm}`, `sleuth.rollout.percent`,
  `sleuth.rollout.events{kind}`,
  `sleuth.rollout.shadow_comparisons{agree, verdict}`

The dashboard (`observability/grafana/dashboards/qassist.json`) shows the
rollout stage, promotions and rollbacks, shadow agreement, bad rate per arm,
escalations by reason, latency p50/p95 per arm, model-call p95, tokens and
model errors.

![Grafana during the traffic-shift replay: 5% -> 25% -> 100%, agreement falling after the shift, escalations rising](img/week-07-dashboard.jpg)

The screenshot is the paced traffic-shift replay plus a live `qpredict` run
(it shows up as model `otel-live-valid`, because qpredict labels the model
with the run name). The bundled Prometheus scrapes once a minute, so the
lines are coarse.

**Langfuse was not set up.** The self-hosted version needs Postgres,
ClickHouse, Redis and MinIO, and Docker on this machine has 7.7 GB shared
with about 30 other containers. Since the spans follow the GenAI
conventions, pointing the exporter at Langfuse's OTLP endpoint
(`/api/public/otel`) is a config change, not a code change.

## Not done (and why)

- **Claude as the big model**: wired in (`qassist.Claude`, used by `sleuth
  qassist` when the key is set) but not measured, because there's no key.
  The 7B is a weak stand-in: it's worse than the 1.5B on everything except
  the or-shape.
- **Langfuse**: see above.
- **A real load test**: the replay uses recorded latencies. Concurrency
  behaviour (14 req/s at 8 slots) comes from `qpredict` runs, not from a
  load generator against a running service. Week 8 puts the cascade behind
  the API, where `hey` or `vegeta` can hit it.

## Your part this week

1. **Set the thresholds.** They're product decisions, and the defaults are
   just a starting point.
   - Escalation: the `qcascade` tables give the accuracy you get for each
     escalation rate. Pick a point and write one sentence on why (cost of a
     big-model call vs a wrong query). Then set `DefaultPolicy` in
     `internal/qassist/cascade.go`.
   - Rollback: `DefaultConfig` in `internal/rollout/rollout.go`. How many
     samples before a check counts? How big a gap is a regression and not
     noise? (Hint: with 200 requests and a 10% bad rate, one standard error
     is about 2 points.)
2. **Break it on purpose.** Stop the 7B server mid-replay, or point
   `-candidate` at the Q4 server. Predict what the controller will do, then
   run it.
3. **Explain in your own words**:
   - why agreement with the incumbent is a bad rollback signal and what
     replaced it
   - why the confidence threshold picked on validation underperformed on
     test
   - what a grammar guarantees and what it can't fix
4. **Read one trace** in Grafana (Explore -> Tempo -> service `sleuth`) for
   an escalated request and say where the time went.
