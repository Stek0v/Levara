"""
Extended memory eval scenarios (categories 9–12) as pytest integration tests.

Run against a live Levara instance:
  pytest tests/test_memory_eval_extended.py -m integration -v --mcp-url http://localhost:8081
"""
from __future__ import annotations

import json
import os
import uuid

import pytest

from conftest_mcp import MCPTestClient


pytestmark = [pytest.mark.integration]


async def _save(client: MCPTestClient, coll: str, key: str, value: str, **extra) -> None:
    args = {
        "key": key,
        "value": value,
        "collection": coll,
        "room": extra.get("room", "test"),
        "hall": extra.get("hall", "fact"),
    }
    args.update({k: v for k, v in extra.items() if k not in ("room", "hall")})
    r = await client.call_tool("save_memory", args)
    assert not r.get("isError"), r


def _rows(result: dict) -> list[dict]:
    sc = result.get("structuredContent") or {}
    if sc.get("results"):
        return sc["results"]
    text = (result.get("content") or [{}])[0].get("text", "")
    try:
        data = json.loads(text)
        return data.get("results", data if isinstance(data, list) else [])
    except json.JSONDecodeError:
        return []


@pytest.mark.asyncio
async def test_cross_session_recall_after_reconnect(fresh_mcp: MCPTestClient):
    """Cat 9: same JWT user survives MCP session teardown."""
    coll = f"pytest_xs_{uuid.uuid4().hex[:8]}"
    email = os.environ.get("LEVARA_TEST_EMAIL", "memeval_xs@bench.local")
    password = os.environ.get("LEVARA_TEST_PASSWORD", "MemEval_Bench_Local_2026")
    await fresh_mcp.login_or_register(email, password)

    await _save(
        fresh_mcp,
        coll,
        "cross_session_fact",
        "Session boundary test: warehouse location is Building C aisle 12",
    )
    await fresh_mcp.close()
    await fresh_mcp.login_or_register(email, password)
    await fresh_mcp.connect()

    r = await fresh_mcp.call_tool(
        "recall_memory", {"query": "Building C aisle", "collection": coll}
    )
    rows = _rows(r)
    assert any(row.get("key") == "cross_session_fact" for row in rows), rows


@pytest.mark.asyncio
async def test_owner_isolation_between_jwt_users(fresh_mcp: MCPTestClient):
    """Cat 10: user B must not see user A's owner-scoped memory."""
    coll = f"pytest_owner_{uuid.uuid4().hex[:8]}"
    email_a = os.environ.get("LEVARA_TEST_EMAIL", "memeval@bench.local")
    pwd_a = os.environ.get("LEVARA_TEST_PASSWORD", "MemEval_Bench_Local_2026")
    await fresh_mcp.login_or_register(email_a, pwd_a)
    await _save(
        fresh_mcp,
        coll,
        "owner_classified",
        "Project Phoenix clearance level 5 — user-specific secret",
        room="classified",
    )

    other = MCPTestClient(fresh_mcp.base_url)
    email_b = os.environ.get("LEVARA_TEST_EMAIL_B", "memeval_b@bench.local")
    pwd_b = os.environ.get("LEVARA_TEST_PASSWORD_B", "MemEval_Bench_Local_B_2026")
    await other.login_or_register(email_b, pwd_b)
    await other.connect()
    try:
        r = await other.call_tool(
            "recall_memory", {"query": "Phoenix clearance", "collection": coll}
        )
        text = json.dumps(_rows(r))
        assert "Phoenix" not in text and "clearance level 5" not in text
    finally:
        await other.close()


@pytest.mark.asyncio
async def test_wake_up_respects_token_budget(mcp_url):
    """After reconnect only the caller's highest-priority complete pin fits."""
    coll = f"pytest_ctx_{uuid.uuid4().hex[:8]}"
    owner, other = MCPTestClient(mcp_url), MCPTestClient(mcp_url)
    try:
        token = await owner.login_or_register()
        await owner.connect()
        await other.login_or_register(os.environ.get("LEVARA_TEST_EMAIL_B", "memeval_b@bench.local"),
                                      os.environ.get("LEVARA_TEST_PASSWORD_B", "MemEval_Bench_Local_B_2026"))
        await other.connect()
        for n in range(6):
            await _save(owner, coll, f"pin_{n}", "x" * 122, pin=True, pin_priority=5+n)
        await _save(other, coll, "private_to_b", "private", pin=True, pin_priority=10)
        await owner.close()
        owner = MCPTestClient(mcp_url, auth_token=token)
        await owner.connect()
        for client, budget, expected in (
            (owner, 120, ["pin_5"]), (owner, 48, []), (other, 120, ["private_to_b"]),
        ):
            r = await client.call_tool("wake_up", {"max_tokens": budget, "collection": coll})
            assert not r.get("isError"), r
            body = r["content"][0]["text"].encode()
            bundle = json.loads(body)
            assert bundle["tokens_used"] == len(body) // 4
            assert len(body) <= 4 * budget
            assert [p["key"] for p in bundle["pinned"]] == expected
            if client is owner and expected:
                assert bundle["pinned"][0]["value"] == "x" * 122
    finally:
        await owner.close()
        await other.close()


@pytest.mark.asyncio
async def test_scale_recall_smoke(fresh_mcp: MCPTestClient):
    """Cat 12: recall still hits after N sequential saves."""
    coll = f"pytest_scale_{uuid.uuid4().hex[:8]}"
    prefix = f"scale_{uuid.uuid4().hex[:6]}"
    n = 20
    for i in range(n):
        await _save(
            fresh_mcp,
            coll,
            f"{prefix}_{i}",
            f"Scale bench memory item {i} unique token {prefix}",
        )
    mid = n // 2
    r = await fresh_mcp.call_tool(
        "recall_memory", {"query": f"{prefix}_{mid}", "collection": coll}
    )
    rows = _rows(r)
    assert any(row.get("key") == f"{prefix}_{mid}" for row in rows), rows
