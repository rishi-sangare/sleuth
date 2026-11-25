"""Embed data/chunks.jsonl with Qwen3-Embedding-0.6B and load it into Postgres.

Usage (from the repo root):
    embed/.venv/bin/python embed/embed.py [--chunks data/chunks.jsonl] [--resume]

Writes into the `chunks` table (see internal/store/schema.sql), in batches,
so an interrupted run can continue with --resume. Builds the HNSW index at
the end (building it after the bulk load is much faster than maintaining it
row by row).
"""
import argparse
import io
import json
import os
import sys
import time

import numpy as np
import psycopg
import torch
from sentence_transformers import SentenceTransformer

MODEL = "Qwen/Qwen3-Embedding-0.6B"
DB = os.environ.get("SLEUTH_DB", "postgres://sleuth:sleuth@localhost:5433/sleuth")


def load_model():
    device = "mps" if torch.backends.mps.is_available() else "cpu"
    m = SentenceTransformer(MODEL, device=device, model_kwargs={"torch_dtype": torch.float16})
    m.max_seq_length = 512
    return m


def halfvec_literal(v: np.ndarray) -> str:
    return "[" + ",".join(f"{x:.5f}" for x in v) + "]"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--chunks", default="data/chunks.jsonl")
    ap.add_argument("--batch", type=int, default=256)
    ap.add_argument("--resume", action="store_true")
    args = ap.parse_args()

    rows = [json.loads(line) for line in open(args.chunks)]
    with psycopg.connect(DB, autocommit=True) as conn:
        if not args.resume:
            conn.execute("TRUNCATE chunks")
            conn.execute("DROP INDEX IF EXISTS chunks_embedding_idx")
        done = {r[0] for r in conn.execute("SELECT id FROM chunks").fetchall()}
        todo = [r for r in rows if r["id"] not in done]
        print(f"{len(rows)} chunks, {len(done)} already embedded, {len(todo)} to go", flush=True)
        if not todo:
            return
        model = load_model()
        start = time.time()
        for i in range(0, len(todo), args.batch):
            batch = todo[i : i + args.batch]
            vecs = model.encode([r["text"] for r in batch], batch_size=32, normalize_embeddings=True)
            buf = io.StringIO()
            with conn.cursor() as cur:
                with cur.copy("COPY chunks (id, repo, path, start_line, end_line, name, kind, embedding) FROM STDIN") as cp:
                    for r, v in zip(batch, vecs):
                        cp.write_row((r["id"], r["repo"], r["path"], r["start"], r["end"], r["name"], r["kind"], halfvec_literal(v)))
            n = i + len(batch)
            rate = n / (time.time() - start)
            eta = (len(todo) - n) / rate
            print(f"{n}/{len(todo)}  {rate:.0f}/s  eta {eta/60:.0f} min", flush=True)
        print("building HNSW index...", flush=True)
        t = time.time()
        # Docker gives Postgres only 64 MB of /dev/shm, and a parallel index
        # build allocates its work memory there ("No space left on device").
        # One worker with 512 MB of ordinary memory builds it in ~25 s.
        conn.execute("SET maintenance_work_mem = '512MB'")
        conn.execute("SET max_parallel_maintenance_workers = 0")
        conn.execute("CREATE INDEX IF NOT EXISTS chunks_embedding_idx ON chunks USING hnsw (embedding halfvec_cosine_ops)")
        print(f"index built in {time.time()-t:.0f}s; total {(time.time()-start)/60:.1f} min", flush=True)


if __name__ == "__main__":
    sys.exit(main())
