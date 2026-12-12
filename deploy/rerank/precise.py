"""Run the pinned multilingual MiniLM INT8 sidecar for Levara precise search."""

import argparse
import hashlib
import os
import platform
import shutil
import tempfile
from pathlib import Path
from threading import Lock
from urllib.request import urlopen


MODEL = "cross-encoder/mmarco-mMiniLMv2-L12-H384-v1"
REVISION = "1427fd652930e4ba29e8149678df786c240d8825"
TOKENIZER = ("tokenizer.json", "62c24cdc13d4c9952d63718d6c9fa4c287974249e16b7ade6d5a85e7bbb75626")  # gitleaks:allow (public tokenizer SHA-256)
ARM64 = ("onnx/model_qint8_arm64.onnx", "1825907d6c1a9001ff78124780bbde20a614a8c3df3b63409cf3c72c6fe5c8b4")
AVX2 = ("onnx/model_quint8_avx2.onnx", "6c2513767fb63d008a4377bef7a7a3555433d9436342bb53e35a3a72ffc52d4b")
WEIGHTS = {"arm64": ARM64, "aarch64": ARM64, "x86_64": AVX2, "amd64": AVX2}


def verify(path: Path, expected: str) -> None:
    with path.open("rb") as source:
        actual = hashlib.file_digest(source, "sha256").hexdigest()
    if actual != expected:
        raise ValueError(f"{path}: SHA-256 {actual}, expected {expected}")


def asset(directory: Path, name: str, digest: str, offline: bool) -> Path:
    path = directory / name
    # The benchmark and some offline bundles keep both files in one directory.
    if offline and not path.is_file():
        path = directory / Path(name).name
    if offline:
        verify(path, digest)
        return path
    if path.is_file():
        try:
            verify(path, digest)
        except ValueError:
            pass  # Replace a damaged cache entry only after the new copy verifies.
        else:
            return path

    path.parent.mkdir(parents=True, exist_ok=True)
    url = f"https://huggingface.co/{MODEL}/resolve/{REVISION}/{name}?download=true"
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
        pending = Path(tmp.name)
    try:
        with urlopen(url, timeout=60) as response, pending.open("wb") as target:
            shutil.copyfileobj(response, target)
        verify(pending, digest)
        pending.replace(path)
    finally:
        pending.unlink(missing_ok=True)
    return path


def load_scorer(tokenizer_path: Path, weights_path: Path):
    import numpy as np
    import onnxruntime as ort
    from tokenizers import Tokenizer

    tokenizer = Tokenizer.from_file(str(tokenizer_path))
    tokenizer.enable_padding(pad_id=tokenizer.token_to_id("<pad>"), pad_token="<pad>")
    options = ort.SessionOptions()
    options.intra_op_num_threads = 4
    options.inter_op_num_threads = 1
    options.execution_mode = ort.ExecutionMode.ORT_SEQUENTIAL
    session = ort.InferenceSession(str(weights_path), sess_options=options, providers=["CPUExecutionProvider"])
    lock = Lock()

    def rank(query, documents, limit):
        tokenizer.enable_truncation(max_length=limit, strategy="longest_first")
        pairs = tokenizer.encode_batch([(query, document) for document in documents])
        inputs = {
            "input_ids": np.asarray([pair.ids for pair in pairs], dtype=np.int64),
            "attention_mask": np.asarray([pair.attention_mask for pair in pairs], dtype=np.int64),
        }
        logits = session.run(None, inputs)[0]
        if logits.shape != (len(documents), 1) or not np.isfinite(logits).all():
            raise ValueError(f"invalid reranker output (shape {logits.shape})")
        order = sorted(range(len(documents)), key=lambda i: -logits[i, 0])
        return order, limit == 128 and any(pair.overflowing for pair in pairs)

    def score(query: str, documents: list[str]) -> list[float]:
        with lock:
            order, truncated = rank(query, documents, 512 if len(documents) <= 10 else 128)
            if truncated:
                shortlist = order[:10]
                refined, _ = rank(query, [documents[i] for i in shortlist], 512)
                order[:10] = [shortlist[i] for i in refined]

        # Consumers sort by score. Ordinals preserve the head and tail across passes.
        scores = [0.0] * len(order)
        for position, i in enumerate(order):
            scores[i] = float(len(order) - position)
        return scores

    return score


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model-dir", type=Path, help="read pinned files from this local directory, offline")
    parser.add_argument("--port", type=int, default=9103)
    parser.add_argument("--prepare-only", action="store_true", help="verify model files and exit")
    args = parser.parse_args()
    weights = WEIGHTS.get(platform.machine().lower())
    if weights is None:
        parser.error(f"unsupported CPU {platform.machine()!r}; use ARM64 or x86-64 with AVX2")

    cache = Path(os.environ.get("XDG_CACHE_HOME", Path.home() / ".cache")) / "levara" / "rerank" / REVISION
    directory = args.model_dir if args.model_dir is not None else cache
    offline = args.model_dir is not None
    tokenizer_path = asset(directory, *TOKENIZER, offline)
    weights_path = asset(directory, *weights, offline)
    if args.prepare_only:
        print(weights_path)
        return

    import uvicorn
    from app import create_app

    app = create_app(lambda: load_scorer(tokenizer_path, weights_path), str(directory), MODEL, max_documents=20)
    uvicorn.run(app, host="127.0.0.1", port=args.port)


if __name__ == "__main__":
    main()
