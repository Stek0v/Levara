"""Offline checks for the pinned model installer and bounded search endpoint."""

import hashlib
from io import BytesIO

import pytest
from fastapi.testclient import TestClient

import precise
from app import create_app


def test_download_verifies_before_publishing_and_reuses_cache(tmp_path, monkeypatch):
    data = b"fixture weights"
    digest = hashlib.sha256(data).hexdigest()
    urls = []

    def download(url, timeout):
        urls.append(url)
        return BytesIO(data)

    monkeypatch.setattr(precise, "urlopen", download)
    name = "onnx/weights.onnx"
    with pytest.raises(ValueError, match="SHA-256"):
        precise.asset(tmp_path, name, "0" * 64, offline=False)
    assert list((tmp_path / "onnx").iterdir()) == []

    path = precise.asset(tmp_path, name, digest, offline=False)
    assert path.read_bytes() == data
    assert precise.asset(tmp_path, name, digest, offline=False) == path
    path.write_bytes(b"damaged cache")
    assert precise.asset(tmp_path, name, digest, offline=False).read_bytes() == data
    assert urls == [f"https://huggingface.co/{precise.MODEL}/resolve/{precise.REVISION}/{name}?download=true"] * 3


def test_offline_flat_and_nested_assets(tmp_path, monkeypatch):
    monkeypatch.setattr(precise, "urlopen", lambda *a, **k: pytest.fail("unexpected network request"))
    name = "onnx/weights.onnx"
    data = b"local weights"
    digest = hashlib.sha256(data).hexdigest()
    with pytest.raises(FileNotFoundError):
        precise.asset(tmp_path, name, digest, offline=True)

    flat = tmp_path / "weights.onnx"
    flat.write_bytes(data)
    assert precise.asset(tmp_path, name, digest, offline=True) == flat
    nested = tmp_path / name
    nested.parent.mkdir()
    flat.rename(nested)
    assert precise.asset(tmp_path, name, digest, offline=True) == nested

    nested.write_bytes(b"corrupt")
    with pytest.raises(ValueError, match="SHA-256"):
        precise.asset(tmp_path, name, digest, offline=True)
    assert nested.read_bytes() == b"corrupt"


def test_candidate_limit_and_raw_scores():
    calls = []

    def score(query, docs):
        calls.append((query, docs))
        return [-3.0, -0.5]

    with TestClient(create_app(lambda: score, "offline", precise.MODEL, max_documents=20)) as client:
        assert client.get("/health").json()["ok"]
        assert client.post("/rerank", json={"query": "q", "documents": ["a"] * 21}).status_code == 422
        assert client.post("/rerank", json={"query": "q", "documents": []}).json()["results"] == []
        body = client.post("/rerank", json={"query": "q", "documents": ["a", "b"], "top_n": 1}).json()
        assert calls == [("q", ["a", "b"])]
        assert body["model"] == precise.MODEL
        assert body["results"] == [{"index": 1, "relevance_score": -0.5}]


def test_precise_two_pass_ranking(tmp_path, monkeypatch):
    import numpy as np
    import onnxruntime as ort
    from tokenizers import Tokenizer, models, pre_tokenizers

    vocabulary = ["<unk>", "<pad>", "q", "w"] + [f"D{i}" for i in range(12)]
    tokenizer = Tokenizer(models.WordLevel({v: i for i, v in enumerate(vocabulary)}, "<unk>"))
    tokenizer.pre_tokenizer = pre_tokenizers.WhitespaceSplit()
    tokenizer_file = tmp_path / "tokenizer.json"
    tokenizer.save(str(tokenizer_file))
    calls = []

    class Session:
        def run(self, _outputs, inputs):
            ids = inputs["input_ids"]
            documents = ids[:, 1] - vocabulary.index("D0")
            calls.append((ids.shape[1], documents.tolist()))
            # The first pass ties D10 and D11. Full scores rank D6 first,
            # with all other logits tied and below every first-pass score.
            logits = np.minimum(documents, 10) if ids.shape[1] == 128 else np.where(documents == 6, -1, -2)
            return [logits.astype(np.float32).reshape(-1, 1)]

    monkeypatch.setattr(ort, "InferenceSession", lambda *args, **kwargs: Session())
    with TestClient(create_app(lambda: precise.load_scorer(tokenizer_file, "stub.onnx"),
                               "offline", precise.MODEL, max_documents=20)) as client:
        def check(count, extra_tokens, expected, passes, top_n=None):
            calls.clear()
            docs = [f"D{i}" + " w" * extra_tokens for i in range(count)]
            response = client.post("/rerank", json={"query": "q", "documents": docs, "top_n": top_n})
            assert response.status_code == 200
            assert response.json()["results"] == [
                {"index": i, "relevance_score": float(count - pos)}
                for pos, i in enumerate(expected[:top_n])
            ]
            assert calls == passes

        check(10, 600, [6, 0, 1, 2, 3, 4, 5, 7, 8, 9], [(512, list(range(10)))])
        first = [10, 11, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0]
        check(12, 126, first, [(128, list(range(12)))])  # Exact fit including the query.
        refined = [6, 10, 11, 9, 8, 7, 5, 4, 3, 2, 1, 0]
        check(12, 600, refined, [(128, list(range(12))), (512, first[:10])])
        check(12, 127, refined, [(128, list(range(12))), (129, first[:10])], top_n=5)
