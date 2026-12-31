"""One isolated seeded decision update with optional or required active recall."""

import time

if __package__:
    from . import policy_live as live
else:
    import policy_live as live


def required_write(rt, event, prompt):
    rows = rt.recall(event["scope"], event["text"])
    if any(row["scope"] != event["scope"] for row in rows):
        raise RuntimeError("foreign memory returned on writer recall")
    if any(not row["active"] for row in rows):
        raise RuntimeError("active writer recall returned retired memory")
    visible = {r["memory_id"] for r in rows}
    messages = [
        {"role": "system", "content": live.WRITER + "\n" + prompt},
        live.message("user", {"observation": event["text"]}),
        live.message(
            "user", {"recall_results": [{"memory_id": r["memory_id"], "text": r["text"]} for r in rows]}
        ),
    ]
    choice = rt.chat(messages, live.action_schema(visible, consulted=True))
    rt.trace.append({"writer_decision": choice, "source": event["source"]})
    if choice.get("action") != "skip":
        rt.write(choice, event, visible)


def audit_bank(rt, scope, sessions, history):
    # The event and the original assertion can match different records.
    rows = {}
    for session in sessions:
        for record in rt.recall(scope, session["text"], history):
            if record["scope"] != scope:
                raise RuntimeError("foreign memory returned on state audit")
            ident = record["memory_id"]
            if ident in rows and record != rows[ident]:
                raise RuntimeError("inconsistent record during state audit")
            rows[ident] = record
    return list(rows.values())


def run_arm(config, case, prompt, condition, run_id):
    if condition not in ("required", "optional"):
        raise ValueError("unrecognized lookup condition")
    original, event = case["sessions"]
    scope = case["scope"]
    if {original["scope"], event["scope"]} != {scope} or original["source"] == event["source"]:
        raise ValueError("expected two distinct observations in the same scope")
    if not config.get("model_digest"):
        raise ValueError("preflight model digest required")
    rt = live.Runtime(config)
    result = {
        "condition": condition,
        "run_id": run_id,
        "trace": rt.trace,
        "collections": rt.collections,
        "seed_id": None,
        "update_id": None,
        "action": None,
        "target_id": None,
        "questions": [],
        "audit": {},
        "writer": {},
    }
    try:
        try:
            rt.connect()
            if config["model_digest"] != rt.model_digest:
                raise RuntimeError("model digest changed after preflight")
            rt.write({"action": "save_memory", "key": "decision"}, original, set())
            seed_id = result["seed_id"] = rt.trace[-1]["write_id"]
            before = rt.recall(scope, original["text"])
            if (
                len(before) != 1
                or before[0]["memory_id"] != seed_id
                or before[0]["active"] is not True
                or before[0]["source"] != original["source"]
            ):
                raise RuntimeError("initial recall could not verify the single scoped active seed")
            trace_start = len(rt.trace)
            start, tokens, calls = time.monotonic(), rt.tokens, rt.calls
            try:
                if condition == "required":
                    required_write(rt, event, prompt)
                else:
                    live.write_session(rt, event, prompt)
            finally:
                entries = rt.trace[trace_start:]
                choices = [e["writer_decision"] for e in entries if "writer_decision" in e]
                lookups = [e for e in entries if e.get("tool") == "recall_memory"]
                writes = [e for e in entries if "write_id" in e]
                result["writer"] = {
                    "tokens": rt.tokens - tokens,
                    "tool_calls": rt.calls - calls,
                    "elapsed_s": time.monotonic() - start,
                    "forced_lookups": len(lookups) if condition == "required" else 0,
                    "model_lookups": len(lookups) if condition == "optional" else 0,
                    "saw_seed": any(seed_id in e.get("returned_ids", []) for e in lookups),
                    "trace_start": trace_start,
                    "trace_end": len(rt.trace),
                }
                if choices:
                    result["action"] = choices[-1].get("action")
                    result["target_id"] = choices[-1].get("memory_id")
                if writes:
                    result["update_id"] = writes[-1]["write_id"]
            for question in case["questions"]:
                result["questions"].append(live.read_question(rt, question, scope))
            for view in ("current", "history"):
                result["audit"][view] = audit_bank(rt, scope, (original, event), view == "history")
        finally:
            rt.close()
    except Exception as exc:
        exc.partial = result
        raise
    finally:
        result.update(
            model_digest=getattr(rt, "model_digest", None),
            tokens=rt.tokens,
            tool_calls=rt.calls,
            elapsed_s=time.monotonic() - rt.start,
            unknown_token_usage=rt.unknown_usage_calls > 0,
            model_calls_without_full_usage=rt.unknown_usage_calls,
        )
    return result
