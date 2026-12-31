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
