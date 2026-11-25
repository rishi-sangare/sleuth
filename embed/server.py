"""Tiny HTTP server that embeds search queries with the same model as embed.py.

    embed/.venv/bin/python embed/server.py      # listens on :6071

POST /embed  {"texts": ["..."], "query": true}  ->  {"vectors": [[...1024 floats...]], "ms": 12}

Queries get Qwen3-Embedding's "query" instruction prompt; documents don't.
Using different prompts for the two sides is how the model was trained.
"""
import json
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Lock

from embed import load_model

model = load_model()
lock = Lock()  # one GPU, one encode at a time


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path != "/embed":
            self.send_error(404)
            return
        try:
            req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))))
            texts = req["texts"]
            if not isinstance(texts, list) or not texts or len(texts) > 64:
                raise ValueError("texts must be a list of 1-64 strings")
        except Exception as e:  # bad request: tell the caller why
            body = json.dumps({"error": str(e)}).encode()
            self.send_response(400)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)
            return
        t = time.time()
        with lock:
            kwargs = {"prompt_name": "query"} if req.get("query") else {}
            vecs = model.encode(texts, normalize_embeddings=True, **kwargs)
        body = json.dumps({"vectors": [v.tolist() for v in vecs], "ms": int((time.time() - t) * 1000)}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):  # health check
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    print("embedding server on :6071", flush=True)
    ThreadingHTTPServer(("127.0.0.1", 6071), Handler).serve_forever()
