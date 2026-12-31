"""Run and replay fixed-citation contrasts before the public-question experiment."""

import argparse
from collections import Counter, defaultdict
from hashlib import sha256
import json
from pathlib import Path
from zipfile import ZipFile

import requests

from . import public_link_check as check
from . import public_premise_check as premise
from . import public_reader as reader

HERE = Path(__file__).parent
FRESH_SHA = "ad3a4bb339034cbe2f9b95487351dbf70c55fb0a008301a77ece468c9106b9dd"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def digest(path):
    return sha256(path.read_bytes()).hexdigest()


def cases(fresh, control, archived):
    # Both sides of a fresh pair see the same sentence and proposed answer.
    for pair in fresh:
        records = [
            {"key": "R1", "value": pair["question_date"] + "\n" + pair["record"]}
        ]
        spans = premise.excerpts({"records": records})["R1"]
        quote = {
            "key": "R1",
            "number": spans.index(pair["record"]) + 1,
            "text": pair["record"],
        }
        for i, side in enumerate(pair["cases"]):
            body = dict(
                question=side["question"],
                records=records,
                question_date=pair["question_date"],
            )
            draft = dict(
                status="answer", answer=pair["answer"], source_keys=["R1"], quotes={}
            )
            yield (
                "fresh",
                pair,
                f"{pair['id']}/{i}",
                side["supported"],
                body,
                draft,
                [quote],
                None,
            )

    for pair in control:
        for side in pair["cases"]:
            body = dict(
                question=side["question"],
                records=pair["records"],
                question_date=pair["question_date"],
            )
            draft = dict(
                status="answer",
                answer=pair["answer"],
                source_keys=pair["source_keys"],
                quotes={},
            )
            trace = archived[side["id"]]["row"]["trace"]
            require(
                premise.replay_trace(body, draft, trace)
                == (trace["outcome"], trace["quotes"]),
                "control selection",
            )
            yield (
                "control",
                pair,
                side["id"],
                side["supported"],
                body,
                draft,
                trace["quotes"],
                trace,
            )


def decision(session, url, model, method, body, draft, quotes, saved):
    steps = []

    def take(step):
        if saved is None:
            receipt = premise.exchange(session, url, model, step)
        else:
            receipt = saved["steps"][len(steps)]
        require(
            receipt["request_sha256"]
            == reader.fingerprint(premise.request(model, step)),
            "request hash",
        )
        steps.append(receipt)
        return receipt

    try:
        if method == "link":
            outcome, details = check.decide(body, draft, quotes, take)
        else:
            step = premise.decision_step(body, draft, quotes)
            details = premise.parse(take(step), step)
            outcome = "accepted" if details["verdict"] == "supported" else "unsupported"
    except ValueError as exc:
        outcome, details = "technical_error", {"error": str(exc)}
    result = dict(outcome=outcome, decision=details, steps=steps)
    if saved is not None:
        require(saved == result, "stored decision or receipt mismatch")
    return result


def summarize(rows):
    groups = defaultdict(Counter)
    paired = defaultdict(list)
    for row in rows:
        wanted = "accepted" if row["supported"] else "unsupported"
        for method in ("premise", "link"):
            outcome = row[method]["outcome"]
            for dimension in ("all", row["dimension"]):
                key = "/".join((row["cohort"], method, dimension))
                g = groups[key]
                g["positive" if row["supported"] else "negative"] += 1
                g["accepted_positive" if row["supported"] else "refused_negative"] += (
                    int(outcome == wanted)
                )
                g["technical_errors"] += int(outcome == "technical_error")
                paired[key, row["pair"]].append((row["supported"], outcome == wanted))
    for (group, _), members in paired.items():
        require(len(members) == 2 and sum(x[0] for x in members) == 1, "pair labels")
        groups[group]["complete"] += int(all(x[1] for x in members))
        groups[group]["pairs"] += 1
    return groups


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("output", type=Path)
    cli.add_argument("--url", default="http://127.0.0.1:18629")
    cli.add_argument("--replay", action="store_true")
    args = cli.parse_args()
    saved = json.loads(args.output.read_bytes()) if args.replay else None
    fresh, control = HERE / "public_link_pairs.json", HERE / "premise_pairs.json"
    with ZipFile(HERE / "public_premise_results.zip") as archive:
        raw = archive.read("pairs.json")
        require(
            sha256(raw).hexdigest()
            == json.loads(archive.read("sha256.json"))["pairs.json"],
            "archived controls",
        )
    frozen = json.loads(raw)
    model = frozen["model"]
    inputs = dict(
        fresh=digest(fresh),
        control=digest(control),
        control_outputs=sha256(raw).hexdigest(),
        checker=digest(Path(check.__file__)),
        premise=digest(Path(premise.__file__)),
        model=model,
        weights=frozen["weights"],
    )
    require(
        inputs["fresh"] == FRESH_SHA and inputs["control"] == frozen["cases_sha256"],
        "fixture changed",
    )
    if saved is not None:
        require(saved["inputs"] == inputs, "wrong manifest")
    rows = []
    url = reader.loopback(args.url)
    with requests.Session() as session:
        session.trust_env = False
        if saved is None:
            require(
                reader.model_info(session, url, model) == inputs["weights"],
                "wrong weights",
            )
        for cohort, pair, cid, supported, body, draft, quotes, previous in cases(
            json.loads(fresh.read_bytes()),
            json.loads(control.read_bytes())["pairs"],
            {r["id"]: r for r in frozen["rows"]},
        ):
            row = dict(
                cohort=cohort,
                pair=pair["id"],
                id=cid,
                dimension=pair["dimension"],
                supported=supported,
                context_sha256=reader.fingerprint(body),
                draft_sha256=reader.fingerprint(draft),
                quotes=quotes,
            )
            for method in ("premise", "link"):
                if method == "premise" and previous is not None:
                    row[method] = {"outcome": previous["outcome"], "archived": True}
                else:
                    prior = (
                        saved["rows"][len(rows)][method] if saved is not None else None
                    )
                    row[method] = decision(
                        session, url, model, method, body, draft, quotes, prior
                    )
            rows.append(row)
            if saved is None:
                print(f"{len(rows)}/48", flush=True)
    require(
        len(rows) == len({(r["cohort"], r["id"]) for r in rows}) == 48,
        "fixture coverage",
    )
    summary = summarize(rows)
    data = {"inputs": inputs, "rows": rows, "summary": summary}
    if saved is not None:
        require(data == saved, "fixture, IDs, rubrics or results changed")
    else:
        require(
            inputs["checker"] == digest(Path(check.__file__)),
            "checker changed during run",
        )
        output = args.output.with_suffix(".tmp")
        output.write_text(json.dumps(data, sort_keys=True, ensure_ascii=False))
        output.replace(args.output)
    print(
        json.dumps(
            {k: v for k, v in summary.items() if k.endswith("/all")}, sort_keys=True
        )
    )


if __name__ == "__main__":
    main()
