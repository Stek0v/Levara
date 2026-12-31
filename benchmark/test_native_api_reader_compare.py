import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from zipfile import ZipFile

from benchmark import native_api_reader_compare as runner


class ReaderComparisonTests(unittest.TestCase):
    def test_archive_replays_identical_inputs_and_native_publication(self):
        # Drive the same transport adapter used with Ollama, but use the recorded
        # upstream replies. The resulting HTTP answers and historical scores must match.
        with TemporaryDirectory() as root, ZipFile(runner.ARCHIVE) as z:
            packets, output = (Path(root) / name for name in ("packets", "run"))
            packets.mkdir()
            output.mkdir()
            runner.archive(SimpleNamespace(archive=runner.ARCHIVE, output=packets))
            model = 'different-model:4b'
            responses = {}
            for suite in runner.SUITES:
                calls = json.loads(z.read(f"{suite}/default-calls.json"))
                for (call,) in calls.values():
                    new = runner.model_request(call["request"], model)
                    self.assertEqual(new.replace('"different-model:4b"', '"qwen2.5:1.5b"'), call["request"])
                    responses[new.encode()] = call["response"]

            class FakeOllama:
                def __enter__(self):
                    return self

                def __exit__(self, *_):
                    pass

                def get(self, *_args, **_kwargs):
                    return SimpleNamespace(raise_for_status=lambda: None, json=lambda: {
                        "models": [{"name": model, "digest": "frozen-test-model"}]})

                def post(self, _url, *, data, **_kwargs):
                    return SimpleNamespace(status_code=200, text=responses[data])

            with patch.object(runner.requests, "Session", FakeOllama):
                runner.run(SimpleNamespace(packets=packets, output=output, ollama="http://127.0.0.1",
                                           model=model, workers=2))
            self.assertEqual(len(responses), 52)
            for suite in runner.SUITES:
                raw = json.loads((output / suite / "raw.json").read_bytes())
                old = json.loads(z.read(f"{suite}/default.json"))
                self.assertEqual([r["http"]["body"] for r in raw["rows"]],
                                 [r["http"]["body"] for r in old["rows"]])
                self.assertEqual([r["mcp"] for r in raw["rows"]], [r["mcp"] for r in old["rows"]])

    def test_oracle_rejects_cross_owner_uses_only_designated_source(self):
        with TemporaryDirectory() as tmp:
            base = Path(tmp)
            output, packets, dataset = (base / n for n in ("oracle", "packets", "dev"))
            for directory in (output, packets, dataset):
                directory.mkdir()
            row = {"id": "q", "http": {"body": {"chunks": [{"id": "x", "metadata": {"text": "real"}}],
                                                "evidence_ids": ["x"], "confidence": .9}}}
            request = {"model": runner.READER, "messages": [{"role": "user",
                       "content": "My production rules\n\nContext:\n[1] real\n\nQuestion: what?\n\nAnswer:"}]}
            sources = [{"key": k, "owner": owner, "day": "2030", "speaker": "Ada", "text": k}
                       for k, owner in (("public", "a"), ("private", "b"))]
            fixture = {"questions": [{"id": "q", "owner": "a", "text": "what?"}], "sources": sources}
            runner.write_json(dataset / "visible.json", fixture)
            runner.write_json(packets / "dev.json", {"requests": {"q": json.dumps(request)}, "raw": {
                "visible_sha256": runner.checksum(dataset / "visible.json"), "rows": [row]}})
            args = SimpleNamespace(dataset=dataset, packets=packets, output=output)
            for key in ("private", "public"):
                (dataset / "gold.json").write_text(json.dumps({"q": {
                    "oracle_sources": [key], "sources": [], "status": "unknown", "terms": ["SECRET_LABEL"]}}))
                if key == "private":
                    with self.assertRaises(KeyError):
                        runner.oracle(args)
                    continue
                runner.oracle(args)
                oracle = json.loads((output / "dev.json").read_bytes())
                content = json.loads(oracle["requests"]["q"])["messages"][0]["content"]
                self.assertEqual(content, "My production rules\n\nContext:\n[1] 2030 Ada: public\n\nQuestion: what?\n\nAnswer:")
                self.assertNotIn("confidence", oracle["raw"]["rows"][0]["http"]["body"])

    def test_truncated_or_swapped_context_rejected(self):
        body = {"chunks": [{"id": "1", "metadata": {"text": "one"}},
                           {"id": "2", "metadata": {"text": "two"}}], "evidence_ids": ["2", "1"]}
        data = {"messages": [{"role": "user", "content": "Read\n\nContext:\n[1] one\n[2] two\n\nQuestion: who?\n\nAnswer:"}]}
        with self.assertRaisesRegex(ValueError, "does not match"):
            runner.check_packet(json.dumps(data), body, "who?")
