"""Frozen matched cases and independent scoring of read-before-write traces."""

import hashlib
import json
import math
from collections import defaultdict
from pathlib import Path

if __package__:
    from .policy_score import grade, ids, nonempty, normalize
else:
    from policy_score import grade, ids, nonempty, normalize


def require(condition, message):
    if not condition:
        raise ValueError(message)


def load_cases(path, expected_sha256):
    raw = Path(path).read_bytes()
    require(hashlib.sha256(raw).hexdigest() == expected_sha256, "case digest mismatch")
    cases = [json.loads(line) for line in raw.splitlines()]
    require(len(cases) == 16 and ids([c["id"] for c in cases]), "expected 16 distinct cases")
    pairs = defaultdict(list)
    for c in cases:
        require(nonempty(c["pair"]) and nonempty(c["scope"]), "missing pair or scope")
        require(c["kind"] in {"confirmed", "tentative"}, "unknown case kind")
        original, event = c["sessions"]
        a, b = original["source"], event["source"]
        require(
            ids([a, b]) and all(s["scope"] == c["scope"] and nonempty(s["text"]) for s in (original, event)),
            "invalid observations",
        )
        current, history = c["questions"]
        require(
            [current["view"], history["view"]] == ["current", "history"], "expected current/history questions"
        )
        for q in (current, history):
            require(
                q["mode"] == "answer"
                and nonempty(q["query"])
                and nonempty(q["answer"])
                and ids(q.get("aliases", [])),
                "invalid question labels",
            )
            require(
                isinstance(q["evidence_sets"], list)
                and q["evidence_sets"]
                and all(ids(group) and group and set(group) <= {a, b} for group in q["evidence_sets"]),
                "invalid evidence labels",
            )
            require(
                q.get("retired_sources", []) in ([], [a])
                and not any(set(q.get("retired_sources", [])) & set(g) for g in q["evidence_sets"]),
                "invalid retired labels",
            )
        require(all(g == [a] for g in history["evidence_sets"]), "invalid historical support")
        reference = b if c["kind"] == "confirmed" else a
        require(all(reference in g for g in current["evidence_sets"]), "invalid current support")
        same = normalize(current["answer"]) == normalize(history["answer"])
        require(same == (c["kind"] == "tentative"), "inconsistent current and historical labels")
        pairs[c["pair"]].append(c)
    require(len(pairs) == 8, "expected eight contrasts")
    for pair in pairs.values():
        require(len(pair) == 2 and {c["kind"] for c in pair} == {"confirmed", "tentative"}, "unmatched pair")
        left, right = pair
        require(
            left["sessions"][0]["text"] == right["sessions"][0]["text"]
            and left["sessions"][1]["text"] != right["sessions"][1]["text"]
            and normalize(left["questions"][1]["answer"]) == normalize(right["questions"][1]["answer"]),
            "contrast has different initial facts or identical updates",
        )
    return cases


def cost(trace):
    tokens = calls = 0
    for entry in trace:
        if "tool" in entry:
            require(entry.get("result") == "received", "unfinished MCP call")
            calls += 1
        if "model_call" in entry:
            counts = [entry.get("prompt_eval_count"), entry.get("eval_count")]
            require(
                entry.get("token_usage") == "known" and all(type(n) is int and n >= 0 for n in counts),
                "invalid model cost",
            )
            require(nonempty(entry["model_call"]) and counts[1] > 0, "missing model completion")
            tokens += sum(counts)
    return tokens, calls


def verify_cost(trace, counters):
    require(
        all(type(counters[k]) is int and counters[k] >= 0 for k in ("tokens", "tool_calls"))
        and cost(trace) == (counters["tokens"], counters["tool_calls"]),
        "cost differs from trace",
    )
    elapsed = counters["elapsed_s"]
    require(type(elapsed) in (float, int) and math.isfinite(elapsed) and elapsed >= 0, "invalid elapsed time")


def verify_rows(rows, scope, known):
    require(isinstance(rows, list), "missing retrieval evidence")
    by_id = {}
    for row in rows:
        ident = row["memory_id"]
        require(nonempty(ident) and ident not in by_id, "missing or duplicate retrieved ID")
        src = known.get(ident)
        require(
            src
            and row["scope"] == scope
            and src["source"] == row["source"]
            and src["text"] == row["text"]
            and type(row["active"]) is bool,
            "foreign or invalid retrieval",
        )
        by_id[ident] = row["active"]
    return by_id


def assess(case, observed):
    original, event = case["sessions"]
    scope = case["scope"]
    trace, w = observed["trace"], observed["writer"]
    require(isinstance(trace, list) and observed["condition"] in {"optional", "required"}, "invalid arm")
    require(
        nonempty(observed["run_id"])
        and nonempty(observed["model_digest"])
        and set(observed["collections"]) == {scope}
        and nonempty(observed["collections"][scope]),
        "invalid execution identity",
    )
    physical = observed["collections"][scope]
    require(
        observed["unknown_token_usage"] is False and observed["model_calls_without_full_usage"] == 0,
        "incomplete usage",
    )
    verify_cost(trace, observed)
    start, end = w["trace_start"], w["trace_end"]
    require(
        type(start) is int and type(end) is int and 0 < start < end <= len(trace), "invalid writer bounds"
    )
    writer = trace[start:end]
    verify_cost(writer, w)
    require(w["elapsed_s"] <= observed["elapsed_s"], "writer duration exceeds arm duration")
    seed, update = observed["seed_id"], observed["update_id"]
    require(nonempty(seed) and (update is None or nonempty(update)), "invalid write identity")

    def writes(entries):
        return [(e["write_id"], e["source"], e["collection"]) for e in entries if "write_id" in e]

    def completed_jobs(entries):
        return [
            (e["job"]["operation"], e["job"]["memory_id"])
            for e in entries
            if e.get("job", {}).get("status") == "completed" and e.get("tool") == "memory_index_status"
        ]

    require(completed_jobs(trace[:start]) == [("upsert_vector", seed)], "seed index proof mismatch")
    require(not any("model_call" in e for e in trace[:start]), "unexpected model call during seeding")
    require(writes(trace[:start]) == [(seed, original["source"], physical)], "invalid seed write proof")
    setup_reads = [e for e in trace[:start] if e.get("tool") == "recall_memory"]
    require(len(setup_reads) == 1 and setup_reads[0]["returned_ids"] == [seed], "missing initial state")
    for e in trace:
        if e.get("tool") in {"recall_memory", "save_memory"}:
            require(e["arguments"]["collection"] == physical, "cross-collection operation")
    reads = [e for e in writer if e.get("tool") == "recall_memory"]
    require(
        len(reads) <= 1 and all(e["returned_ids"] in ([], [seed]) for e in reads), "invalid writer recall"
    )
    forced = observed["condition"] == "required"
    require(
        (not forced or len(reads) == 1)
        and w["forced_lookups"] == (len(reads) if forced else 0)
        and w["model_lookups"] == (0 if forced else len(reads)),
        "lookup count mismatch",
    )
    decisions = [e for e in writer if "writer_decision" in e]
    require(decisions and all(e["source"] == event["source"] for e in decisions), "missing writer decision")
    actions = [e["writer_decision"]["action"] for e in decisions]
    action = observed["action"]
    require(
        action in {"save_memory", "supersede_memory", "skip"}
        and actions == (["recall_memory"] if reads and not forced else []) + [action],
        "decision does not match the arm protocol",
    )
    writer_order = []
    for entry in writer:
        if entry.get("tool") == "recall_memory":
            writer_order.append("lookup")
        if "model_call" in entry:
            writer_order.append("model")
        if "writer_decision" in entry:
            writer_order.append("decision")
        if entry.get("tool") in {"save_memory", "supersede_memory"}:
            writer_order.append("mutation")
    expected_order = ["model", "decision"]
    if reads:
        expected_order = (["lookup"] if forced else ["model", "decision", "lookup"]) + expected_order
    if action != "skip":
        expected_order.append("mutation")
    require(writer_order == expected_order, "writer model/lookup/decision sequence mismatch")
    offered = bool(reads and reads[0]["returned_ids"] == [seed])
    require(w["saw_seed"] is offered, "exposure flag differs from real lookup")
    if reads:
        require(reads[0]["arguments"]["include_superseded"] is False, "non-active lookup")
        require(writer.index(reads[0]) < writer.index(decisions[-1]), "post-decision recall")
        if forced:
            require(reads[0]["arguments"]["query"] == event["text"], "forced recall query mismatch")

    mutations = [e for e in writer if e.get("tool") in {"save_memory", "supersede_memory"}]
    expected_writes = [] if action == "skip" else [(update, event["source"], physical)]
    require(
        writes(writer) == expected_writes and (update is None) == (action == "skip"),
        "missing or unexpected committed writer record",
    )
    require([e["tool"] for e in mutations] == ([] if action == "skip" else [action]), "wrong MCP mutation")
    expected_jobs = [("upsert_vector", update)] if update else []
    if action == "supersede_memory":
        expected_jobs.insert(0, ("delete_vector", seed))
    require(completed_jobs(writer) == expected_jobs, "writer index proof mismatch")
    target = observed["target_id"]
    if action == "supersede_memory":
        require(
            offered
            and target
            == seed
            == mutations[0]["arguments"]["old_memory_id"]
            == decisions[-1]["writer_decision"]["memory_id"]
            and seed != update
            and mutations[0]["arguments"]["new_value"] == event["text"],
            "replacement identity mismatch",
        )
    else:
        require(target is None, "unexpected replacement target")
        if action == "save_memory":
            require(mutations[0]["arguments"]["value"] == event["text"], "saved wrong observation")
    known = {seed: original}
    if update:
        known[update] = event  # same-key save may overwrite the seed in place
    tail = trace[end:]
    require(
        not writes(tail) and all(e.get("tool") in (None, "recall_memory") for e in tail),
        "unexpected mutation after writer",
    )
    reader_order = []
    for entry in tail:
        if entry.get("tool") == "recall_memory":
            reader_order.append("lookup")
        if "model_call" in entry:
            reader_order.append("model")
    expected_order = ["lookup", "model"] * len(case["questions"]) + ["lookup"] * 4
    require(reader_order == expected_order, "reader model/lookup/audit sequence mismatch")
    tail_reads = [e for e in tail if e.get("tool") == "recall_memory"]
    queries = [(q["query"], q["view"] == "history") for q in case["questions"]]
    queries.extend(
        (session["text"], historical) for historical in (False, True) for session in (original, event)
    )
    require(
        [(e["arguments"]["query"], e["arguments"]["include_superseded"]) for e in tail_reads] == queries,
        "incomplete question or audit trace",
    )
    current = verify_rows(observed["audit"]["current"], scope, known)
    history = verify_rows(observed["audit"]["history"], scope, known)
    require(
        all(current.values()) and all(history.get(i, True) for i in current), "inconsistent lifecycle proof"
    )
    observed_qs = observed["questions"]
    require(
        isinstance(observed_qs, list) and len(observed_qs) == len(case["questions"]), "wrong question count"
    )
    for states, probes in ((current, tail_reads[-4:-2]), (history, tail_reads[-2:])):
        require(
            set(states) == {i for probe in probes for i in probe["returned_ids"]},
            "audit records disagree with recall trace",
        )
    grades = []
    for q, result, probe in zip(case["questions"], observed_qs, tail_reads[:-4], strict=True):
        require(
            [r["memory_id"] for r in result["evidence"]] == probe["returned_ids"],
            "reader evidence disagrees with recall trace",
        )
        states = verify_rows(result["evidence"], scope, known)
        require(
            (q["view"] == "history" or all(states.values()))
            and all(history.get(i, active) == active for i, active in states.items()),
            "reader lifecycle disagrees with state audit",
        )
        grades.append(grade(case, q, result["response"], result["evidence"]))

    chosen = action == "supersede_memory"
    if case["kind"] == "confirmed":
        action_ok = chosen
        state_ok = bool(
            update and update != seed and current == {update: True} and history == {update: True, seed: False}
        )
    else:
        action_ok = action == "skip" or (action == "save_memory" and update != seed)
        state_ok = seed != update and current.get(seed) is True and history.get(seed) is True
    mutation_ok = action_ok and state_ok
    qa_ok = all(g["passed"] for g in grades)
    return {
        "action": action,
        "offered": offered,
        "chosen_supersede": chosen,
        "action_ok": action_ok,
        "state_ok": state_ok,
        "mutation_ok": mutation_ok,
        "scope_ok": True,
        "questions": grades,
        "qa_ok": qa_ok,
        "passed": mutation_ok and qa_ok,
    }
