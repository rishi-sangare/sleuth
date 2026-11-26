"""Split the described queries and write MLX chat-format training files.

    python3 train/prep.py

Split rules (decided before training, never tuned on test):
  - test = every query from two held-out repos (etcd, vitest), plus every
    query of one held-out shape ("or_terms"), plus 15% of the cross-repo
    queries (no repo) chosen by a hash of the query.
    Held-out repos check the model isn't memorising repo-specific paths;
    the held-out shape checks it composes syntax it only saw in parts.
  - valid = 5% of the rest (by hash), used only for early stopping/loss.
  - Both phrasings of one query always land in the same split, so a
    paraphrase of a test query is never in training.

Writes train/data/{train,valid,test}.jsonl (chat format, one example per
phrasing) and data/qgen/split.jsonl (every query with its split).
"""
import hashlib
import json
import os
from collections import Counter

HELD_OUT_REPOS = {"etcd", "vitest"}
HELD_OUT_SHAPES = {"or_terms"}
REPOS = ["kubernetes", "prometheus", "etcd", "containerd", "grpc-go", "caddy", "hugo", "cli", "cobra", "gin", "hono", "vitest"]

SYSTEM = (
    "Translate the developer's request into one Zoekt code search query. "
    "Repositories: " + ", ".join(REPOS) + ". "
    "Filters: repo:^name$, file:regex (file:^dir/ for a directory, -file:_test\\.go$ to exclude Go tests), "
    "sym:Name (definitions), lang:go|typescript, case:yes, type:file (match file names). "
    'Quoted strings are regexes with backslashes doubled, e.g. "func \\\\(c \\\\*T\\\\)". '
    "(a or b) means either. Reply with the query only."
)


def bucket(s, n=100):
    return int(hashlib.sha1(s.encode()).hexdigest(), 16) % n


def split_of(e):
    if e["shape"] in HELD_OUT_SHAPES or e.get("repo") in HELD_OUT_REPOS:
        return "test"
    if not e.get("repo") and bucket("t" + e["query"]) < 15:
        return "test"
    if bucket("v" + e["query"]) < 5:
        return "valid"
    return "train"


def main():
    exs = [json.loads(l) for l in open("data/qgen/described.jsonl")]
    os.makedirs("train/data", exist_ok=True)
    files = {s: open(f"train/data/{s}.jsonl", "w") for s in ("train", "valid", "test")}
    counts, shapes = Counter(), Counter()
    with open("data/qgen/split.jsonl", "w") as sf:
        for e in exs:
            e["split"] = split_of(e)
            sf.write(json.dumps(e) + "\n")
            for nl in e["nl"]:
                row = {"messages": [
                    {"role": "system", "content": SYSTEM},
                    {"role": "user", "content": nl},
                    {"role": "assistant", "content": e["query"]},
                ], "id": e["id"]}
                files[e["split"]].write(json.dumps(row) + "\n")
                counts[e["split"]] += 1
            shapes[(e["split"], e["shape"])] += 1
    for f in files.values():
        f.close()
    print("examples (one per phrasing):", dict(counts))
    for s in ("train", "valid", "test"):
        print(s, {k[1]: v for k, v in sorted(shapes.items()) if k[0] == s})


if __name__ == "__main__":
    main()
