"""Levara's Cohere-compatible reranking API and configurable Optimum backend."""

from __future__ import annotations

import logging
import os
import time
from collections.abc import Callable
from contextlib import asynccontextmanager

from fastapi import FastAPI, HTTPException
from pydantic import BaseModel, Field


class RerankRequest(BaseModel):
    query: str
    documents: list[str] = Field(default_factory=list)
    top_n: int | None = None
    model: str | None = None


class RerankResult(BaseModel):
    index: int
    relevance_score: float


class RerankResponse(BaseModel):
    results: list[RerankResult]
    model: str
    latency_ms: float


Scorer = Callable[[str, list[str]], list[float]]


def create_app(load: Callable[[], Scorer], model_dir: str, model_name: str,
               max_documents: int | None = None) -> FastAPI:
    @asynccontextmanager
    async def lifespan(app: FastAPI):
        start = time.perf_counter()
        app.state.score = load()
        logging.getLogger("uvicorn.error").info("Loaded %s in %.1fs", model_name, time.perf_counter() - start)
        try:
            yield
        finally:
            del app.state.score

    app = FastAPI(title="Levara Rerank", lifespan=lifespan)

    @app.get("/health")
    def health():
        return {"ok": hasattr(app.state, "score"), "model_dir": model_dir}

    @app.post("/rerank", response_model=RerankResponse)
    def rerank(req: RerankRequest):
        if not hasattr(app.state, "score"):
            raise HTTPException(503, "model not loaded")
        if max_documents is not None and len(req.documents) > max_documents:
            raise HTTPException(422, f"at most {max_documents} documents per request")
        if not req.documents:
            return RerankResponse(results=[], model=model_name, latency_ms=0.0)

        start = time.perf_counter()
        scores = app.state.score(req.query, req.documents)
        ranked = sorted(enumerate(scores), key=lambda item: -item[1])
        results = [RerankResult(index=i, relevance_score=s) for i, s in ranked[:req.top_n]]
        return RerankResponse(results=results, model=model_name, latency_ms=(time.perf_counter() - start) * 1000)

    return app


MODEL_DIR = os.environ.get("RERANK_MODEL_DIR", "/models/mmini-L12-int8")


def load_optimum() -> Scorer:
    from optimum.onnxruntime import ORTModelForSequenceClassification
    from transformers import AutoTokenizer

    tokenizer = AutoTokenizer.from_pretrained(MODEL_DIR)
    model = ORTModelForSequenceClassification.from_pretrained(
        MODEL_DIR, file_name=os.environ.get("RERANK_MODEL_FILE", "model_quantized.onnx"),
        provider="CPUExecutionProvider",
    )
    batch_size = int(os.environ.get("RERANK_BATCH_SIZE", "16"))
    max_length = int(os.environ.get("RERANK_MAX_DOC_LEN", "384"))

    def score(query: str, documents: list[str]) -> list[float]:
        scores = []
        for i in range(0, len(documents), batch_size):
            batch = documents[i : i + batch_size]
            inputs = tokenizer([query] * len(batch), batch, padding=True, truncation=True,
                               max_length=max_length, return_tensors="np")
            logits = model(**inputs).logits
            scores.extend((logits.reshape(-1) if logits.shape[-1] == 1 else logits[:, -1]).tolist())
        return scores

    return score


app = create_app(load_optimum, MODEL_DIR, MODEL_DIR)
