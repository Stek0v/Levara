import asyncio
import json

import pytest

from benchmark import memory_retrieval_project as project, retrieval_quality


def test_frozen_corpus_and_answers():
    facts, cases, hashes = project.project_fixture(None)
    by_key = {f["key"]: f for f in facts}
    assert (len(hashes), len(by_key), len(cases)) == (20, 190, 59)
    for case in cases:
        for key in case["expected_keys"]:
            assert key.split("#")[0] == case["accepted_source"]
            assert retrieval_quality.supports(by_key[key]["value"], case["answer_all"])


def test_overlapping_windows_and_foreign_owner(tmp_path):
    case = dict(id="q", query="why", category="exact", answer_mode="answer",
                expected_keys=["k1", "k2"], accepted_source="doc", answer_all=["answer"])
    gold = {key: dict(id=key, key=key, value="answer", owner_id="alice", collection="c", hall="fact", room="r")
            for key in case["expected_keys"]}

    class Client:
        test_owner = "alice"

        async def call(self, *args, **kwargs):
            return {"results": self.results}, {}, 1

    client = Client()
    client.results = [gold["k2"]]
    asyncio.run(project.evaluate(client, "c", [case], gold, True, {}, tmp_path / "ok"))
    assert json.loads((tmp_path / "ok" / "summary.json").read_text())["macro_recall_at_5"] == 1
    client.results = [{**gold["k2"], "id": "other", "owner_id": "bob"}]
    with pytest.raises(RuntimeError, match="integrity violation"):
        asyncio.run(project.evaluate(client, "c", [case], gold, True, {}, tmp_path / "bad"))
    summary = json.loads((tmp_path / "bad" / "summary.json").read_text())
    assert summary["violations"] == 1 and summary["macro_recall_at_5"] == 0
