#!/usr/bin/env bash
# Runtime dependency map — release-gate substrate.
#
# Maps every runtime dependency family in the delivered bytes to
# version + license + provenance, cross-checking three independent sources:
#   * per-subject syft SPDX SBOMs produced by delivered_inventory.sh
#     (what is EMBEDDED in the delivered binaries/images/tarballs);
#   * the repository license audit (make licenses-report → audit.json),
#     the license source of truth (what is DECLARED for the source tree);
#   * the image layer file-class receipts (models/fonts/python absence
#     proofs recorded during the delivered_inventory.sh layer walk).
# Families: go (embedded modules), os (Debian base packages), npm-delivered
# (shipped npm tarballs), npm-build-only (audit scopes that never ship),
# python / models / fonts (receipts; empty unless layers prove otherwise).
#
# Honesty rules:
#   * a Go module cataloged in a binary but MISSING from the license audit
#     is an inconsistency — the map fails (audit must cover shipped bytes);
#   * Debian base package licenses are NOT fabricated locally: the map lists
#     packages + suite and marks the per-package license as an owner review
#     area (standards/license-compliance.md), never as "resolved";
#   * audit "review" statuses do not fail the map — they are listed as
#     owner review areas;
#   * the audit→NOTICE provenance chain (source_sha256) is cross-checked:
#     a NOTICE draft generated from a different audit is an inconsistency.
#
# Consumes delivered-inventory outputs; does not modify release artifacts,
# notice bundles, container images or CI workflows.
#
# Exit codes: 0 map consistent; 1 inconsistency (missing audit coverage,
# NOTICE provenance mismatch); 2 usage error.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

usage() {
    cat <<'USAGE'
usage: runtime_dependency_map.sh --release-dir DIR [--audit FILE] [--commit SHA]
                                 [--module PATH] [--out FILE] [--help]
  --release-dir DIR  release set with a delivered-inventory/ subdir
                     (delivered_inventory.sh output)
  --audit FILE       license audit JSON (default: artifacts/licenses/audit.json
                     resolved upward from --release-dir)
  --commit SHA       source commit recorded as provenance (default: recipe.json .git_commit)
  --module PATH      main Go module path (from go.mod `module` line), e.g.
                     github.com/reireirei/yabanin. Cataloged modules with an
                     UNKNOWN/(devel) version must be classifiable: without
                     --module they stay in audit_missing and fail the map.
                     Default: the `module` line of this repository's go.mod.
  --out FILE         output path (default:
                     <release-dir>/delivered-inventory/runtime-dependency-map.json)
Exit codes: 0 ok; 1 inconsistency; 2 usage error.
USAGE
}

die() { echo "FAIL: $*" >&2; exit 1; }
usage_die() { usage >&2; echo "FAIL: $*" >&2; exit 2; }
log() { echo "map: $*"; }

RELEASE_DIR=""
AUDIT=""
COMMIT=""
MODULE=""
OUT=""

while [ $# -gt 0 ]; do
    case "$1" in
        --release-dir) [ $# -ge 2 ] || usage_die "--release-dir requires a directory argument"; RELEASE_DIR="${2:-}"; shift 2 ;;
        --audit) [ $# -ge 2 ] || usage_die "--audit requires a file argument"; AUDIT="${2:-}"; shift 2 ;;
        --commit) [ $# -ge 2 ] || usage_die "--commit requires a SHA argument"; COMMIT="${2:-}"; shift 2 ;;
        --module) [ $# -ge 2 ] || usage_die "--module requires a path argument"; MODULE="${2:-}"; shift 2 ;;
        --out) [ $# -ge 2 ] || usage_die "--out requires a path argument"; OUT="${2:-}"; shift 2 ;;
        --help|-h) usage; exit 0 ;;
        *) usage_die "unknown argument: $1" ;;
    esac
done

[ -n "$RELEASE_DIR" ] || usage_die "--release-dir is required"
[ -d "$RELEASE_DIR" ] || die "release dir not found: $RELEASE_DIR"
RELEASE_DIR=$(cd "$RELEASE_DIR" && pwd -P)
INV="$RELEASE_DIR/delivered-inventory"
[ -f "$INV/SBOM-SUBJECTS.json" ] || die "delivered inventory not found under $INV (run delivered_inventory.sh first)"
command -v python3 > /dev/null 2>&1 || die "python3 is required"

if [ -z "$AUDIT" ]; then
    probe="$RELEASE_DIR"
    for _ in 1 2 3 4 5 6; do
        if [ -f "$probe/artifacts/licenses/audit.json" ]; then AUDIT="$probe/artifacts/licenses/audit.json"; break; fi
        probe=$(dirname "$probe")
    done
fi
[ -n "$AUDIT" ] || die "license audit not found (pass --audit artifacts/licenses/audit.json from a make licenses-report run)"
[ -f "$AUDIT" ] || die "license audit not found: $AUDIT"

if [ -z "$COMMIT" ] && [ -f "$RELEASE_DIR/recipe.json" ]; then
    COMMIT=$(python3 -c 'import json,sys
try:
    print(json.load(open(sys.argv[1])).get("git_commit") or "")
except Exception:
    pass' "$RELEASE_DIR/recipe.json")
fi
[ -n "$COMMIT" ] || die "source commit unknown (pass --commit or provide recipe.json with git_commit)"

# Main-module classification default: the go.mod `module` line of the
# repository this script ships with (the release recipe builds from it).
if [ -z "$MODULE" ] && [ -f "$ROOT/go.mod" ]; then
    MODULE=$(awk '/^module / { print $2; exit }' "$ROOT/go.mod")
fi

OUT="${OUT:-$INV/runtime-dependency-map.json}"
# The map is a digest input (SHA256SUMS-FULL, assemble handoff, gate): a
# pre-placed symlink at the output path would redirect it outside the
# release set — refuse before any write.
if [ -L "$OUT" ]; then
    die "refusing to write through a symlink: $OUT (remove the link and rerun)"
fi

# Toolchain pin for the stdlib classification label: the go directive of the
# same go.mod (a recorded pin, not a runtime probe — the map reads release
# inputs, never the local toolchain).
GO_PIN=$(awk '/^go / { print $2; exit }' "$ROOT/go.mod")
GO_PIN_LABEL=${GO_PIN:-"pinned by the build recipe"}

python3 - "$INV" "$AUDIT" "$COMMIT" "$OUT" "$MODULE" "$GO_PIN_LABEL" <<'PYEOF'
import json, os, sys

inv_dir, audit_path, commit, out_path, module_path, go_pin = sys.argv[1:7]
COMMIT_MODULE = [module_path] if module_path else []

def load(p):
    try:
        with open(p) as fh:
            return json.load(fh)
    except (OSError, ValueError) as e:
        raise SystemExit("FAIL: map: malformed/unreadable JSON %s: %s" % (p, e))

def purl_of(pkg):
    for r in pkg.get("externalRefs", []):
        loc = r.get("referenceLocator", "")
        if loc.startswith("pkg:"):
            return loc
    return ""

def spdx_packages(path):
    """Non-file packages from an SPDX doc, as {name, version, purl}."""
    doc = load(path)
    out = []
    for p in doc.get("packages", []):
        spdxid = p.get("SPDXID", "")
        if spdxid.startswith("SPDXRef-File"):
            continue
        out.append({"name": p.get("name", ""),
                    "version": p.get("versionInfo", ""),
                    "purl": purl_of(p)})
    return out

subjects = load(os.path.join(inv_dir, "SBOM-SUBJECTS.json"))
# Shape guards: a malformed subjects doc must fail with a named refusal —
# never a bare traceback — and never write a map.
if not isinstance(subjects, dict) or not isinstance(subjects.get("subjects"), list):
    raise SystemExit("FAIL: map: SBOM-SUBJECTS.json carries no usable subjects array "
                     "(rerun delivered_inventory.sh to regenerate it)")
if not all(isinstance(s, dict) and isinstance(s.get("kind"), str)
           and isinstance(s.get("subject"), str) and isinstance(s.get("sbom_spdx"), str)
           for s in subjects["subjects"]):
    raise SystemExit("FAIL: map: SBOM-SUBJECTS.json subjects must be objects with "
                     "string kind/subject/sbom_spdx (rerun delivered_inventory.sh to regenerate it)")
binaries = [s for s in subjects["subjects"] if s["kind"] == "binary"]
images = [s for s in subjects["subjects"] if s["kind"] == "image"]
npmtars = [s for s in subjects["subjects"] if s["kind"] == "npm-tarball"]
for s in binaries + images + npmtars:
    if not os.path.isfile(os.path.join(inv_dir, s["sbom_spdx"])):
        raise SystemExit("FAIL: map: SBOM missing for subject %s: %s" % (s["subject"], s["sbom_spdx"]))

# ---------------------------------------------------------------- go family
audit = load(audit_path)
# Same named-refusal rule for the audit input.
if not isinstance(audit, dict) or not isinstance(audit.get("inventory"), list):
    raise SystemExit("FAIL: map: license audit carries no inventory list "
                     "(regenerate with make licenses-report)")
rows = audit["inventory"]
if not all(isinstance(r, dict) for r in rows):
    raise SystemExit("FAIL: map: license audit inventory rows must be objects "
                     "(regenerate with make licenses-report)")
audit_go = {}   # name@version -> {license, status}
for r in rows:
    if r.get("scope") != ".":
        continue
    dep = r.get("dependency", "")
    if "@" in dep:
        name, ver = dep.rsplit("@", 1)
        audit_go.setdefault("%s@%s" % (name, ver), {"license": r.get("license", ""),
                                                    "status": r.get("status", "")})
go_catalog = {}
for s in binaries:
    for p in spdx_packages(os.path.join(inv_dir, s["sbom_spdx"])):
        if p["purl"].startswith("pkg:golang/"):
            go_catalog.setdefault("%s@%s" % (p["name"], p["version"]), []).append((s, p))
go_packages, audit_missing, review, self_and_toolchain = [], [], [], []
# syft catalogs the main module and the Go toolchain stdlib alongside real
# third-party modules. Neither is a license-audit dependency row: the main
# module is project code (source_sha256 provenance), stdlib is the pinned
# toolchain. They are listed explicitly — classification, not a silent pass;
# any OTHER module missing from the audit still fails the map.
SELF_AND_TOOLCHAIN = ("stdlib",)
main_module = module_path or ""
for key in sorted(go_catalog):
    name, version = key.split("@", 1)
    entry = {"name": name, "version": version,
             "provenance": "go module build info embedded in %s" % ", ".join(
                 sorted(s["subject"] for s, p in go_catalog[key])),
             "source_provenance": "go.mod@%s" % commit}
    if main_module and name == main_module:
        entry.update({"license": "project-owned (Apache-2.0 core per LICENSING.md)",
                      "classification": "main-module (project code, not a third-party dependency)"})
        self_and_toolchain.append(entry)
        continue
    if name in SELF_AND_TOOLCHAIN:
        entry.update({"license": "Go toolchain (BSD-style license, go%s pinned by go.mod / the build recipe)" % go_pin,
                      "classification": "toolchain-stdlib (pinned by the build recipe, not a module dependency)"})
        self_and_toolchain.append(entry)
        continue
    hit = audit_go.get(key)
    if hit:
        entry["license"] = hit["license"]
        entry["audit_status"] = hit["status"]
        if hit["status"] != "allowed":
            review.append({"family": "go", "dependency": key, "status": hit["status"]})
        go_packages.append(entry)
    else:
        audit_missing.append(key)
audit_go_only = sorted(set(audit_go) - set(go_catalog))

# ---------------------------------------------------------------- os family
os_packages = []
for s in images:
    for p in spdx_packages(os.path.join(inv_dir, s["sbom_spdx"])):
        if p["purl"].startswith("pkg:deb/"):
            os_packages.append({"name": p["name"], "version": p["version"],
                                "license": None,
                                "license_source": "debian/copyright — owner review area (standards/license-compliance.md)",
                                "review_required": True,
                                "provenance": "suite label taken from the release image build recipe; "
                                              "the delivered base distribution itself is unverified from image bytes",
                                "image_subject": s["subject"]})
seen = set()
os_packages = [p for p in os_packages
               if not ((p["name"], p["version"], p["image_subject"]) in seen
                       or seen.add((p["name"], p["version"], p["image_subject"])))]
os_packages.sort(key=lambda p: (p["name"], p["version"], p["image_subject"]))

# ------------------------------------------------------------ npm delivered
npm_family = {"packages": [], "bundled_dependencies": [], "peer_dependencies_declared": [],
              "provenance": "delivered npm tarballs@%s" % commit}
for s in npmtars:
    for p in spdx_packages(os.path.join(inv_dir, s["sbom_spdx"])):
        # skip syft's directory-source artifact (path-derived name, no
        # manifest); keep manifest-backed npm packages only
        if not p["purl"].startswith("pkg:npm/") or p["name"].startswith("/"):
            continue
        npm_family["packages"].append({"name": p["name"], "version": p["version"],
                                       "subject": s["subject"]})

npm_build_only = {}
for r in rows:
    scope = r.get("scope", "")
    if scope.endswith("package-lock.json") or scope == "package-lock.json":
        npm_build_only[scope] = npm_build_only.get(scope, 0) + 1

# ------------------------------------------- python / models / fonts receipts
cache = load(os.path.join(inv_dir, "cache-scan.json"))
receipt_families = {}
for img in cache["images"]:
    for cls, entry in sorted(img.get("file_class_receipts", {}).items()):
        fam = receipt_families.setdefault(cls, {"count": 0, "examples": [], "images": []})
        fam["count"] += entry.get("count", 0)
        fam["images"].append(img.get("config_sha256", "?"))
        for ex in entry.get("examples", []):
            if len(fam["examples"]) < 100:
                fam["examples"].append(ex)
for cls in ("python", "models", "fonts"):
    receipt_families.setdefault(cls, {"count": 0, "examples": [], "images": []})

# --------------------------------------------------------- NOTICE provenance
# Strict chain: the audit must record a source_sha256 (binding its rows to a
# reviewed source state) and the delivered THIRD-PARTY-NOTICES.md must carry
# the same value. An absent notice or an unbound audit is a hard failure, not
# a null pass — a map without provenance must never exist.
audit_sha = audit.get("source_sha256", "")
if not isinstance(audit_sha, str) or not audit_sha:
    raise SystemExit("FAIL: map: license audit %s records no source_sha256 "
                     "— the audit cannot be bound to reviewed sources" % audit_path)
notice_path = os.path.join(inv_dir, "..", "THIRD-PARTY-NOTICES.md")
if not os.path.isfile(notice_path):
    raise SystemExit("FAIL: map: THIRD-PARTY-NOTICES.md missing from the "
                     "release set — NOTICE provenance cannot be checked "
                     "against the license audit")
with open(notice_path, "rb") as fh:
    notice_ok = audit_sha.encode() in fh.read()

# --------------------------------------------------------------------- map
inconsistent = bool(audit_missing)
if not notice_ok:
    inconsistent = True

map_doc = {
    "metadata": {
        "tool": "runtime_dependency_map.sh",
        "source_commit": commit,
        "main_module": module_path or None,
        "audit": os.path.relpath(audit_path, inv_dir),
        "audit_source_sha256": audit_sha,
        "notice_provenance_ok": notice_ok,
        "generated_epoch": subjects.get("metadata", {}).get("generated_epoch"),
    },
    "families": {
        "go": {"packages": go_packages,
               "self_and_toolchain": self_and_toolchain,
               "cataloged": len(go_catalog),
               "audit_rows_scope_dot": len(audit_go),
               "audit_only_not_embedded": audit_go_only,
               "audit_missing": audit_missing},
        "os": {"packages": os_packages,
               "suite": "unverified (the base distribution label cannot be proven from delivered image bytes)",
               "license_resolution": "owner review area — per-package Debian licenses are not fabricated by this tool"},
        "npm-delivered": npm_family,
        "npm-build-only": {"audit_rows_by_scope": npm_build_only,
                           "note": "package-lock audit scopes never ship in delivered bytes (dev/build dependency closures)"},
        "file-class-receipts": receipt_families,
    },
    "owner_review_areas": {"audit_status_not_allowed": review,
                           "os_package_licenses": [p["name"] for p in os_packages],
                           "policy": "permissive-only (standards/license-compliance.md); review statuses are owner decisions"},
    "ok": not inconsistent,
}
with open(out_path, "w") as fh:
    json.dump(map_doc, fh, indent=2, sort_keys=True)
    fh.write("\n")
# The map is a digest input (SHA256SUMS-FULL, assemble handoff, gate);
# pin its mode instead of inheriting the process umask.
os.chmod(out_path, 0o644)

print("map: go cataloged=%d audit_missing=%d audit_only=%d | os=%d | npm delivered=%d | review statuses=%d | notice_provenance=%s"
      % (len(go_catalog), len(audit_missing), len(audit_go_only), len(os_packages),
         len(npm_family["packages"]), len(review), notice_ok))
if inconsistent:
    raise SystemExit("FAIL: map: runtime dependency map inconsistent "
                     "(audit_missing=%s notice_provenance_ok=%s)" % (audit_missing, notice_ok))
PYEOF
log "runtime dependency map written: $OUT"
