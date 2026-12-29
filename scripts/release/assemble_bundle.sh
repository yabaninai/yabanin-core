#!/usr/bin/env bash
# Delivered bundle assembly — what the signing stage signs, in order
# (assets -> SHA256SUMS -> SBOM subjects -> notice bundles -> signatures):
#   1. normalized SPDX copies of the per-subject SBOMs: all generated dates
#      rewritten to SOURCE_DATE_EPOCH (syft stamps wall-clock); the ORIGINAL
#      per-subject SBOMs stay untouched as the cataloging receipt
#      (SBOM-SUBJECTS.json digests keep binding the originals), and the
#      normalization receipt records original -> normalized digests;
#   2. a consolidated SPDX 2.3 document describing every delivered subject
#      package with the SUBJECT BYTES checksums and per-subject
#      externalDocumentRefs;
#   3. the full third-party license TEXT bundle: for every embedded
#      third-party Go module (per runtime-dependency-map.json) the license
#      files are extracted from the module-cache zip, whose H1 hash is
#      verified against go.sum before use; project LICENSE / LICENSING.md
#      copies are taken from the pinned source tree. Debian base package
#      licenses are NOT collected here (owner review area — see
#      runtime_dependency_map.sh, which reports that area).
#   4. sbom-handoff.json: the ordered, digest-bound handoff manifest.
#
# Honesty rules (exit 1):
#   * subject bytes or per-subject SBOMs drifted since the inventory run;
#   * the runtime-dependency map is not a clean verdict (ok != true, NOTICE
#     provenance not proven, or audit coverage gaps): the bundle is built
#     only on a map that itself passed — never on a refused map;
#   * a module zip is missing from the module cache, has no go.sum h1 entry,
#     or its H1 hash does not match go.sum — EVERY module zip is verified
#     (and its license texts located) BEFORE any byte is extracted, so a
#     refusal can never leave a half-built bundle behind; pass 2 re-verifies
#     the H1 over the exact bytes it extracts (same open handle), so a zip
#     swapped between the passes is refused before it reaches the bundle;
#   * an embedded module has NO license file (strict: full texts is the
#     point of this step — the gap is reported for owner routing);
#   * a delivered-inventory/license-bundle already exists (fail closed —
#     the tool never builds over bytes it has not verified itself);
#   * in --verify mode, any handoff digest does not match the bytes on disk,
#     or the license bundle contains files the verified set does not list.
#
# Consumes delivered-inventory outputs + runtime-dependency-map.json;
# modifies only release-set files that the bundle handoff itself records
# (SHA256SUMS-FULL refresh, sbom-normalized/, consolidated SPDX, license
# bundle, sbom-handoff.json). Scripts owned by other release stages
# (release artifacts, notice bundles, container images, CI workflows,
# delivered-bytes scan) are consumed, never modified. The release-set
# LICENSE / LICENSING.md absence is REPORTED for routing; this tool adds no
# license text of its own beyond bundling the per-module texts inside
# delivered-inventory/license-bundle/.
#
# Exit codes: 0 ok; 1 inconsistency; 2 usage error.

set -euo pipefail

usage() {
    cat <<'USAGE'
usage: assemble_bundle.sh --release-dir DIR [--source-tree DIR] [--go-sum FILE]
                          [--module-cache DIR] [--source-date-epoch N] [--verify] [--help]
  --release-dir DIR     release set with a delivered-inventory/ subdir
                        (delivered_inventory.sh + runtime_dependency_map.sh outputs)
  --source-tree DIR     pinned source tree (LICENSE, LICENSING.md, go.sum);
                        default: probe upward from --release-dir for go.mod
  --go-sum FILE         go.sum of the pinned tree (default: <source-tree>/go.sum)
  --module-cache DIR    go module cache (default: $GOMODCACHE or ~/go/pkg/mod)
  --source-date-epoch N timestamp for normalized/generated dates (default: $SOURCE_DATE_EPOCH;
                        mandatory either way — determinism, never wall-clock)
  --verify              verify an existing bundle handoff against on-disk bytes
Exit codes: 0 ok; 1 inconsistency; 2 usage error.
USAGE
}

usage_die() { usage >&2; echo "FAIL: bundle: $*" >&2; exit 2; }
die() { echo "FAIL: bundle: $*" >&2; exit 1; }
log() { echo "bundle: $*"; }

RELEASE_DIR=""
SOURCE_TREE=""
GO_SUM=""
MODULE_CACHE="${GOMODCACHE:-}"
SDE="${SOURCE_DATE_EPOCH:-}"
VERIFY=0

while [ $# -gt 0 ]; do
    case "$1" in
        --release-dir) [ $# -ge 2 ] || usage_die "--release-dir requires a directory argument"; RELEASE_DIR="${2:-}"; shift 2 ;;
        --source-tree) [ $# -ge 2 ] || usage_die "--source-tree requires a directory argument"; SOURCE_TREE="${2:-}"; shift 2 ;;
        --go-sum) [ $# -ge 2 ] || usage_die "--go-sum requires a file argument"; GO_SUM="${2:-}"; shift 2 ;;
        --module-cache) [ $# -ge 2 ] || usage_die "--module-cache requires a directory argument"; MODULE_CACHE="${2:-}"; shift 2 ;;
        --source-date-epoch) [ $# -ge 2 ] || usage_die "--source-date-epoch requires a timestamp argument"; SDE="${2:-}"; shift 2 ;;
        --verify) VERIFY=1; shift ;;
        --help|-h) usage; exit 0 ;;
        *) usage_die "unknown argument: $1" ;;
    esac
done

[ -n "$RELEASE_DIR" ] || usage_die "--release-dir is required"
[ -d "$RELEASE_DIR" ] || die "release dir not found: $RELEASE_DIR"
RELEASE_DIR=$(cd "$RELEASE_DIR" && pwd -P)
INV="$RELEASE_DIR/delivered-inventory"
[ -f "$INV/SBOM-SUBJECTS.json" ] || die "delivered inventory not found (run delivered_inventory.sh first)"
command -v python3 > /dev/null 2>&1 || die "python3 is required"

if [ -z "$SOURCE_TREE" ]; then
    probe="$RELEASE_DIR"
    for _ in 1 2 3 4 5 6; do
        if [ -f "$probe/go.mod" ]; then SOURCE_TREE="$probe"; break; fi
        probe=$(dirname "$probe")
    done
fi
[ -n "$SOURCE_TREE" ] || die "source tree not found (pass --source-tree with the pinned checkout)"
[ -d "$SOURCE_TREE" ] || die "source tree not found: $SOURCE_TREE"
GO_SUM="${GO_SUM:-$SOURCE_TREE/go.sum}"
[ -f "$GO_SUM" ] || die "go.sum not found: $GO_SUM"
[ -n "$MODULE_CACHE" ] || MODULE_CACHE="$HOME/go/pkg/mod"
[ -d "$MODULE_CACHE" ] || die "go module cache not found: $MODULE_CACHE"
[ -n "$SDE" ] || die "SOURCE_DATE_EPOCH not set (pass --source-date-epoch)"

python3 - "$INV" "$SOURCE_TREE" "$GO_SUM" "$MODULE_CACHE" "$SDE" "$VERIFY" <<'PYEOF'
import base64, datetime, glob, hashlib, json, os, shutil, sys, tempfile, zipfile

inv_dir, source_tree, go_sum_path, module_cache, sde_raw, verify = sys.argv[1:7]
verify = verify == "1"

def load(p):
    # A malformed or unreadable inventory input is a clean hard stop naming
    # the file — never a bare traceback.
    try:
        with open(p) as fh:
            return json.load(fh)
    except (OSError, ValueError) as e:
        raise SystemExit("FAIL: bundle: malformed/unreadable JSON %s: %s" % (p, e))

def sha256_file(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()

def sde_iso(epoch):
    return datetime.datetime.fromtimestamp(int(epoch), datetime.timezone.utc).isoformat().replace("+00:00", "Z")

def zip_h1_lines(zf):
    """H1 dirhash LINES of an OPEN module zip (golang.org/x/mod/sumdb/dirhash):
    one sha256 line per non-dir member, sorted by member name. Callers feed
    the joined lines to the outer hash; taking the open handle (not a path)
    lets pass 2 hash and extract through the SAME file object."""
    lines = []
    for info in sorted(zf.infolist(), key=lambda i: i.filename):
        if info.is_dir():
            continue
        data = zf.read(info.filename)
        lines.append(hashlib.sha256(data).hexdigest() + "  " + info.filename + "\n")
    return lines

def h1_from_lines(lines):
    return "h1:" + base64.standard_b64encode(hashlib.sha256("".join(lines).encode()).digest()).decode()

def zip_h1(path):
    """H1 dirhash of a module zip at a path (pass 1)."""
    with zipfile.ZipFile(path) as zf:
        return h1_from_lines(zip_h1_lines(zf))

def cache_escape(s):
    """Go module-cache path encoding (cmd/go EscapePath): every uppercase
    ASCII letter becomes '!' + lowercase, so `Azure` lives at `!azure` on
    disk. Used ONLY for the cache lookup; the bundle keeps real names."""
    return "".join("!" + c.lower() if "A" <= c <= "Z" else c for c in s)

if not str(sde_raw).lstrip("-").isdigit():
    raise SystemExit("FAIL: bundle: SOURCE_DATE_EPOCH must be an integer unix timestamp, got %r" % sde_raw)
sde = int(sde_raw)
created_iso = sde_iso(sde)

# ------------------------------------------------------- verify shortcut
handoff_path = os.path.join(inv_dir, "sbom-handoff.json")
if verify:
    if not os.path.isfile(handoff_path):
        raise SystemExit("FAIL: bundle: sbom-handoff.json not found — nothing to verify")
    h = load(handoff_path)
    bad = []
    def check(rel, digest, root=None):
        base = root if (root and os.path.isabs(root)) else os.path.join(inv_dir, root) if root else inv_dir
        p = os.path.join(base, rel)
        if not os.path.isfile(p) or sha256_file(p) != digest:
            bad.append(rel)
    for a in h["assets"]:
        check(a["path"], a["sha256"], h["roots"]["release_dir"])
    for rel, d in h["sha256sums"].items():
        check(rel, d, h["roots"]["release_dir"])
    for s in h["sbom_subjects"]:
        check(s["sbom_spdx_normalized"], s["sbom_spdx_normalized_sha256"])
        check(s["sbom_cdx"], s["sbom_cdx_sha256"])
        check(s["sbom_spdx_original"], s["sbom_spdx_original_sha256"])
        check(s["reference"], s["subject_sha256"], h["roots"]["release_dir"])
    for rel, d in h["notice_bundle"].items():
        check(rel, d, h["roots"]["release_dir"])
    dm = h["dependency_map"]
    check(dm["path"], dm["sha256"], h["roots"]["release_dir"])
    lb = h["license_bundle"]
    for f in lb["files"]:
        check(f["path"], f["sha256"], lb["root"])
    check(lb["manifest"], lb["manifest_sha256"])
    check(lb["full_doc"], lb["full_doc_sha256"])
    if bad:
        raise SystemExit("FAIL: bundle: handoff digest drift detected for: %s" % ", ".join(bad))
    # Drift guard: every file under the bundle root must be a file the
    # handoff verified (per-file entries, manifest, full doc). A file added
    # to the bundle after assembly — or a tampered bundle layout — fails
    # here instead of riding along into the signing stage.
    verified = {os.path.join(lb["root"], f["path"]) for f in lb["files"]}
    verified.add(lb["manifest"])
    verified.add(lb["full_doc"])
    bundle_base = os.path.join(inv_dir, lb["root"])
    stray = []
    for dirpath, _dirnames, filenames in os.walk(bundle_base):
        for fn in sorted(filenames):
            rel = os.path.relpath(os.path.join(dirpath, fn), inv_dir)
            if rel not in verified:
                stray.append(rel)
    if stray:
        raise SystemExit("FAIL: bundle: license bundle contains files the verified set does not list: %s"
                         % ", ".join(sorted(stray)))
    print("verify: handoff digests match delivered bytes (%d assets, %d sbom subjects, %d license bundle files)"
          % (len(h["assets"]), len(h["sbom_subjects"]), len(lb["files"])))
    raise SystemExit(0)

# ------------------------------------------- stale scratch cleanup (retry)
# Build mode only — --verify returned above, so the mode documented as
# read-only never touches the tree. A previously interrupted run may have
# left delivered-inventory/tmp-* scratch entries behind. The sums refresh
# excludes this reserved scratch namespace by design, but left-behind files
# would still surface as uncovered release assets in downstream
# verification — remove them up front so a rerun starts clean (no-op on a
# healthy tree).
stale_scratch = sorted(glob.glob(os.path.join(inv_dir, "tmp-*")))
for p in stale_scratch:
    if os.path.isdir(p):
        shutil.rmtree(p)
    else:
        os.remove(p)
if stale_scratch:
    print("bundle: cleaned %d stale delivered-inventory/tmp-* entries "
          "from a previous interrupted run" % len(stale_scratch))

# ------------------------------------------- subjects + drift guard
subjects_doc = load(os.path.join(inv_dir, "SBOM-SUBJECTS.json"))
subjects = subjects_doc["subjects"]
drift = []
for s in subjects:
    ref = os.path.join(inv_dir, s["reference"]) if not os.path.isabs(s["reference"]) else s["reference"]
    if not os.path.isfile(ref) or sha256_file(ref) != s["subject_sha256"]:
        drift.append(s["subject"])
    for key in ("sbom_spdx", "sbom_cdx"):
        p = os.path.join(inv_dir, s[key])
        if not os.path.isfile(p) or sha256_file(p) != s[key + "_sha256"]:
            drift.append(s[key])
if drift:
    raise SystemExit("FAIL: bundle: delivered bytes drifted since inventory: %s" % ", ".join(drift))

# --------------------------------- output-path preflight (no link redirect)
# Every path this script WRITES must be a plain regular entry before any
# byte moves: a pre-placed symlink at an output path would silently
# redirect the normalized SBOMs, receipt, consolidated doc, handoff or
# refreshed sums outside the verified set. Dirs refuse links AND
# non-directory lexicisting entries; files refuse links only — a regular
# file left by a documented rerun is overwritten (the convergence case).
sdir = os.path.dirname(inv_dir)  # the release set root
norm_dir = os.path.join(inv_dir, "sbom-normalized")
receipt_path = os.path.join(inv_dir, "sbom-normalization-receipt.json")
consolidated_path = os.path.join(inv_dir, "sbom-delivered-consolidated.spdx.json")
full_path = os.path.join(sdir, "SHA256SUMS-FULL")
if os.path.islink(norm_dir) or (os.path.lexists(norm_dir) and not os.path.isdir(norm_dir)):
    raise SystemExit("FAIL: bundle: refusing to write through a symlink: delivered-inventory/sbom-normalized is a symlink or a non-directory (remove it and rerun)")
for s in subjects:
    out_link = os.path.join(norm_dir, os.path.basename(s["sbom_spdx"]))
    if os.path.islink(out_link):
        raise SystemExit("FAIL: bundle: refusing to write through a symlink: %s is a symlink (remove the link and rerun)" % out_link)
for p in (receipt_path, consolidated_path, full_path, handoff_path):
    if os.path.islink(p):
        raise SystemExit("FAIL: bundle: refusing to write through a symlink: %s is a symlink (remove the link and rerun)" % p)

# ------------------------------------------- 1. normalized SPDX copies + receipt
os.makedirs(norm_dir, exist_ok=True)
receipt = {"format": "spdx", "date_source": "SOURCE_DATE_EPOCH", "created": created_iso,
           "source_date_epoch": sde, "subjects": []}
for s in subjects:
    with open(os.path.join(inv_dir, s["sbom_spdx"])) as fh:
        doc = json.load(fh)
    changed = []
    ci = doc.get("creationInfo")
    if isinstance(ci, dict):
        if ci.get("created"):
            ci["created"] = created_iso
            changed.append("creationInfo.created")
    ns = doc.get("documentNamespace")
    if isinstance(ns, str) and ns:
        doc["documentNamespace"] = ns + "#normalized-sde"
        changed.append("documentNamespace(normalized-sde marker)")
    out_name = os.path.basename(s["sbom_spdx"])
    out_path = os.path.join(norm_dir, out_name)
    with open(out_path, "w") as fh:
        json.dump(doc, fh, indent=1)
        fh.write("\n")
    os.chmod(out_path, 0o644)
    receipt["subjects"].append({
        "subject": s["subject"], "kind": s["kind"],
        "reference": s["reference"], "subject_sha256": s["subject_sha256"],
        "sbom_cdx": s["sbom_cdx"], "sbom_cdx_sha256": s["sbom_cdx_sha256"],
        "sbom_spdx_original": s["sbom_spdx"],
        "sbom_spdx_original_sha256": s["sbom_spdx_sha256"],
        "sbom_spdx_normalized": os.path.relpath(out_path, inv_dir),
        "sbom_spdx_normalized_sha256": sha256_file(out_path),
        "fields_normalized": changed,
    })
with open(receipt_path, "w") as fh:
    json.dump(receipt, fh, indent=2, sort_keys=True)
    fh.write("\n")
os.chmod(receipt_path, 0o644)

# --------------------------------------------------- 2. consolidated SPDX doc
def subj_id(subject):
    return "SPDXRef-Package-" + subject.replace(".", "-").replace("/", "-").replace("@", "-")

packages = []
relationships = []
for s in subjects:
    sid = subj_id(s["subject"])
    packages.append({
        "SPDXID": sid,
        "name": s["subject"],
        "versionInfo": s.get("subject_version", ""),
        "downloadLocation": "NOASSERTION",
        "filesAnalyzed": False,
        "licenseConcluded": "NOASSERTION",
        "licenseInfoFromFiles": [],
        "licenseDeclared": "NOASSERTION",
        "copyrightText": "NOASSERTION",
        "checksums": [{"algorithm": "SHA256", "checksumValue": s["subject_sha256"]}],
        "externalRefs": ([{"referenceCategory": "PACKAGE_MANAGER", "referenceType": "purl",
                           "referenceLocator": s["purl"]}] if s.get("purl") else []),
        "comment": "delivered subject (%s); per-subject SPDX sbom/%s sha256=%s"
                   % (s["kind"], os.path.basename(s["sbom_spdx"]), s["sbom_spdx_sha256"]),
    })
    relationships.append({"spdxElementId": "SPDXRef-DOCUMENT",
                          "relatedSpdxElement": sid, "relationshipType": "DESCRIBES"})
doc_refs, annotations = [], []
for s in subjects:
    with open(os.path.join(inv_dir, s["sbom_spdx"]), "rb") as fh:
        data = fh.read()
    doc_refs.append({
        "externalDocumentId": "DocumentRef-" + s["subject"].replace(".", "-").replace("/", "-"),
        "spdxDocument": "sbom/" + os.path.basename(s["sbom_spdx"]),
        "checksum": {"algorithm": "SHA1", "checksumValue": hashlib.sha1(data).hexdigest()},
    })
    annotations.append({
        "annotationDate": created_iso,
        "annotationType": "REVIEW",
        "annotator": "Tool: assemble_bundle.sh",
        "comment": "sbom %s sha256=%s (SPDX externalDocumentRef carries SHA1 only; SHA256 recorded here)"
                   % (s["sbom_spdx"], s["sbom_spdx_sha256"]),
    })
commit = ""
recipe = os.path.join(inv_dir, "..", "recipe.json")
if os.path.isfile(recipe):
    commit = load(recipe).get("git_commit", "")
consolidated = {
    "spdxVersion": "SPDX-2.3",
    "dataLicense": "CC0-1.0",
    "SPDXID": "SPDXRef-DOCUMENT",
    "name": "yabanin-core-delivered-%s" % (commit[:12] or "unknown"),
    "documentNamespace": "https://spdx.org/spdxdocs/yabanin-core-delivered/%s" % (commit or "unknown"),
    "creationInfo": {"created": created_iso,
                     "creators": ["Organization: Yabanin", "Tool: assemble_bundle.sh"]},
    "packages": packages,
    "relationships": relationships,
    "externalDocumentRefs": doc_refs,
    "annotations": annotations,
}
with open(consolidated_path, "w") as fh:
    json.dump(consolidated, fh, indent=1)
    fh.write("\n")
os.chmod(consolidated_path, 0o644)

# ------------------------------------------ 3. full license text bundle
map_path = os.path.join(inv_dir, "runtime-dependency-map.json")
if not os.path.isfile(map_path):
    raise SystemExit("FAIL: bundle: runtime-dependency-map.json not found (run runtime_dependency_map.sh first)")
dep_map = load(map_path)
if not isinstance(dep_map, dict):
    raise SystemExit("FAIL: bundle: runtime dependency map is not a JSON object (got %s) — rerun runtime_dependency_map.sh" % type(dep_map).__name__)
map_meta = dep_map.get("metadata", {})
families = dep_map.get("families")
if not isinstance(map_meta, dict):
    raise SystemExit("FAIL: bundle: runtime dependency map metadata is not an object (got %s) — rerun runtime_dependency_map.sh" % type(map_meta).__name__)
if not isinstance(families, dict) or not isinstance(families.get("go"), dict):
    bad = "families" if not isinstance(families, dict) else "families.go"
    raise SystemExit("FAIL: bundle: runtime dependency map %s is not an object (got %s) — rerun runtime_dependency_map.sh"
                     % (bad, type(families if not isinstance(families, dict) else families.get("go")).__name__))
go_family = families["go"]
packages = go_family.get("packages")
if not isinstance(packages, list) or not all(
        isinstance(p, dict) and isinstance(p.get("name"), str) and isinstance(p.get("version"), str)
        for p in packages):
    raise SystemExit("FAIL: bundle: runtime dependency map families.go.packages is not a usable module list "
                     "of {name, version} objects — rerun runtime_dependency_map.sh")
# Clean-verdict gate: the bundle is built only on a map that itself passed.
# A refused map (ok != true, NOTICE provenance not proven, audit coverage
# gaps) must never become license-bundle input.
map_problems = []
if dep_map.get("ok") is not True:
    map_problems.append("ok=%r" % (dep_map.get("ok"),))
if map_meta.get("notice_provenance_ok") is not True:
    map_problems.append("metadata.notice_provenance_ok=%r" % (map_meta.get("notice_provenance_ok"),))
if go_family.get("audit_missing") != []:
    map_problems.append("families.go.audit_missing=%r" % (go_family.get("audit_missing"),))
if map_problems:
    raise SystemExit("FAIL: bundle: runtime dependency map is not a clean "
                     "verdict (%s) — fix the release set and rerun "
                     "runtime_dependency_map.sh" % "; ".join(map_problems))
modules = sorted((p["name"], p["version"]) for p in go_family["packages"])

go_sums = {}
with open(go_sum_path) as fh:
    for line in fh:
        parts = line.split()
        if len(parts) == 3 and parts[2].startswith("h1:"):
            go_sums[(parts[0], parts[1])] = parts[2]

LICENSE_NAMES = ("LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE",
                 "COPYING", "COPYING.md", "COPYING.txt", "COPYRIGHT",
                 "NOTICE", "NOTICE.txt", "UNLICENSE")
LICENSE_NAME_SET = {n.upper() for n in LICENSE_NAMES}
bundle_root = os.path.join(inv_dir, "license-bundle")
license_src = os.path.join(source_tree, "LICENSE")
if not os.path.isfile(license_src):
    raise SystemExit("FAIL: bundle: project LICENSE not found in source tree %s" % source_tree)
if os.path.lexists(bundle_root):
    raise SystemExit("FAIL: bundle: %s already exists — failing closed; "
                     "remove the stale bundle or use a fresh inventory dir "
                     "(this tool never builds over bytes it did not verify)"
                     % bundle_root)

# Pass 1 — verify every module zip BEFORE any byte is extracted: existence,
# go.sum binding (H1) and license-text presence. All refusals are collected
# so one run reports every gap, and nothing is written until the pass is
# clean — a refusal can never leave a half-built bundle behind.
missing_zips, unbound_zips, h1_mismatches, missing_texts = [], [], [], []
plans = []
for name, version in modules:
    rel_zip = "cache/download/%s/@v/%s.zip" % (cache_escape(name), cache_escape(version))
    zip_path = os.path.join(module_cache, rel_zip)
    if not os.path.isfile(zip_path):
        missing_zips.append("%s@%s (expected %s)" % (name, version, zip_path))
        continue
    expected = go_sums.get((name, version))
    if expected is None:
        unbound_zips.append("%s@%s (no go.sum h1 entry)" % (name, version))
        continue
    actual_h1 = zip_h1(zip_path)
    if actual_h1 != expected:
        h1_mismatches.append("%s@%s (go.sum=%s cache=%s)" % (name, version, expected, actual_h1))
        continue
    with zipfile.ZipFile(zip_path) as zf:
        prefix = "%s@%s/" % (name, version)
        texts = []
        for info in zf.infolist():
            if info.is_dir() or not info.filename.startswith(prefix):
                continue  # only top-level module texts (<module>@<version>/<file>)
            rel = info.filename[len(prefix):]
            if "/" in rel or rel.upper() not in LICENSE_NAME_SET:
                continue  # nested license files are not the module's own text
            texts.append(rel)
    if not texts:
        missing_texts.append("%s@%s" % (name, version))
        continue
    plans.append({"name": name, "version": version, "zip": zip_path,
                  "h1": expected, "texts": texts})
if missing_zips or unbound_zips or h1_mismatches or missing_texts:
    details = []
    if missing_zips:
        details.append("module zips missing from cache: %s" % ", ".join(missing_zips))
    if unbound_zips:
        details.append("modules without a go.sum h1 entry: %s" % ", ".join(unbound_zips))
    if h1_mismatches:
        details.append("go.sum H1 mismatch for module zips: %s" % "; ".join(h1_mismatches))
    if missing_texts:
        details.append("no license text in module cache for: %s (owner routing required)"
                       % ", ".join(missing_texts))
    raise SystemExit("FAIL: bundle: unverified license inputs — " + "; ".join(details))

# Pass 2 — build the bundle in a reserved scratch dir
# delivered-inventory/tmp-bundle-* (excluded from the SHA256SUMS-FULL walk
# and removed by the stale-scratch sweep of the next run) and move it into
# place only after every write succeeded.
tmp_root = tempfile.mkdtemp(prefix="tmp-bundle-", dir=inv_dir)
proj_dir = os.path.join(tmp_root, "project")
mod_root = os.path.join(tmp_root, "modules")
os.makedirs(proj_dir)
os.makedirs(mod_root)

mod_receipts, file_entries = [], []
for plan in plans:
    name, version = plan["name"], plan["version"]
    # H1 re-verify: pass 1 hashed the zip at this path, but the path can be
    # swapped between the passes (write access to the module cache mid-run).
    # Re-open and re-hash BEFORE any write, then extract from the SAME open
    # handle — the receipt's zip_h1_verified=true must attest to the bytes
    # actually extracted, not to bytes a stale read once saw.
    try:
        zf = zipfile.ZipFile(plan["zip"])
    except zipfile.BadZipFile as e:
        raise SystemExit("FAIL: bundle: module zip unreadable during extraction (H1 re-verify): %s@%s: %s"
                         % (name, version, e))
    with zf:
        try:
            actual_h1 = h1_from_lines(zip_h1_lines(zf))
        except zipfile.BadZipFile as e:
            raise SystemExit("FAIL: bundle: module zip unreadable during extraction (H1 re-verify): %s@%s: %s"
                             % (name, version, e))
        if actual_h1 != plan["h1"]:
            raise SystemExit("FAIL: bundle: module zip changed between go.sum verification and extraction "
                             "(H1 re-verify): %s@%s (go.sum=%s cache=%s)"
                             % (name, version, plan["h1"], actual_h1))
        mod_dest = os.path.join(mod_root, name, version)
        os.makedirs(mod_dest)
        files_found = []
        prefix = "%s@%s/" % (name, version)
        for info in zf.infolist():
            if info.is_dir() or not info.filename.startswith(prefix):
                continue
            rel = info.filename[len(prefix):]
            if "/" in rel or rel.upper() not in LICENSE_NAME_SET:
                continue
            dest = os.path.join(mod_dest, rel)
            with open(dest, "wb") as out:
                out.write(zf.read(info.filename))
            # License texts are digest inputs (license-bundle manifest,
            # SHA256SUMS-FULL); pin the mode.
            os.chmod(dest, 0o644)
            files_found.append(rel)
    for rel in files_found:
        file_entries.append({"path": "modules/%s/%s/%s" % (name, version, rel),
                             "sha256": sha256_file(os.path.join(mod_dest, rel))})
    mod_receipts.append({"module": name, "version": version,
                         "go_sum_h1": plan["h1"], "zip_h1_verified": True,
                         "license_files": files_found,
                         "bundle_path": "license-bundle/modules/%s/%s" % (name, version)})

for fname in ("LICENSE", "LICENSING.md"):
    src = license_src if fname == "LICENSE" else os.path.join(source_tree, fname)
    if not os.path.isfile(src):
        continue  # LICENSING.md is optional; LICENSE existence was checked up front
    dest = os.path.join(proj_dir, fname)
    with open(src, "rb") as a, open(dest, "wb") as b:
        b.write(a.read())
    os.chmod(dest, 0o644)  # digest input, pin the mode
    file_entries.append({"path": "project/" + fname, "sha256": sha256_file(dest)})

full_doc = ["# THIRD-PARTY LICENSE TEXTS (FULL BUNDLE)", "",
            "> Generated by `scripts/release/assemble_bundle.sh` at %s (SOURCE_DATE_EPOCH)." % created_iso,
            "> Every module text was extracted from the go.sum-verified module cache zip.",
            "> Debian base package licenses are NOT collected (owner review area,",
            "> standards/license-compliance.md). Project license copies:", "",
            "- `project/LICENSE` sha256=%s" % sha256_file(os.path.join(proj_dir, "LICENSE")),
            "", "| module | version | license files |", "|---|---|---|"]
for r in mod_receipts:
    full_doc.append("| %s | %s | %s |" % (r["module"], r["version"], ", ".join(r["license_files"])))
full_doc_path = os.path.join(tmp_root, "THIRD-PARTY-LICENSES-FULL.md")
with open(full_doc_path, "w") as fh:
    fh.write("\n".join(full_doc) + "\n")
os.chmod(full_doc_path, 0o644)

bundle_manifest = {
    "schema": "yabanin.license-bundle/1",
    "source_date_epoch": sde, "created": created_iso,
    "source_commit": commit,
    "modules": mod_receipts,
    # Deterministic per-file receipts, sorted by path (never an os.walk of
    # the built tree: every entry comes from a verified extraction step, and
    # the full doc + manifest themselves are NOT members of files[]).
    "files": sorted(file_entries, key=lambda e: e["path"]),
    "full_doc_sha256": sha256_file(full_doc_path),
}
manifest_path = os.path.join(tmp_root, "license-bundle-manifest.json")
with open(manifest_path, "w") as fh:
    json.dump(bundle_manifest, fh, indent=2, sort_keys=True)
    fh.write("\n")
os.chmod(manifest_path, 0o644)

# Every write succeeded: move the verified bundle into its delivered path.
try:
    os.rename(tmp_root, bundle_root)
except OSError as e:
    shutil.rmtree(tmp_root, ignore_errors=True)
    raise SystemExit("FAIL: bundle: cannot move the verified bundle into place: %s" % e)
manifest_sha256 = sha256_file(os.path.join(bundle_root, "license-bundle-manifest.json"))
full_doc_sha256 = sha256_file(os.path.join(bundle_root, "THIRD-PARTY-LICENSES-FULL.md"))

# ------------------------------------------------------- 4. handoff manifest
# Refresh SHA256SUMS-FULL FIRST (this script is its maintainer): it must
# cover every payload and metadata asset INCLUDING the bundle outputs
# (normalized SBOMs, consolidated doc, license bundle, dependency map,
# coverage report) BEFORE the handoff reads it — otherwise the pre-signing
# sums are stale, which --verify correctly flags (a map written after an
# inventory run makes the old sums stale). Same format as
# delivered_inventory.sh Stage 5: "<sha256>  <relpath>", LC-sorted by path.
# Excluded: SHA256SUMS-FULL itself (cannot cover itself),
# sbom-handoff.json (written after; the signing stage signs it separately),
# the composition report signature-composition.json (produced AFTER the sums
# by verify_signature_composition.sh — a stale report left in the set by a
# prior composition run must never be baked into the refreshed signed set)
# and delivered-inventory/tmp- scratch files (interrupted runs; cleaned on
# the next assembly).
entries = []
for dirpath, _dirnames, filenames in os.walk(sdir):
    for fn in filenames:
        p = os.path.join(dirpath, fn)
        if os.path.islink(p) or not os.path.isfile(p):
            continue  # regular files only — the same rule delivered_inventory.sh
            # stage 5 applies (find -type f), so both SHA256SUMS-FULL writers
            # agree on linked assets and never sign a target through a link
        rel = os.path.relpath(p, sdir)
        if rel == "SHA256SUMS-FULL" or rel == os.path.join("delivered-inventory", "sbom-handoff.json") \
                or rel == os.path.join("delivered-inventory", "signature-composition.json") \
                or rel.startswith(os.path.join("delivered-inventory", "tmp-")):
            continue
        entries.append((rel, sha256_file(p)))
entries.sort(key=lambda e: e[0])
with open(full_path, "w") as fh:
    for rel, digest in entries:
        fh.write("%s  %s\n" % (digest, rel))

assets = []
with open(full_path) as fh:
    for line in fh:
        line = line.strip()
        if line:
            digest, name = line.split("  ", 1)
            assets.append({"path": name, "sha256": digest})
notice_bundle = {}
for rel in ("THIRD-PARTY-NOTICES.md", "NOTICE", "NOTICE-litellm.txt"):
    p = os.path.join(sdir, rel)
    if os.path.isfile(p):
        notice_bundle[rel] = sha256_file(p)

handoff = {
    "schema": "yabanin.sbom-handoff/1",
    "order": ["assets", "sha256sums", "sbom-subjects", "notice-bundles", "signatures"],
    "source_commit": commit, "source_date_epoch": sde, "created": created_iso,
    "roots": {"release_dir": sdir, "inventory_dir": inv_dir},
    "assets": assets,
    "sha256sums": {rel: sha256_file(os.path.join(sdir, rel))
                   for rel in ("SHA256SUMS", "SHA256SUMS-FULL")
                   if os.path.isfile(os.path.join(sdir, rel))},
    "sbom_subjects": receipt["subjects"],
    "consolidated_spdx": os.path.relpath(consolidated_path, inv_dir),
    "consolidated_spdx_sha256": sha256_file(consolidated_path),
    "notice_bundle": notice_bundle,
    "dependency_map": {"path": os.path.relpath(map_path, sdir),
                       "sha256": sha256_file(map_path),
                       "audit_source_sha256": map_meta.get("audit_source_sha256"),
                       "notice_provenance_ok": map_meta.get("notice_provenance_ok")},
    "license_bundle": {"root": os.path.relpath(bundle_root, inv_dir),
                       "manifest": "license-bundle/license-bundle-manifest.json",
                       "manifest_sha256": manifest_sha256,
                       "full_doc": "license-bundle/THIRD-PARTY-LICENSES-FULL.md",
                       "full_doc_sha256": full_doc_sha256,
                       "files": sorted(file_entries, key=lambda e: e["path"])},
    "sbom_normalization": {"format": "spdx", "date_source": "SOURCE_DATE_EPOCH",
                           "cdx": "per-subject CDX stays catalog-evidence (wall-clock syft stamps); the signing stage signs the normalized SPDX set"},
    "sha256sums_refreshed": "SHA256SUMS-FULL regenerated pre-handoff to cover bundle outputs (release-set artifact, format per delivered_inventory.sh stage 5); sbom-handoff.json is excluded and signed separately by the signing stage",
    "signatures": {"status": "pending (owner-gated signing stage)",
                   "instruction": "sign assets, then SHA256SUMS-FULL, then SBOM set, then notice bundles — in this order"},
}
with open(handoff_path, "w") as fh:
    json.dump(handoff, fh, indent=2, sort_keys=True)
    fh.write("\n")
os.chmod(handoff_path, 0o644)

print("bundle: subjects=%d normalized=%d consolidated=%s | modules=%d verified vs go.sum, license files bundled=%d | assets=%d | license-bundle files=%d"
      % (len(subjects), len(receipt["subjects"]), sha256_file(consolidated_path)[:12],
         len(mod_receipts), sum(len(r["license_files"]) for r in mod_receipts),
         len(assets), len(file_entries)))
PYEOF
[ "$VERIFY" = "1" ] || log "bundle handoff written: $INV/sbom-handoff.json"
