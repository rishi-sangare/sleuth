"""Write plain-English search requests for each generated query, with a local
LLM (Qwen2.5-7B-Instruct, 4-bit, MLX). No API key or network needed after
the first model download.

    train/.venv/bin/python train/describe.py [--n 3000] [--batch 16]

Reads data/qgen/queries.jsonl, writes data/qgen/described.jsonl with an
"nl" list of 2 requests per query (one short, one conversational), and logs
what it rejected and why.

Checks on each request (rejected ones are logged, never silently kept):
  - it must not contain query syntax (repo:, sym:, file:, ...); a request
    that spells out the answer teaches the model nothing
  - it must mention the key fact (the symbol, error text, file name, ...)
  - it must be between 4 and 60 words
"""
import argparse
import json
import re
import time

from mlx_lm import batch_generate, load
from mlx_lm.sample_utils import make_sampler

GEN_MODEL = "mlx-community/Qwen2.5-7B-Instruct-4bit"

SYNTAX = """Query syntax, for your understanding only (never write it in the request):
repo:^NAME$ = only that repository. file:^dir/ = only files under dir. file:X$ type:file = files whose name matches.
sym:NAME = where NAME is defined. lang:go = Go files only. case:yes = exact upper/lower case.
-file:_test\\.go$ = excluding Go test files. "..." = an exact phrase (backslashes are regex escapes).
(A or B) = either term."""

PROMPT = """A developer typed a request into a code search box, and it was turned into this search query:

{query}

Facts behind the query: {facts}

{syntax}

Constraints in this query, and ONLY these: {constraints}
Write two requests the developer might have typed:
1. a short one, like a search box (3-10 words)
2. a natural question or instruction (10-30 words)
Each request must state every constraint listed above in plain words, and must not add any other constraint.
Don't use query syntax like repo:, sym:, file:, lang:, ^ or $.
Answer with exactly two lines, "1. <request>" and "2. <request>", with no labels or quotes."""

SYNTAX_RE = re.compile(r"\b(repo|sym|file|lang|case|type|content):|\^|\$\s|-file")


def key_fact(facts):
    for k in ("symbol", "error_message", "file_name", "identifier", "method", "identifier_a"):
        if k in facts:
            v = facts[k]
            return v[:20] if k == "error_message" else (v.rsplit(".", 1)[0] if k == "file_name" else v)
    return None


def constraints(q):
    c = []
    m = re.search(r"repo:\^([\w.-]+)\$", q)
    if m:
        c.append(f"only in the {m.group(1)} repository")
    m = re.search(r"file:\^([^ ]+?)/ ", q + " ")
    if m:
        c.append("only under the directory " + m.group(1).replace("\\", "") + "/")
    if "-file:_test" in q:
        c.append("excluding test files")
    if "case:yes" in q:
        c.append("exact upper/lower case")
    m = re.search(r"lang:(\w+)", q)
    if m:
        c.append(f"only {m.group(1)} code")
    if "type:file" in q:
        c.append("match file names, not file contents")
    if " or " in q:
        c.append("either of the two names")
    if "sym:" in q:
        c.append("where it is defined")
    return c or ["none"]


LABEL_RE = re.compile(r"^(a |the )?(short|natural|longer)[^:]{0,40}:\s*", re.I)


def check(text, ex):
    q = ex["query"]
    low = text.lower()
    # constraints the query does not have must not appear in the request
    if "test" in low and "-file:_test" not in q:
        return "adds a test-file constraint"
    if ("case-sensitive" in low or "exact case" in low or "case sensitive" in low) and "case:yes" not in q:
        return "adds a case constraint"
    words = len(text.split())
    if words < 3 or words > 60:
        return "length"
    if SYNTAX_RE.search(text):
        return "contains query syntax"
    fact = key_fact(ex["facts"])
    if fact and fact.lower() not in text.lower():
        return "misses key fact"
    return None


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--inp", default="data/qgen/queries.jsonl")
    ap.add_argument("--out", default="data/qgen/described.jsonl")
    ap.add_argument("--n", type=int, default=0)
    ap.add_argument("--batch", type=int, default=16)
    args = ap.parse_args()

    exs = [json.loads(l) for l in open(args.inp)]
    if args.n:
        exs = exs[: args.n]
    model, tok = load(GEN_MODEL)
    sampler = make_sampler(temp=0.7, top_p=0.9)
    rejected = {}
    kept = 0
    start = time.time()
    with open(args.out, "w") as out:
        for i in range(0, len(exs), args.batch):
            batch = exs[i : i + args.batch]
            prompts = [
                tok.apply_chat_template(
                    [{"role": "user", "content": PROMPT.format(query=e["query"], facts=json.dumps(e["facts"]), syntax=SYNTAX, constraints="; ".join(constraints(e["query"])))}],
                    add_generation_prompt=True,
                )
                for e in batch
            ]
            resp = batch_generate(model, tok, prompts, max_tokens=120, sampler=sampler)
            for e, text in zip(batch, resp.texts):
                nl = []
                for line in text.splitlines():
                    m = re.match(r"\s*[12][.)]\s*(.+)", line)
                    if not m:
                        continue
                    cand = LABEL_RE.sub("", m.group(1).strip()).strip().strip('"').strip()
                    why = check(cand, e)
                    if why:
                        rejected[why] = rejected.get(why, 0) + 1
                    else:
                        nl.append(cand)
                if nl:
                    e["nl"] = nl
                    out.write(json.dumps(e) + "\n")
                    kept += 1
                else:
                    rejected["no usable request"] = rejected.get("no usable request", 0) + 1
            done = i + len(batch)
            rate = done / (time.time() - start)
            print(f"{done}/{len(exs)}  kept {kept}  {rate:.1f}/s  eta {(len(exs)-done)/rate/60:.0f} min  rejected {rejected}", flush=True)


if __name__ == "__main__":
    main()
