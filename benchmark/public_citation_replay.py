"""Replay a citation verifier on preserved local-reader outputs. Load the raw public-recheck archive first."""

import argparse
from contextlib import ExitStack
from zipfile import ZipFile
import json
from pathlib import Path
import time

import requests

from . import public_citation_check as verifier
from .factual_answer_quality import digest
from .public_reader import ARMS, fingerprint, loopback, model_info, packet, serialized


def replay(base, output, url, model, checker=verifier, frozen_path=None):
    url = loopback(url)
    output.mkdir(exist_ok=True, parents=True)
    with ExitStack() as stack:
        session = stack.enter_context(requests.Session())
        frozen = stack.enter_context(ZipFile(frozen_path)) if frozen_path else None
        session.trust_env = False
        manifest = {
            "model": model,
            "weights": model_info(session, url, model),
            "checker_sha256": digest(checker.__file__),
            "runs": {},
        }
        if frozen_path:
            manifest["source_archive_sha256"] = digest(frozen_path)
        inputs = []
        for cohort in ("run", "extra"):
            cases = json.loads((base / cohort / "cases.json").read_bytes())
            source = json.loads((base / cohort / "manifest.json").read_bytes())
            if (
                fingerprint(cases) != source["cases_sha256"]
                or len(cases) != source["questions"]
            ):
                raise ValueError(f"{cohort}: cases differ from frozen manifest")
            manifest["runs"][cohort] = source
            for index, case in enumerate(cases):
                for arm in ARMS:
                    path = base / cohort / f"{index:04}-{arm}.json"
                    row = json.loads(path.read_bytes())
                    body = packet(case, arm)
                    if row["context_sha256"] != fingerprint(body) or row[
                        "identity"
                    ] != dict(dataset=case["dataset"], qid=case["qid"], arm=arm):
                        raise ValueError(f"mismatched baseline {path}")
                    inputs.append((path.relative_to(base), body, row, digest(path)))
        manifest["drafts_sha256"] = fingerprint([h for _, _, _, h in inputs])
        manifest_path = output / "manifest.json"
        if manifest_path.exists():
            if json.loads(manifest_path.read_bytes()) != manifest:
                raise ValueError("resume manifest mismatch")
        else:
            if any(output.iterdir()):
                raise ValueError("unrecognized contents in output directory")
            manifest_path.write_text(serialized(manifest))
        for number, (relative, body, row, sha) in enumerate(inputs, 1):
            path = output / relative
            if path.exists():
                existing = json.loads(path.read_bytes())
                if (
                    existing["draft_sha256"] != sha
                    or existing["identity"] != row["identity"]
                    or existing["context_sha256"] != row["context_sha256"]
                ):
                    raise ValueError(f"resume mismatch at {path}")
                continue
            start = time.monotonic()
            kwargs = {}
            if frozen is not None:
                saved = json.loads(frozen.read("candidate/" + relative.as_posix()))
                if (
                    saved["context_sha256"] != row["context_sha256"]
                    or saved["draft_sha256"] != sha
                    or saved["identity"] != row["identity"]
                ):
                    raise ValueError(f"prior run mismatch at {relative}")
                kwargs["frozen"] = saved
            result = checker.verify(session, url, model, body, row, **kwargs)
            result.update(
                identity=row["identity"],
                context_sha256=row["context_sha256"],
                draft_sha256=sha,
                elapsed_ms=round(1000 * (time.monotonic() - start)),
            )
            path.parent.mkdir(exist_ok=True)
            temp = path.with_suffix(".tmp")
            temp.write_text(serialized(result))
            temp.replace(path)
            if number % 20 == 0:
                print(f"{number}/{len(inputs)}", flush=True)


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("base", type=Path)
    cli.add_argument("output", type=Path)
    cli.add_argument("--url", required=True)
    cli.add_argument("--model", default="llama3.2:3b")
    modes = cli.add_mutually_exclusive_group()
    modes.add_argument("--one-premise", action="store_true")
    modes.add_argument("--final-verdict", action="store_true")
    modes.add_argument("--value-link", action="store_true")
    args = cli.parse_args()
    frozen_path = None
    if args.value_link:
        from . import public_link_check as checker
    elif args.final_verdict:
        from . import public_final_verdict as checker
    elif args.one_premise:
        from . import public_premise_check as checker
    else:
        checker = verifier
    if args.final_verdict or args.value_link:
        frozen_path = Path(__file__).with_name("public_premise_results.zip")
    replay(args.base, args.output, args.url, args.model, checker, frozen_path)
