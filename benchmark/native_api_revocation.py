"""Check live HTTP RAG visibility before and after revoking a disposable dataset share.

python -m benchmark.native_api_revocation --url http://127.0.0.1:18640 --output revocation.json
"""
import argparse
import json
from pathlib import Path
import secrets
import time

from .native_api_quality import api
from .factual_quality import validate_url
from .policy_live import origin, request


def ordinary_user(url):
    reg = api(url, "/api/v1/auth/register", {"email": secrets.token_hex(12) + "@example.invalid",
                                             "password": secrets.token_urlsafe(32)})
    me = api(url, "/api/v1/auth/me", token=reg["access_token"])
    if me.get("is_superuser") is not False or me["id"] != reg["id"]:
        raise ValueError("revocation check requires an ordinary authenticated user")
    return me["id"], reg["access_token"]


def check(url):
    url = validate_url(url)
    owner, writer = ordinary_user(url)
    viewer, reader = ordinary_user(url)
    if owner == viewer:
        raise ValueError("expected distinct authenticated accounts")
    collection = "revocation-" + secrets.token_hex(6)
    marker = "Quartz-" + secrets.token_hex(8)
    text = f"The field conservator recorded the seal reference as {marker} on the Fenwick herbarium cabinet. The ledger was filed after the afternoon inspection."
    dataset = api(url, "/api/v1/datasets", {"name": collection}, writer)
    if dataset["owner_id"] != owner:
        raise ValueError("unexpected dataset owner")
    dsid = dataset["id"]
    job = api(url, "/api/v1/cognify", {"datasets": [dsid], "texts": [text], "collection": collection,
                                       "skip_graph": True}, writer)
    deadline = time.monotonic() + 240
    while True:
        state = api(url, f"/api/v1/cognify/{job['pipeline_run_id']}/status", token=writer)
        if state["status"] == "COMPLETED" and state["chunks_created"] == 1:
            break
        if state["status"] != "RUNNING" or time.monotonic() >= deadline:
            raise RuntimeError("revocation fixture indexing failed")
        time.sleep(.25)
    path = f"/api/v1/datasets/{dsid}/shares"
    grant = api(url, path, {"user_id": viewer, "role": "viewer"}, writer)
    if (grant["dataset_id"], grant["user_id"], grant["role"]) != (dsid, viewer, "viewer"):
        raise ValueError("share response did not identify the intended grant")
    query = {"query_text": "What seal reference was recorded on the Fenwick herbarium cabinet?",
             "collection": collection, "query_type": "RAG_COMPLETION", "strict_grounded": True, "top_k": 5}

    def search(token):
        return api(url, "/api/v1/search/text", query, token)

    def witness(body):
        chunks = body.get("chunks") or []
        if len(chunks) != 1:
            raise ValueError(f"expected one visible registered chunk, got {len(chunks)}")
        chunk = chunks[0]
        meta = chunk["metadata"]
        if (meta.get("text") != text or meta.get("dataset_id") != dsid or not meta.get("document_id")
                or not chunk.get("id") or body.get("evidence_ids") != [chunk["id"]]):
            raise ValueError("missing exact authorized source in the HTTP RAG context")
        return {"chunk_id": chunk["id"], "document_id": meta["document_id"]}

    before = witness(search(reader))
    revoked, _ = request(origin(url), "DELETE", path + "/" + grant["id"], None,
                         {"Authorization": "Bearer " + writer}, time.monotonic() + 15)
    if revoked.get("deleted") is not True:
        raise ValueError("share removal was not confirmed")
    after = search(reader)
    serialized = json.dumps(after)
    if (after["chunks"] or after["evidence_ids"] or after.get("abstained") is not True
            or after.get("abstain_reason") not in {"strict_grounded_no_evidence", "no_usable_evidence", "low_confidence"}
            or any(value in serialized for value in [marker, before["document_id"], before["chunk_id"]])):
        raise ValueError("revoked viewer received source material or an unexpected result")
    retained = witness(search(writer))
    if retained != before:
        raise ValueError("owner lost access to the original document or chunk")
    return {"dataset_id": dsid, "viewer_before": before, "viewer_after": {"chunks": 0, "evidence_ids": [],
            "abstained": True, "reason": after["abstain_reason"]}, "owner_after": retained}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    receipt = check(args.url)
    with args.output.open("x") as f:
        json.dump(receipt, f, indent=2)
        f.write("\n")
