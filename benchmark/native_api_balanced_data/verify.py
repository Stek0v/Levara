"""Check the frozen split, contrast design and native fixture references offline."""
import hashlib
import json
import re
from collections import Counter, defaultdict
from pathlib import Path


def verify():
    root = Path(__file__).resolve().parent
    paths = {f"{split}/{kind}.json" for split in ("dev", "heldout") for kind in ("visible", "gold")}
    entries = (line.split() for line in (root / "SHA256SUMS").read_text().splitlines())
    manifest = {path: digest for digest, path in entries}
    assert manifest.keys() == paths
    for path, digest in manifest.items():
        assert hashlib.sha256((root / path).read_bytes()).hexdigest() == digest, path

    seen = defaultdict(set)
    for split in ("dev", "heldout"):
        visible = json.loads((root / split / "visible.json").read_bytes())
        gold = json.loads((root / split / "gold.json").read_bytes())
        qs = visible["questions"]
        sources = {s["key"]: s for s in visible["sources"]}
        assert len(qs) == len(gold) == 96 and len(sources) == len(visible["sources"])
        assert set(gold) == {q["id"] for q in qs}
        assert Counter(x["status"] for x in gold.values()) == dict(answer=32, conflict=32, unknown=32)
        counts = Counter(s["owner"] for s in sources.values())
        assert len(counts) == 8 and min(counts.values()) > 5
        pairs, families = defaultdict(list), defaultdict(list)
        for q in qs:
            label = gold[q["id"]]
            expected, oracle = label["sources"], label["oracle_sources"]
            assert set(q) == {"owner", "id", "text"} and q["owner"] in counts
            assert expected == list(dict.fromkeys(expected)) and set(expected) <= set(oracle)
            assert all(sources[k]["owner"] == q["owner"] for k in oracle)
            assert len(oracle) in (3, 4) and oracle == [k for k in sources if k in oracle]
            assert len(oracle) < counts[q["owner"]]
            text = " ".join(sources[k]["text"] for k in expected)
            assert all(re.search(r"(?<!\w)" + re.escape(t) + r"(?!\w)", text, re.I) for t in label["terms"])
            assert (len(expected), len(label["terms"])) in {
                "unknown": {(0, 0)}, "answer": {(1, 1), (2, 1)}, "conflict": {(2, 2)}
            }[label["status"]]
            dialogue = {sources[k]["text"] for k in oracle}
            pairs[label["pair"]].append((q["owner"], label["status"], label["family"], dialogue))
            families[label["family"]].append(label["status"])
        assert len(families) == 16 and all(Counter(x) == dict(answer=2, unknown=2, conflict=2) for x in families.values())
        assert len(pairs) == 48
        for a, b in pairs.values():
            assert a[0] != b[0] and a[2] == b[2]
            assert len(a[3]) == len(b[3]) and len(a[3] - b[3]) in (1, 2)
        assert sum(a[1] != b[1] for a, b in pairs.values()) == 32
        for name, values in [
            ("family", families), ("pair", pairs), ("owner", counts), ("sources", sources),
            ("questions", gold), ("text", [q["text"] for q in qs]),
            ("record", {s["text"] for s in sources.values()}),
        ]:
            assert len(set(values)) == len(values) and seen[name].isdisjoint(values), name
            seen[name].update(values)
        print(f"{split}: {len(qs)} questions, 16 families, 48 pairs, {len(sources)} source records, "
              f"{len(counts)} owners ({min(counts.values())}–{max(counts.values())} records each)")


if __name__ == "__main__":
    verify()
