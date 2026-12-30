"""Build the offline archive explorer. Run python -m benchmark.public_trace_viewer --help."""

import argparse
from hashlib import sha256
import json
from pathlib import Path
from zipfile import ZipFile

HERE = Path(__file__).parent
ARMS = ("retrieved", "oracle")
VERSIONS = ("base", "citation", "premise")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read(path):
    return json.loads(path.read_bytes())


def digest(data):
    return sha256(data).hexdigest()


def checked(data, expected, name):
    require(digest(data) == expected, f"Source hash differs: {name}")
    return json.loads(data)


def index(rows, *keys):
    result = {tuple(row[key] for key in keys): row for row in rows}
    require(len(result) == len(rows), f"Duplicate identity {keys}")
    return result


def pack(
    base, candidate=None, candidate_summary=None, loss_audit=None, pair_results=None
):
    """Align projections by question and arm, verify source identity before making the report."""
    require(
        bool(candidate) == bool(candidate_summary),
        "Supply both candidate and its scores.",
    )
    with ZipFile(HERE / "public_recheck.zip") as z:
        base_hashes = json.loads(z.read("sha256.json"))
    with (
        ZipFile(HERE / "public_citation_results.zip") as citation,
        ZipFile(HERE / "public_premise_results.zip") as premise,
    ):
        manifests = {z: json.loads(z.read("sha256.json")) for z in (citation, premise)}

        def archived(z, name):
            return checked(z.read(name), manifests[z][name], name)

        new_summary = read(candidate_summary) if candidate else None
        scores = index(
            (new_summary or archived(premise, "summary.json"))["rows"], "qid", "arm"
        )
        histories = (
            ("citation", citation, "verified"),
            ("premise", premise, "candidate"),
        )
        audit = {}
        for file in ("answer_audit.json", "extra_audit.json", "locomo_audit.json"):
            for row in checked((base / file).read_bytes(), base_hashes[file], file)[
                "rows"
            ]:
                audit[row["qid"]] = {arm: row[arm]["reason"] for arm in ARMS}
        baseline_analysis = checked(
            (base / "analysis.json").read_bytes(),
            base_hashes["analysis.json"],
            "analysis",
        )
        coverage = {r["qid"]: r["coverage"] for r in baseline_analysis["rows"]}
        cases = []
        lost = set()
        for cohort, n in (("run", 96), ("extra", 60)):
            inputs = f"{cohort}/cases.json"
            questions = checked(
                (base / inputs).read_bytes(), base_hashes[inputs], inputs
            )
            require(len(questions) == n, cohort)
            for i, case in enumerate(questions):
                qid = case["qid"]
                item = {
                    k: case[k]
                    for k in (
                        "qid",
                        "dataset",
                        "group",
                        "question",
                        "question_date",
                        "answers",
                        "gold_refs",
                    )
                }
                item.update(cohort=cohort, coverage=coverage[qid], arms={})
                for arm in ARMS:
                    row = scores.pop((qid, arm))
                    require(
                        (row["cohort"], row["group"]) == (cohort, case["group"]), qid
                    )
                    rel = f"{cohort}/{i:04}-{arm}.json"
                    original = checked((base / rel).read_bytes(), base_hashes[rel], rel)
                    source_keys = (original.get("reply") or {}).get("source_keys", [])
                    records = case[arm]
                    refs = {r["key"]: r["value"] for r in records}
                    require(len(refs) == len(records), "Duplicate context key")
                    versions = {"base": original}
                    for name, z, folder in histories:
                        versions[name] = archived(z, f"{folder}/{rel}")
                    if candidate:
                        versions["new"] = read(candidate / rel)
                    for name, value in versions.items():
                        identity = {"qid": qid, "arm": arm, "dataset": case["dataset"]}
                        require(
                            value["identity"] == identity
                            and value["context_sha256"] == original["context_sha256"],
                            rel,
                        )
                        if name != "base":
                            require(value["draft_sha256"] == base_hashes[rel], rel)
                            for q in value["trace"]["quotes"]:
                                require(
                                    q["key"] in source_keys
                                    and q["text"]
                                    and q["text"] in refs[q["key"]],
                                    rel,
                                )
                        policy = (
                            name
                            if new_summary
                            else {
                                "base": "base",
                                "citation": "previous",
                                "premise": "new",
                            }[name]
                        )
                        value["score"] = row["scores"][policy]
                        status = (
                            value["reply"]["status"] if value["valid"] else "invalid"
                        )
                        require(
                            (status == "invalid") == bool(value["score"]["invalid"]),
                            rel,
                        )
                    sources = [
                        {**r, "id": sid, "ref": ref}
                        for r, sid, ref in zip(
                            records,
                            case[arm + "_ids"],
                            case.get(arm + "_refs", case[arm + "_ids"]),
                            strict=True,
                        )
                    ]
                    item["arms"][arm] = {
                        "sources": sources,
                        "versions": versions,
                        "reader_audit": audit.get(qid, {}).get(arm),
                    }
                    t = versions["premise"]["trace"]
                    if (
                        arm == "retrieved"
                        and versions["base"]["score"]["record_proof"]
                        and t["outcome"] == "unsupported"
                        and source_keys
                        and set(source_keys) == {q["key"] for q in t["quotes"]}
                    ):
                        item["loss"] = {}
                        lost.add(qid)
                cases.append(item)
        require(
            not scores
            and len(cases) == len({c["qid"] for c in cases}) == 156
            and len(lost) == 16,
            "Incomplete QA join",
        )

        pair_path = HERE / "premise_pairs.json"
        pairs = read(pair_path)["pairs"]
        result = archived(premise, "pairs.json")
        require(result["cases_sha256"] == digest(pair_path.read_bytes()), pair_path)
        outputs = index(result["rows"], "id")
        grades = index(archived(premise, "pair_audit.json")["rows"], "id")
        controls = read(pair_results) if pair_results else None
        if controls:
            require(
                controls["inputs"]["cases_sha256"] == digest(pair_path.read_bytes())
                and controls["inputs"]["old_rows_sha256"]
                == manifests[premise]["pairs.json"],
                "Pair results refer to different inputs",
            )
        comparison = index(controls["rows"], "id") if controls else {}
        for pair in pairs:
            for case in pair["cases"]:
                r = outputs.pop((case["id"],))
                g = grades.pop((case["id"],))
                require(
                    r["pair"] == g["pair"] == pair["id"]
                    and g["gold_supported"] == case["supported"],
                    case["id"],
                )
                case.update(output=r["row"], audit=g)
                if controls:
                    c = comparison.pop((case["id"],))
                    require(
                        (c["pair"], c["dimension"], c["question"], c["gold_supported"])
                        == (
                            pair["id"],
                            pair["dimension"],
                            case["question"],
                            case["supported"],
                        )
                        and c["frozen"]["quotes"] == r["row"]["trace"]["quotes"],
                        case["id"],
                    )
                    case["controls"] = {k: c[k] for k in ("frozen", "preconfirmed")}
        require(
            len(pairs) == 12 and not outputs and not grades and not comparison,
            "Incomplete pairs",
        )

    if loss_audit:
        reviews = read(loss_audit)["rows"]
        require(
            set(reviews) == lost,
            "Loss review must cover exactly the 16 complete selections",
        )
        for case in cases:
            if "loss" in case:
                review = reviews[case["qid"]]
                arm = case["arms"]["retrieved"]["versions"]
                require(
                    review["quotes"] == arm["premise"]["trace"]["quotes"]
                    and review["original_keys"] == arm["base"]["reply"]["source_keys"],
                    case["qid"],
                )
                case["loss"] = {
                    k: review[k]
                    for k in (
                        "supported",
                        "category",
                        "reason",
                        "decisive_keys",
                        "extraneous_keys",
                    )
                }
    return {
        "versions": [*VERSIONS, *(["new"] if candidate else [])],
        "cases": cases,
        "pairs": pairs,
        "pair_summary": controls["summary"] if controls else {},
    }


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument(
        "--base", required=True, type=Path, help="Extracted public-recheck raw archive"
    )
    cli.add_argument("--output", required=True, type=Path)
    cli.add_argument("--candidate-dir", type=Path)
    cli.add_argument("--candidate-summary", type=Path)
    cli.add_argument("--loss-audit", type=Path)
    cli.add_argument("--pair-results", type=Path)
    args = cli.parse_args()
    data = pack(
        args.base,
        args.candidate_dir,
        args.candidate_summary,
        args.loss_audit,
        args.pair_results,
    )
    template = (HERE / "public_trace_viewer.html").read_text()
    require(template.count("__TRACE_DATA__") == 1, "Missing or duplicate data slot")
    # JSON goes inside a non-executable script element. Escape all HTML delimiters before embedding.
    encoded = (
        json.dumps(data, ensure_ascii=False, separators=(",", ":"))
        .replace("&", "\\u0026")
        .replace("<", "\\u003c")
        .replace(">", "\\u003e")
    )
    tmp = args.output.with_suffix(".tmp")
    tmp.write_text(template.replace("__TRACE_DATA__", encoded))
    tmp.replace(args.output)


if __name__ == "__main__":
    main()
