#!/usr/bin/env bash
# Release gate check — N17-P03-T05 (negative scenario).
#
# One command in which an unverified or missing mandatory asset BLOCKS:
#   * every mandatory asset exists (recipe targets, SHA256SUMS(-FULL),
#     notice bundle, SBOM subjects, dependency map, consolidated SPDX,
#     normalized SBOM set, license bundle, handoff);
#   * every SHA256SUMS-FULL entry matches the bytes on disk and covers all
#     mandatory assets (stale sums, missing asset -> BLOCK);
#   * every SBOM subject binds to its delivered bytes (stale/foreign SBOM,
#     swapped payload -> BLOCK);
#   * every image subject binds to an asset-inventory record whose layers
#     are all diff_id-verified — a source-only scan has no such layer
#     records and cannot pass as a docker-layer proof (-> BLOCK);
#   * the inventory generator is syft with buildinfo_is_full_sbom=false and
#     source_only_scan_is_layer_proof=false — the `go version -m` buildinfo
#     fallback is NOT a full SBOM (-> BLOCK);
#   * NOTICE/THIRD-PARTY-NOTICES/NOTICE-litellm digests recorded in the
#     handoff match the bytes on disk (swapped NOTICE -> BLOCK);
#   * coverage-report ok=true, missing_from_disk=0, digest_drift=0;
#   * the runtime dependency map is a clean verdict (ok=true, NOTICE
#     provenance proven, no audit coverage gaps) AND its audit_source_sha256
#     actually appears in THIRD-PARTY-NOTICES.md — a map that self-reports a
#     provenance the notice bytes do not carry is forged (-> BLOCK);
#   * the inventory generator was BYTE-verified against the repository syft
#     pin (generator_pin_digest_verified=binary-sha256; a version match
#     alone is not a byte proof -> BLOCK);
#   * the handoff binds the dependency map and every license-bundle file —
#     a bundle file the handoff does not list -> BLOCK;
#   * handoff self-consistency: consolidated SPDX + license-bundle manifest
#     digests match.
#
# The violation list is printed in full; nothing is hidden or retried.
# Exit codes: 0 gate green; 1 BLOCK (violations listed); 2 usage error.

set -euo pipefail

usage() {
    cat <<'USAGE'
usage: release_gate_check.sh --release-dir DIR
  --release-dir DIR  release set with a delivered-inventory/ subdir
Exit codes: 0 ok; 1 BLOCK; 2 usage error.
USAGE
}

die() { echo "FAIL: gate: $*" >&2; exit 1; }
# F-E (T11 review): the usage text promises exit 2 for usage errors;
# argument-parse failures print the usage and exit 2 (file/dir
# existence checks downstream remain invariant failures, exit 1).
usage_die() { usage >&2; echo "FAIL: gate: $*" >&2; exit 2; }

RELEASE_DIR=""
while [ $# -gt 0 ]; do
    case "$1" in
        --release-dir) [ $# -ge 2 ] || usage_die "--release-dir requires a directory argument"; RELEASE_DIR="${2:-}"; shift 2 ;;
        --help|-h) usage; exit 0 ;;
        *) usage_die "unknown argument: $1" ;;
    esac
done
[ -n "$RELEASE_DIR" ] || usage_die "--release-dir is required"
[ -d "$RELEASE_DIR" ] || die "release dir not found: $RELEASE_DIR"
command -v python3 > /dev/null 2>&1 || die "python3 is required"

python3 - "$(cd "$RELEASE_DIR" && pwd -P)" <<'PYEOF'
import hashlib, json, os, sys

release = sys.argv[1]
inv = os.path.join(release, "delivered-inventory")
violations = []

def fsha(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()

def load(p):
    # Boundary teeth (T07): malformed/unreadable JSON is a hard stop naming
    # the file — never a bare traceback that hides which binding failed.
    try:
        with open(p) as fh:
            return json.load(fh)
    except (OSError, ValueError) as e:
        raise SystemExit("FAIL: gate: malformed/unreadable JSON %s: %s" % (p, e))

# ------------------------------------------------- mandatory assets exist
targets = []
if os.path.isfile(os.path.join(release, "recipe.json")):
    raw_targets = load(os.path.join(release, "recipe.json")).get("targets", [])
    if not isinstance(raw_targets, list) or any(not isinstance(t, str) for t in raw_targets):
        raise SystemExit("FAIL: gate: recipe.json targets must be a list of strings")
    targets = [t.split("=", 1)[0] for t in raw_targets]
    # Boundary tooth (T07): a recipe that declares no targets means the
    # payload list is empty — the gate would silently verify only the
    # fixed mandatory set and let a zero-payload release through as GREEN.
    if not targets:
        violations.append("recipe.json declares no targets (payload list empty)")
mandate = (targets or ["yabanin"]) + [
    "SHA256SUMS", "SHA256SUMS-FULL", "THIRD-PARTY-NOTICES.md",
    "delivered-inventory/SBOM-SUBJECTS.json",
    "delivered-inventory/asset-inventory.json",
    "delivered-inventory/cache-scan.json",
    "delivered-inventory/coverage-report.json",
    "delivered-inventory/runtime-dependency-map.json",
    "delivered-inventory/sbom-normalized",
    "delivered-inventory/sbom-normalization-receipt.json",
    "delivered-inventory/sbom-delivered-consolidated.spdx.json",
    "delivered-inventory/license-bundle/THIRD-PARTY-LICENSES-FULL.md",
    "delivered-inventory/license-bundle/license-bundle-manifest.json",
    "delivered-inventory/sbom-handoff.json"]
gateways = {"yabanin", "yabanin-gateway"}
profiles = {}
if gateways.intersection(mandate) or any(os.path.lexists(os.path.join(release, g)) for g in gateways):
    for parent in ("packs", "packs/residency", "packs/verticals", "packs/emissions"):
        if os.path.islink(os.path.join(release, parent)):
            violations.append("linked gateway pack directory: %s" % parent)
    profiles = {
        "packs/residency/sg_pdpa_mas.json": "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b",
        "packs/residency/in_dpdp_rbi.json": "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076",
        "packs/residency/id_pdp.json": "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac",
        "packs/residency/jp_appi.json": "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e",
        "packs/verticals/carbon_brsr.json": "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012",
        "packs/verticals/defense_itar.json": "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29",
        "packs/verticals/education_ferpa.json": "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612",
        "packs/verticals/finance_rbi.json": "08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f",
        "packs/verticals/halal_bpjph.json": "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3",
        "packs/verticals/healthcare_phi.json": "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767",
        "packs/verticals/legal_privilege.json": "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424",
        "packs/emissions/emission_factors_synthetic.json": "098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99",
    }
    mandate.extend(profiles)
    for rel in ["SHA256SUMS", "SHA256SUMS-FULL", *profiles]:
        path = os.path.join(release, rel)
        if os.path.islink(path) or not os.path.isfile(path):
            violations.append("expected regular file: %s" % rel)
for rel in mandate:
    if not os.path.exists(os.path.join(release, rel)):
        violations.append("missing mandatory asset: %s" % rel)
if violations:
    print("gate: BLOCK")
    for v in violations:
        print("  " + v)
    raise SystemExit(1)

if profiles:
    with open(os.path.join(release, "SHA256SUMS")) as fh:
        lines = fh.read().splitlines()
    for rel, pin in profiles.items():
        entries = [line[:64] for line in lines if line[64:] in ("  " + rel, " *" + rel)]
        if entries != [pin] or fsha(os.path.join(release, rel)) != pin:
            violations.append("expected a pinned profile and one matching SHA256SUMS entry: %s" % rel)

# ------------------------------------------------------ SHA256SUMS-FULL
full = {}
# Boundary teeth (T07): same signed-sums parsing rules as the composition
# verifier — duplicates are ambiguous, malformed lines mean hand-edited or
# truncated sums, entries outside the release set do not describe this tree.
for lineno, line in enumerate(open(os.path.join(release, "SHA256SUMS-FULL")), 1):
    line = line.rstrip("\r\n")
    if not line:
        continue
    if "  " not in line:
        violations.append("malformed SHA256SUMS-FULL line %d (expected "
                          "'<sha256>  <path>' with a two-space separator): %s"
                          % (lineno, line[:80]))
        continue
    digest, name = line.split("  ", 1)
    norm = os.path.normpath(name)
    if os.path.isabs(norm) or norm == ".." or norm.startswith("../"):
        violations.append("SHA256SUMS-FULL entry outside the release set: %s" % name)
        continue
    if name in full:
        violations.append("duplicate SHA256SUMS-FULL entry: %s (the signed sums "
                          "must be unambiguous)" % name)
        continue
    full[name] = digest
# sbom-handoff.json is deliberately NOT in SHA256SUMS-FULL (the bundle
# refresh excludes it): N17-P04 signs the handoff itself, per the packet
# order assets -> SHA256SUMS -> signatures/bundles.
for rel in mandate:
    if rel in ("SHA256SUMS-FULL", "delivered-inventory/sbom-handoff.json"):
        continue
    if os.path.isdir(os.path.join(release, rel)):
        under = [os.path.join(dp, f) for dp, _, fns in os.walk(os.path.join(release, rel))
                 for f in fns]
        for p in under:
            if os.path.relpath(p, release) not in full:
                violations.append("file under mandatory dir NOT covered by SHA256SUMS-FULL: %s"
                                  % os.path.relpath(p, release))
    elif rel not in full:
        violations.append("mandatory asset NOT covered by SHA256SUMS-FULL: %s" % rel)
for name, digest in sorted(full.items()):
    p = os.path.join(release, name)
    if not os.path.isfile(p):
        violations.append("SHA256SUMS-FULL covers missing file: %s" % name)
    elif fsha(p) != digest:
        violations.append("SHA256SUMS-FULL digest drift: %s" % name)

# --------------------------------------------------------- subject binds
subjects = load(os.path.join(inv, "SBOM-SUBJECTS.json"))
# Boundary teeth (T07): a missing subjects array or an empty inventory or an
# unbound recipe target means the SBOM does not actually describe the
# payload — all must BLOCK.
subject_list = subjects.get("subjects", [])
if "subjects" not in subjects:
    violations.append("SBOM-SUBJECTS.json has no subjects array")
elif not isinstance(subject_list, list):
    violations.append("SBOM-SUBJECTS.json subjects is not a list")
    subject_list = []
if not subject_list:
    violations.append("SBOM-SUBJECTS.json binds no subjects (empty inventory)")
meta = subjects.get("metadata", {})
if not isinstance(meta, dict):
    violations.append("SBOM-SUBJECTS.json metadata is not an object")
    meta = {}
if targets:
    subject_names = {s["subject"] for s in subject_list}
    for t in targets:
        if t not in subject_names:
            violations.append("recipe target has no SBOM subject binding: %s" % t)
if meta.get("generator") != "syft":
    violations.append("SBOM generator is %r, not syft — buildinfo fallback is NOT a full SBOM"
                      % meta.get("generator"))
if meta.get("buildinfo_is_full_sbom") is not False:
    violations.append("buildinfo_is_full_sbom must be explicitly false")
if meta.get("source_only_scan_is_layer_proof") is not False:
    violations.append("source_only_scan_is_layer_proof must be explicitly false")
if meta.get("generator_pin_digest_verified") != "binary-sha256":
    violations.append("inventory generator was not byte-verified against the repository syft pin "
                      "(generator_pin_digest_verified=%r; need \"binary-sha256\" — a version "
                      "match alone is not a byte proof)" % (meta.get("generator_pin_digest_verified"),))
for s in subject_list:
    ref = s["reference"]
    if not os.path.isfile(ref) or fsha(ref) != s["subject_sha256"]:
        violations.append("subject bytes drifted/foreign: %s" % s["subject"])
    for key in ("sbom_spdx", "sbom_cdx"):
        p = os.path.join(inv, s[key])
        if not os.path.isfile(p) or fsha(p) != s[key + "_sha256"]:
            violations.append("stale/foreign SBOM for subject %s: %s" % (s["subject"], s[key]))

# ---------------------------------------------------- image layer proof
img_records = {}
for rec in load(os.path.join(inv, "asset-inventory.json")).get("images", []):
    # Attestation manifests legitimately carry zero layers (unknown/unknown
    # platform); a layer proof requires ANY payload image whose layers are
    # ALL diff_id-verified against the config. An empty set proves nothing.
    img_records[rec.get("tar")] = any(
        bool(i.get("layers"))
        and all(l.get("diff_id_match") for l in i.get("layers", []))
        for i in rec.get("images", []))
for s in subject_list:
    if s["kind"] == "image" and not img_records.get(s["reference"]):
        violations.append("no image-layer proof: subject %s has no diff_id-verified layer "
                          "record (a source-only scan cannot pass as a docker-layer proof)"
                          % s["subject"])

# ------------------------------------------------------ coverage report
cov = load(os.path.join(inv, "coverage-report.json"))
if not cov.get("ok"):
    violations.append("coverage report not ok")
if cov.get("missing_from_disk"):
    violations.append("coverage missing assets: %s" % cov["missing_from_disk"])
if cov.get("digest_drift"):
    violations.append("coverage digest drift: %s" % cov["digest_drift"])

# ------------------------------------------------ dependency map verdict
map_doc = load(os.path.join(inv, "runtime-dependency-map.json"))
# Shape guards: a malformed map must fail as a NAMED violation — never a
# bare traceback that hides which binding refused.
if not isinstance(map_doc, dict):
    violations.append("runtime dependency map is not a JSON object (got %s)" % type(map_doc).__name__)
    map_doc = {}
map_meta = map_doc.get("metadata")
if not isinstance(map_meta, dict):
    map_meta = {}
families = map_doc.get("families")
if not isinstance(families, dict) or not isinstance(families.get("go"), dict):
    violations.append("runtime dependency map families.go is not an object (got %s)"
                      % type(families if not isinstance(families, dict) else families.get("go")).__name__)
    go_family = {}
else:
    go_family = families["go"]
# A map that refused itself, that could not prove NOTICE provenance or that
# has audit coverage gaps must never gate a release.
if map_doc.get("ok") is not True:
    violations.append("runtime dependency map is not ok (ok=%r) — a refused map cannot gate a release"
                      % (map_doc.get("ok"),))
if map_meta.get("notice_provenance_ok") is not True:
    violations.append("dependency map NOTICE provenance not proven (notice_provenance_ok=%r)"
                      % (map_meta.get("notice_provenance_ok"),))
if go_family.get("audit_missing") != []:
    violations.append("dependency map audit coverage gaps: %r" % (go_family.get("audit_missing"),))
audit_sha = map_meta.get("audit_source_sha256")
if not isinstance(audit_sha, str) or not audit_sha:
    violations.append("dependency map records no audit_source_sha256 (license audit unbound to sources)")
else:
    # Forged self-report guard: the map claims NOTICE provenance itself; the
    # claim counts only if the audit digest is actually IN the notice bytes.
    with open(os.path.join(release, "THIRD-PARTY-NOTICES.md"), "rb") as fh:
        if audit_sha.encode() not in fh.read():
            violations.append("audit_source_sha256 absent from THIRD-PARTY-NOTICES.md — the map's "
                              "NOTICE provenance claim is forged or stale")

# --------------------------------------------------- handoff + notice swap
h = load(os.path.join(inv, "sbom-handoff.json"))
for rel, digest in sorted(h.get("notice_bundle", {}).items()):
    p = os.path.join(release, rel)
    if not os.path.isfile(p):
        violations.append("notice bundle asset missing: %s" % rel)
    elif fsha(p) != digest:
        violations.append("swapped/altered NOTICE: %s (handoff digest mismatch)" % rel)
cpath = os.path.join(inv, h.get("consolidated_spdx",
                                "sbom-delivered-consolidated.spdx.json"))
if not os.path.isfile(cpath) or fsha(cpath) != h.get("consolidated_spdx_sha256"):
    violations.append("consolidated SPDX digest mismatch")
dm = h.get("dependency_map")
map_rel = "delivered-inventory/runtime-dependency-map.json"
if not isinstance(dm, dict):
    violations.append("handoff carries no dependency_map binding (assemble_bundle.sh writes it)")
else:
    dm_path = os.path.join(release, dm.get("path", map_rel))
    if dm.get("path") != map_rel or not os.path.isfile(dm_path) or fsha(dm_path) != dm.get("sha256"):
        violations.append("handoff dependency_map path/digest mismatch: %r" % (dm.get("path"),))
    if dm.get("audit_source_sha256") != audit_sha:
        violations.append("handoff dependency_map audit_source_sha256 does not match the map")
    if dm.get("notice_provenance_ok") is not True:
        violations.append("handoff dependency_map notice_provenance_ok is not true")
lb = h.get("license_bundle", {})
bundle_root_rel = lb.get("root", "license-bundle")
mpath = os.path.join(inv, bundle_root_rel, "license-bundle-manifest.json")
if not os.path.isfile(mpath) or fsha(mpath) != lb.get("manifest_sha256"):
    violations.append("license bundle manifest digest mismatch")
full_doc_rel = lb.get("full_doc", os.path.join(bundle_root_rel, "THIRD-PARTY-LICENSES-FULL.md"))
full_doc_path = os.path.join(inv, full_doc_rel)
if not os.path.isfile(full_doc_path) or fsha(full_doc_path) != lb.get("full_doc_sha256"):
    violations.append("license bundle full-doc digest mismatch")
bundle_files = lb.get("files")
if not isinstance(bundle_files, list) or not bundle_files:
    violations.append("handoff license bundle records no per-file list")
else:
    # Every bundle byte must be handoff-listed and byte-verified, and the
    # bundle on disk must contain NOTHING beyond the verified set — a file
    # added after assembly cannot ride into the signing stage.
    verified = {os.path.normpath(full_doc_rel), os.path.normpath(
        os.path.join(bundle_root_rel, "license-bundle-manifest.json"))}
    for f in bundle_files:
        if not isinstance(f, dict) or "path" not in f or "sha256" not in f:
            violations.append("handoff license bundle file entry malformed: %r" % (f,))
            continue
        fp = os.path.join(inv, bundle_root_rel, f["path"])
        if not os.path.isfile(fp) or fsha(fp) != f["sha256"]:
            violations.append("license bundle file drift: %s" % f["path"])
        verified.add(os.path.normpath(os.path.join(bundle_root_rel, f["path"])))
    for dirpath, _dirnames, filenames in os.walk(os.path.join(inv, bundle_root_rel)):
        for fn in filenames:
            rel = os.path.relpath(os.path.join(dirpath, fn), inv)
            if os.path.normpath(rel) not in verified:
                violations.append("license bundle contains an unlisted file: %s" % rel)

# ----------------------------------------- produced-set walks + top allowlist
# The same rule the license-bundle walk applies, extended to every produced
# inventory directory: each is bound to its LIST (the subject docs / the
# handoff), not merely to SHA256SUMS-FULL coverage — a digest-covered but
# unlisted file must refuse, and a symlinked entry must refuse even when
# coverage hashes through the link to matching bytes.
def walk_bound(dir_rel, bound, label):
    base = os.path.join(inv, dir_rel)
    if not os.path.isdir(base):
        return  # absent produced dirs are named by the mandatory-asset checks
    for dirpath, dirnames, filenames in os.walk(base):
        for name in dirnames:
            if os.path.islink(os.path.join(dirpath, name)):
                violations.append("produced inventory dir contains a symlinked entry: %s"
                                  % os.path.relpath(os.path.join(dirpath, name), inv))
        for name in filenames:
            p = os.path.join(dirpath, name)
            if os.path.islink(p):
                violations.append("produced inventory dir contains a symlinked entry: %s"
                                  % os.path.relpath(p, inv))
            rel = os.path.relpath(p, inv)
            if os.path.normpath(rel) not in bound:
                violations.append("%s contains an unlisted file: %s" % (label, rel))

sbom_bound = set()
for s in subject_list:
    for key in ("sbom_spdx", "sbom_cdx"):
        if isinstance(s.get(key), str):
            sbom_bound.add(os.path.normpath(s[key]))
walk_bound("sbom", sbom_bound, "sbom dir")

handoff_subjects = h.get("sbom_subjects")
normalized_bound = set()
if isinstance(handoff_subjects, list):
    for s in handoff_subjects:
        if isinstance(s, dict) and isinstance(s.get("sbom_spdx_normalized"), str):
            normalized_bound.add(os.path.normpath(s["sbom_spdx_normalized"]))
walk_bound("sbom-normalized", normalized_bound, "normalized sbom set")

# delivered-inventory/ itself carries no entry outside the documented set:
# the three produced dirs plus the fixed metadata docs. An interrupted-run
# tmp-* scratch entry, a smuggled payload or any foreign file refuses here.
produced_dirs = {"sbom", "sbom-normalized", "license-bundle"}
produced_files = {
    "SBOM-SUBJECTS.json", "asset-inventory.json", "cache-scan.json",
    "coverage-report.json", "runtime-dependency-map.json",
    "sbom-normalization-receipt.json", "sbom-delivered-consolidated.spdx.json",
    "sbom-handoff.json", "signature-composition.json",
}
for entry in sorted(os.listdir(inv)):
    p = os.path.join(inv, entry)
    if os.path.islink(p):
        violations.append("delivered inventory contains a symlinked entry: %s" % entry)
    elif os.path.isdir(p):
        if entry not in produced_dirs:
            violations.append("delivered inventory contains an unlisted entry: %s" % entry)
    elif entry not in produced_files:
        violations.append("delivered inventory contains an unlisted entry: %s" % entry)

if violations:
    print("gate: BLOCK")
    for v in violations:
        print("  " + v)
    raise SystemExit(1)
img_subj = sum(1 for s in subject_list if s["kind"] == "image")
print("gate: GREEN — %d mandatory assets verified, %d SHA256SUMS-FULL entries match, "
      "%d SBOM subjects bound, %d image %s layer-proven, coverage ok, notices bound"
      % (len(mandate), len(full), len(subject_list), img_subj,
         "subject" if img_subj == 1 else "subjects"))
PYEOF
