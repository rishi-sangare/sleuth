"""Generate a query for every test request with one model setup, for scoring
by `sleuth qeval`.

    train/.venv/bin/python train/predict.py --name base-fewshot
    train/.venv/bin/python train/predict.py --name lora --adapter train/adapters/qwen1.5b

Setups:
  - base, zero-shot: the system prompt only
  - base, few-shot (--fewshot 8): plus 8 training examples in the prompt
  - fine-tuned (--adapter): LoRA adapter, system prompt only

Greedy decoding (temp 0) so runs are repeatable. Writes
eval/qmodel/<name>.jsonl with {id, nl, gold, pred, ms}.
"""
import argparse
import json
import os
import random
import time

from mlx_lm import batch_generate, load
from mlx_lm.sample_utils import make_sampler

BASE = "mlx-community/Qwen2.5-Coder-1.5B-Instruct-bf16"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--name", required=True)
    ap.add_argument("--model", default=BASE)
    ap.add_argument("--adapter", default=None)
    ap.add_argument("--fewshot", type=int, default=0)
    ap.add_argument("--batch", type=int, default=32)
    ap.add_argument("--limit", type=int, default=0)
    args = ap.parse_args()

    test = [json.loads(l) for l in open("train/data/test.jsonl")]
    if args.limit:
        test = test[: args.limit]
    shots = []
    if args.fewshot:
        train = [json.loads(l) for l in open("train/data/train.jsonl")]
        rng = random.Random(0)
        # one example per shape where possible, so the prompt shows the variety
        by_shape = {}
        for t in rng.sample(train, len(train)):
            by_shape.setdefault(t["id"].rsplit("-", 1)[0], t)
        shots = list(by_shape.values())[: args.fewshot]

    model, tok = load(args.model, adapter_path=args.adapter)
    sampler = make_sampler(temp=0.0)
    os.makedirs("eval/qmodel", exist_ok=True)
    out = open(f"eval/qmodel/{args.name}.jsonl", "w")
    start = time.time()
    for i in range(0, len(test), args.batch):
        batch = test[i : i + args.batch]
        prompts = []
        for t in batch:
            msgs = [t["messages"][0]]
            for s in shots:
                msgs += [s["messages"][1], s["messages"][2]]
            msgs.append(t["messages"][1])
            prompts.append(tok.apply_chat_template(msgs, add_generation_prompt=True))
        t0 = time.time()
        resp = batch_generate(model, tok, prompts, max_tokens=96, sampler=sampler)
        ms = (time.time() - t0) * 1000 / len(batch)
        for t, text in zip(batch, resp.texts):
            pred = text.strip().splitlines()[0].strip().strip("`") if text.strip() else ""
            out.write(json.dumps({"id": t["id"], "nl": t["messages"][1]["content"],
                                  "gold": t["messages"][2]["content"], "pred": pred, "ms": round(ms, 1)}) + "\n")
        print(f"{min(i+len(batch), len(test))}/{len(test)}  {(time.time()-start):.0f}s", flush=True)
    out.close()


if __name__ == "__main__":
    main()
