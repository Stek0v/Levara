"""Loopback playback of the embedding service's exact responses for a frozen workload."""
from collections import Counter
from contextlib import contextmanager
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
import socket
import threading

import requests


@contextmanager
def replay_embeddings(endpoint, model, queries):
    responses = {}
    digests = {}
    for query in sorted(set(queries)):
        res = requests.post(endpoint, json={"model": model, "input": [query]}, timeout=30)
        res.raise_for_status()
        data = res.json()["data"]
        if len(data) != 1 or len(data[0]["embedding"]) != 768 or not all(map(math.isfinite, data[0]["embedding"])):
            raise ValueError("unexpected embedding shape or nonfinite value")
        responses[query] = res.content
        digests[query] = sha256(res.content).hexdigest()
    calls = Counter()
    lock = threading.Lock()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        disable_nagle_algorithm = True

        def do_POST(self):
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            inputs = body.get("input") if isinstance(body, dict) else None
            if (not isinstance(inputs, list) or len(inputs) != 1 or not isinstance(inputs[0], str)
                    or self.path != "/v1/embeddings" or body.get("model") != model or inputs[0] not in responses):
                with lock:
                    calls["miss"] += 1
                self.send_error(404, "unrecorded embedding request")
                return
            response = responses[inputs[0]]
            with lock:
                calls["hit"] += 1
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(response)))
            self.end_headers()
            self.wfile.write(response)

        def log_message(self, *args):
            pass

    class ReplayServer(ThreadingHTTPServer):
        request_queue_size = socket.SOMAXCONN

    with ReplayServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/v1/embeddings", calls, digests
        finally:
            server.shutdown()
            thread.join()
