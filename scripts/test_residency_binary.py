"""Check the shipped residency decisions with a compiled yb executable."""

import argparse
import hashlib
import json
import subprocess
import tempfile
from functools import partial
from pathlib import Path

SG = ("sg_pdpa_mas", "SG", "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b")
IN = ("in_dpdp_rbi", "IN", "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076")
SG_V2 = (SG[0], SG[1], "32cca87d28b55d9254a21ecca757fb134cdb13bf6875fca4e9275c42a07590f1")
ERROR = "residency preview: invalid input or evaluation failed"


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def stage_packs(directory):
    source = Path(__file__).resolve().parents[1] / "packs" / "residency"
    directory.mkdir()
    for pack_id, _, pin in (SG, IN):
        name = f"{pack_id}.json"
        data = (source / name).read_bytes()
        digest = hashlib.sha256(data).hexdigest()
        require(digest == pin, f"{name}: expected SHA-256 {pin}, got {digest}")
        (directory / name).write_bytes(data)


def preview(binary, workdir, directory, pack, model_region, digest=None, *, family="openai"):
    pack_id, region, pin = pack
    return subprocess.run(
        [str(binary), "evaluate", "residency", "--dir", str(directory), "--pack-id", pack_id,
         "--region", region, "--model-region", model_region, "--family", family,
         "--expected-digest", pin if digest is None else digest],
        cwd=workdir, stdin=subprocess.DEVNULL, capture_output=True, encoding="utf-8",
        timeout=10, check=False,
    )


def unique_object(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), "duplicate JSON member in residency decision")
    return result


def check_decision(run_preview, directory, pack, model_region, reason="", violation=None,
                   *, version="1", family="openai"):
    pack_id, region, pin = pack
    case = f"{region}/{model_region} v{version} {family}"
    result = run_preview(directory, pack, model_region, family=family)
    require(result.returncode == 0 and not result.stderr,
            f"{case}: exit={result.returncode}, stdout={result.stdout!r}, stderr={result.stderr!r}")
    try:
        actual = json.loads(result.stdout, object_pairs_hook=unique_object)
    except json.JSONDecodeError as exc:
        raise AssertionError(f"{case}: invalid JSON: {exc}; stdout={result.stdout!r}") from exc
    expected = {
        "pack_id": pack_id, "pack_version": version, "digest": pin, "region": region,
        "allowed": violation is None, "reason": reason, "violations": [violation] if violation else [],
        "offline": True, "activated": False,
    }
    require(actual == expected and all(actual[key] is expected[key] for key in ("allowed", "offline", "activated")),
            f"{case}: expected {expected!r}, got {actual!r}")


def check_rejection(case, result):
    expected = f"Error: {ERROR}\ntr: {ERROR}\n"
    require(result.returncode == 1 and not result.stdout and result.stderr == expected,
            f"{case}: expected a sanitized rejection, exit={result.returncode}")


def check_failures(run_preview, directory, workdir):
    check_rejection("malformed digest", run_preview(directory, SG, "EU", "not-a-digest"))
    check_rejection("wrong digest", run_preview(directory, SG, "EU", "0" * 64))
    check_rejection("missing pack file", run_preview(workdir, SG, "EU"))


def check_replacement(run_preview, directory):
    copy = directory / f"{SG[0]}.json"
    data = copy.read_bytes()
    copy.write_bytes(data + b" ")
    check_rejection("changed raw bytes with original digest", run_preview(directory, SG, "EU"))
    changed = data.replace(b'"pack_version": "1"', b'"pack_version": "2"')
    changed = changed.replace(b'"SG", "EU"', b'"SG", "US"')
    require(hashlib.sha256(changed).hexdigest() == SG_V2[2], "unexpected SG replacement bytes")
    copy.write_bytes(changed)
    check_rejection("replacement with original digest", run_preview(directory, SG, "US"))
    check_decision(run_preview, directory, SG_V2, "US", version="2")
    check_decision(run_preview, directory, SG_V2, "EU",
                   "model upstream region not in PDPA/MAS allowed jurisdictions", "jurisdiction:EU",
                   version="2")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path, help="path to the already built yb binary")
    binary = parser.parse_args(argv).binary.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="yb-residency-") as temporary:
        workdir = Path(temporary).resolve()
        directory = workdir / "packs"
        stage_packs(directory)
        run_preview = partial(preview, binary, workdir)
        check_decision(run_preview, directory, SG, "EU")
        check_decision(run_preview, directory, IN, "SG")
        check_decision(run_preview, directory, SG, "US",
                       "model upstream region not in PDPA/MAS allowed jurisdictions", "jurisdiction:US")
        check_decision(run_preview, directory, SG, "EU",
                       "model family not whitelisted for SG pack", "family:OpenAI", family="OpenAI")
        check_decision(run_preview, directory, IN, "CN",
                       "model upstream region is on the DPDP government blacklist", "blacklist:CN")
        check_failures(run_preview, directory, workdir)
        check_replacement(run_preview, directory)


if __name__ == "__main__":
    try:
        main()
    except (AssertionError, OSError, subprocess.TimeoutExpired) as exc:
        raise SystemExit(f"yb residency acceptance: {exc}") from None
