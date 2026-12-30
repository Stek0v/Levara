"""Render citations from one authenticated, collection-scoped recall_memory snapshot.

The host supplies the exact rows shown to the reader and the authenticated scope.
Only the reader's answer and source_keys are model output. Rows and scope must
never come from the model. Citations describe the snapshot at retrieval time.
"""


def citation_snapshot(rows, *, owner_id, collection, room=None, hall=None):
    if not isinstance(owner_id, str) or not isinstance(collection, str) or not collection:
        raise ValueError("a caller identity and an explicit recall collection are required")
    if not isinstance(rows, list):
        raise ValueError("missing recall results")
    sources = []
    ids = set()
    for row in rows:
        if not isinstance(row, dict):
            raise ValueError("invalid recall row")
        key, ident, value = (row.get(field) for field in ("key", "id", "value"))
        if not all(isinstance(s, str) and s for s in (ident, key)) or not isinstance(value, str) or ident in ids:
            raise ValueError("invalid or duplicate memory identity")
        # MCP may omit collection on rows: the authenticated request bounds the list.
        if (row.get("owner_id") not in (owner_id, "")
                or any(row.get(field, collection) != collection for field in ("collection", "collection_name"))
                or (room and row.get("room") != room) or (hall and row.get("hall") != hall)):
            raise ValueError("record outside recall scope")
        if row.get("supersession_state") != "active" or row.get("superseded_by") or row.get("valid_until") is not None:
            raise ValueError("citation requires an active record")
        ids.add(ident)
        sources.append({"id": ident, "key": key, "owner_id": row["owner_id"], "collection": collection, "quote": value})
    return sources


def cite_selected(answer, sources):
    """Return (answer with verbatim quotes, selected source references) or reject the selection."""
    if not isinstance(answer, dict) or set(answer) not in (
            {"status", "answer", "source_keys"}, {"status", "answer", "source_keys", "quotes"}):
        raise ValueError("invalid reader answer")
    status, keys = answer["status"], answer["source_keys"]
    if (status not in ("answer", "conflict", "unknown") or not isinstance(keys, list)
            or any(not isinstance(k, str) or not k for k in keys) or len(keys) != len(set(keys))):
        raise ValueError("invalid reader selection")
    value = answer["answer"]
    if ((status == "answer" and not isinstance(value, str)) or (status != "answer" and value is not None)):
        raise ValueError("answer value conflicts with answer status")
    if ((status == "unknown" and keys) or (status == "answer" and not keys)
            or (status == "conflict" and len(keys) < 2)):
        raise ValueError("source count conflicts with answer status")
    selected = []
    for key in keys:
        matches = [source for source in sources if source["key"] == key]
        if len(matches) != 1:
            raise ValueError("source key missing or ambiguous in the visible snapshot")
        selected.append(matches[0])
    return {**answer, "quotes": {s["key"]: s["quote"] for s in selected}}, selected


if __name__ == "__main__":
    import argparse
    import json
    import sys

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--owner-id", required=True, help="identity verified by the agent host")
    parser.add_argument("--collection", required=True, help="collection of the original recall request")
    parser.add_argument("--room")
    parser.add_argument("--hall")
    args = parser.parse_args()
    try:
        packet = json.load(sys.stdin)
        sources = citation_snapshot(packet["visible_rows"], **vars(args))
        rendered, citations = cite_selected(packet["selection"], sources)
    except (ValueError, TypeError, KeyError) as error:
        parser.exit(2, f"Cannot render citations: {error}\n")
    print(json.dumps({"answer": rendered, "citations": citations}, ensure_ascii=False))
