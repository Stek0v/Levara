"""Materialize both variants of the 96 paired dialogue cases using pinned local backgrounds.

python -m benchmark.dialogue_pairs --cache /tmp/levara-public-cache --output /tmp/new-pairs
Optionally pass --tokenizer /path/to/tokenizer.json to count the exact serialized input
with that local tokenizer (no chat template). Backgrounds retain source order and text; dates
use the synthetic timeline. LoCoMo speakers are assigned to user/assistant roles.
visible.jsonl is the reader input;
gold.jsonl and manifest.json are evaluation-only.
"""

import argparse
from collections import Counter, defaultdict
from datetime import date, timedelta
import hashlib
import json
from pathlib import Path
import random
import shutil

from .memory_retrieval_public import SOURCES, cached_source, digest_file, json_items

HERE = Path(__file__).parent
FIXTURES = [HERE / "dialogue_pairs_first.json", HERE / "dialogue_pairs_second.json"]


def encoded(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


def alias(*parts):
    return hashlib.sha256(encoded(parts).encode()).hexdigest()[:20]


def load_pairs():
    rows = [p for path in FIXTURES for p in json.loads(path.read_text())]
    ids = {f"f{f:02}p{i:02}" for f in range(1, 13) for i in range(1, 9)}
    if len(rows) != len(ids) or {p["id"] for p in rows} != ids or len({p["world"] for p in rows}) != len(ids):
        raise ValueError("expected 96 distinct pairs and worlds")
    for p in rows:
        n = int(p["id"][-2:])
        if (
            (p["id"][:3] != f"f{p['family']:02}")
            or p["split"] != ("dev" if n <= 4 else "holdout")
            or p["profile"] != ("short" if n in (1, 2, 5, 6) else "long")
        ):
            raise ValueError(f"inconsistent family or split for {p['id']}")
    return rows


def session_count(pair):
    if pair["profile"] == "short":
        return 4
    return 24 if int(pair["id"][-2:]) in (3, 7) else 48


def backgrounds(pairs, cache):
    """Keep whole long background sessions in their original order and avoid split leakage."""
    paths = {}
    for dataset in SOURCES:
        if not (cache / (dataset + ".json")).is_file():
            raise ValueError("missing local public cache; run memory_retrieval_public.py prepare first")
        paths[dataset] = cached_source(cache, dataset)
    locomo = sorted(json_items(paths["locomo"]), key=lambda doc: doc["sample_id"])
    result = {}
    used = {"dev": set(), "holdout": set()}

    def choose(pair, dataset, history_id, options):
        size, split = session_count(pair), pair["split"]
        other = "holdout" if split == "dev" else "dev"
        eligible = []
        for ref, turns in options:
            if size == 4:
                turns = turns[:2]
            # A budgeted prefix can collide even when the full source messages differ.
            fingerprints = {
                alias("text", " ".join(text.split()).casefold())
                for _, turn in turns
                for text in {turn, turn[: pair.get("visible_chars")]}
            }
            if turns and fingerprints.isdisjoint(used[other]):
                eligible.append((ref, turns, fingerprints))
        if len(eligible) < size:
            return False
        rng = random.Random(alias("session-sample", pair["id"], history_id))
        selected = [eligible[j] for j in sorted(rng.sample(range(len(eligible)), size))]
        for _, _, hashes in selected:
            used[split].update(hashes)
        result[pair["id"]] = (dataset, history_id, [(ref, turns) for ref, turns, _ in selected])
        return True

    for pair in pairs:
        if session_count(pair) == 48:
            continue
        # A LoCoMo conversation can occur in only one split. Each pair samples just one dialogue.
        docs = locomo[(0 if pair["split"] == "dev" else 1) :: 2]
        docs = sorted(docs, key=lambda doc: alias(pair["id"], doc["sample_id"]))
        for doc in docs:
            c = doc["conversation"]
            options = []
            for i in range(1, len(c) + 1):
                key = f"session_{i}"
                if key in c:
                    turns = [
                        (
                            "user" if t["speaker"] == c["speaker_a"] else "assistant",
                            t["speaker"]
                            + ": "
                            + t["text"]
                            + ("\n" + t["blip_caption"] if t.get("blip_caption") else ""),
                        )
                        for t in c[key]
                    ]
                    options.append((key, turns))
            if choose(pair, "locomo", doc["sample_id"], options):
                break
        else:
            raise ValueError(f"insufficient split-disjoint LoCoMo history for {pair['id']}")

    waiting = {
        split: [p for p in pairs if session_count(p) == 48 and p["split"] == split] for split in ("dev", "holdout")
    }
    for doc in json_items(paths["longmemeval"]):
        history_id = doc["question_id"]
        # Use separate histories; keep only filler sessions with no answer annotations.
        if history_id.endswith("_abs"):
            continue
        split = "dev" if int(alias("history-split", history_id), 16) % 2 == 0 else "holdout"
        if not waiting[split]:
            continue
        options = [
            (sid, [(t["role"], t["content"]) for t in turns])
            for sid, turns in zip(doc["haystack_session_ids"], doc["haystack_sessions"], strict=True)
            if turns and all("has_answer" not in t for t in turns)
        ]
        if choose(waiting[split][0], "longmemeval", history_id, options):
            waiting[split].pop(0)
        if not any(waiting.values()):
            break
    if any(waiting.values()):
        raise ValueError("insufficient complete split-disjoint LongMemEval histories")
    return result


def variants(pair):
    base = pair["messages"]
    changed = [m.copy() for m in base]
    target, field, value = (pair["edit"][k] for k in ("target", "field", "value"))
    date_b = pair["question_date"]
    if target == "$question_date" and field == "question_date":
        date_b = value
    else:
        found = [m for m in changed if m["id"] == target]
        if len(found) != 1 or field not in ("text", "date", "role", "scope"):
            raise ValueError("invalid edit target or field")
        if value is None and field == "text":
            changed.remove(found[0])
        else:
            found[0][field] = value
    return [(pair["question_date"], base), (date_b, changed)]


def schedule(arms, size):
    """Choose shared background dates feasible under both variants' temporal constraints."""
    anchors = defaultdict(set)
    for cutoff, messages in arms:
        for m in messages:
            slot = (m["session"] + 1) // 2 if size == 24 else m["session"]
            when = date.fromisoformat(m["date"])
            if not 1 <= slot <= size or when > date.fromisoformat(cutoff):
                raise ValueError("dated evidence outside history")
            anchors[slot].add(when)
    deadline = min(date.fromisoformat(when) for when, _ in arms)
    first = min(anchors)
    # Virtual boundary for sessions before the first core message and after the last.
    anchors[0] = {min(anchors[first]) - timedelta(days=first)}
    anchors[size + 1] = {deadline}
    days = {}
    for slot in range(1, size + 1):
        if slot in anchors:
            # A moving-date core session cannot contain fixed background on two different dates.
            days[slot] = next(iter(anchors[slot])).isoformat() if len(anchors[slot]) == 1 else None
            continue
        left = max(s for s in anchors if s < slot)
        right = min(s for s in anchors if s > slot)
        lower, upper = max(anchors[left]), min(anchors[right])
        if lower > upper:
            raise ValueError("no shared chronological order for the pair")
        days[slot] = (lower + timedelta(days=(upper - lower).days * (slot - left) // (right - left))).isoformat()
    return days


def render(pair, background):
    pid, size = pair["id"], session_count(pair)
    dataset, source_id, history = background
    if len(history) != size:
        raise ValueError("incorrect background session count")
    arms = variants(pair)
    dates = schedule(arms, size)
    cap = pair.get("visible_chars")
    for arm, (cutoff, core) in zip(("a", "b"), arms, strict=True):
        messages = []
        source_sessions = {}
        visible_ids = set()
        for slot, (source_slot, turns) in enumerate(history, 1):
            session = alias(pid, "session", slot)
            core_here = [
                m
                for m in core
                if ((m["session"] + 1) // 2 if size == 24 else m["session"]) == slot
                and m.get("scope", "local") == "local"
            ]
            material = [(m["id"], m["role"], m["text"], m["date"]) for m in core_here]
            if dates[slot] is not None:
                # A/B get the same filler, IDs and insertion point even if a core record was removed.
                filler = [(f"bg-{slot}-{i}", role, text, dates[slot]) for i, (role, text) in enumerate(turns)]
                cut = int(alias(pid, slot, "position"), 16) % (len(filler) + 1)
                material = filler[:cut] + material + filler[cut:]
                source_sessions[session] = source_slot
            for mid, role, text, when in material:
                key = alias(pid, "record", mid)
                visible_ids.add(key)
                messages.append(dict(key=key, session=session, date=when, role=role, text=text[:cap]))
        stamps = [m["date"] for m in messages]
        if stamps != sorted(stamps) or max(stamps) > cutoff or len({m["session"] for m in messages}) != size:
            raise ValueError(f"chronology or session count failed on {pid}/{arm}")
        gold = pair[arm]
        evidence = [alias(pid, "record", mid) for mid in gold["evidence"]]
        if not set(evidence) <= visible_ids or len(visible_ids) != len(messages):
            raise ValueError(f"invalid visible evidence or duplicate alias on {pid}/{arm}")
        case = alias("case", pid, arm)
        visible = dict(id=case, question=pair["question"], question_date=cutoff, messages=messages)
        label = dict(
            id=case,
            pair=pid,
            variant=arm,
            family=pair["family"],
            split=pair["split"],
            world=pair["world"],
            profile=pair["profile"],
            status=gold["status"],
            answers=gold["answers"],
            evidence=evidence,
            visible_chars=cap,
            background_dataset=dataset,
            background_history=source_id,
            background_sessions=source_sessions,
        )
        yield visible, label


def export(cache, output, tokenizer_path=None):
    if output.exists():
        raise ValueError("output directory must be new")
    tokenizer = None
    if tokenizer_path:
        from tokenizers import Tokenizer

        tokenizer = Tokenizer.from_file(str(tokenizer_path))
    pairs = load_pairs()
    background = backgrounds(pairs, cache)
    output.mkdir(parents=True)
    try:
        counts = Counter()
        lengths = defaultdict(list)
        with (
            (output / "visible.jsonl").open("x", encoding="utf-8") as inputs,
            (output / "gold.jsonl").open("x", encoding="utf-8") as labels,
        ):
            for pair in pairs:
                for visible, label in render(pair, background[pair["id"]]):
                    line = encoded(visible)
                    inputs.write(line + "\n")
                    labels.write(encoded(label) + "\n")
                    counts[label["status"]] += 1
                    profile = str(session_count(pair))
                    lengths[profile + "_visible_chars"].append(len(line))
                    if tokenizer:
                        lengths[profile + "_visible_tokens"].append(
                            len(tokenizer.encode(line, add_special_tokens=False).ids)
                        )
        manifest = dict(
            questions=sum(counts.values()),
            status=counts,
            pairs_by_split=dict(Counter(p["split"] for p in pairs)),
            pairs=len(pairs),
            questions_by_sessions={n: 2 * v for n, v in Counter(session_count(p) for p in pairs).items()},
            fixture_sha256={p.name: digest_file(p) for p in FIXTURES},
            source_sha256={k: v[1] for k, v in SOURCES.items()},
            renderer_sha256=digest_file(Path(__file__)),
            tokenizer_sha256=digest_file(tokenizer_path) if tokenizer_path else None,
            visible_length_range={k: [min(v), max(v)] for k, v in lengths.items()},
            files={f.name: dict(sha256=digest_file(f), bytes=f.stat().st_size) for f in output.iterdir()},
        )
        (output / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
        return manifest
    except BaseException:
        shutil.rmtree(output)
        raise


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cache", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--tokenizer", type=Path, help="Local tokenizer.json for input-token counts")
    args = parser.parse_args()
    print(json.dumps(export(args.cache, args.output, args.tokenizer), indent=2))
