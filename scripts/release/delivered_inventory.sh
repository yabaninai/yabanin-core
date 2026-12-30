#!/usr/bin/env bash
# Delivered bytes inventory — substrate for release_gate_check.sh.
#
# Walks the actually-delivered bytes: release-set payload binaries + metadata
# assets (as listed by SHA256SUMS from release-artifacts.sh), runtime OCI image
# archives produced outside this tool (docker save / OCI layout tars), and
# delivered npm tarballs. For every subject it records the exact digest,
# generates per-subject SPDX and CycloneDX SBOMs with syft, binds SBOM digests
# to subject digests (SBOM-SUBJECTS.json), asserts SHA256SUMS-FULL coverage of
# every payload and metadata asset BEFORE signing, and reports image-layer
# cache-path hits.
#
# Honesty rules:
#   * the `go version -m` buildinfo fallback is NOT a full SBOM — without syft
#     this tool fails loud instead of substituting a partial inventory;
#   * a source tree scan is not an image-layer proof — images are inventoried
#     from their OCI save archives only (config/manifest/layer digests);
#   * every tar layer is diff_id-verified against its image config; a config
#     that is missing or lists fewer diff_ids than tar layers fails the run;
#   * stale or foreign SBOM subjects are detected: `--verify` re-checks an
#     existing inventory against the current bytes and fails on any drift;
#   * no signing happens here — signatures are attached downstream and remain
#     owner-gated for production.
#
# Determinism: inherits SOURCE_DATE_EPOCH (syft honors it for SPDX
# creationInfo via normalization below); asset-inventory.json/SBOM-SUBJECTS.json
# carry an explicit generated_epoch instead of wall-clock time when SDE is set.
# syft embeds a wall-clock creation timestamp, a random SPDX documentNamespace /
# CycloneDX serialNumber and random bom-ref tokens on every invocation; the
# emitted SBOMs are normalized so reruns of the same release set converge
# byte-for-byte (every cataloged package fact is untouched).
#
# Scanner pin: the repository pins one syft version AND its per-platform
# binary bytes in scripts/quality/tests/syft_provision.py (SYFT_PIN +
# SYFT_BINARY_SHA256). A scanner whose version or BYTES differ from that pin
# is refused unless RELEASE_SYFT_ALLOW_UNPINNED is set — the override, the
# pin facts and the actual scanner version + sha256 are recorded in
# SBOM-SUBJECTS.json metadata (generator_pin_digest_verified), and the
# release gate refuses inventories whose generator was not byte-verified.
#
# This script consumes release-artifacts.sh / notice_bundle.sh outputs and
# never modifies release-artifacts.sh behavior, container images or CI
# workflows. The legacy SHA256SUMS delta (metadata assets it does not list)
# is REPORTED in coverage-report.json, not silently patched.
#
# Exit codes: 0 ok; 1 inventory/coverage/verification failure; 2 usage error.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

usage() {
    cat <<'USAGE'
usage: delivered_inventory.sh --release-dir DIR [--image-tar FILE] [--npm-tarball FILE]
                              [--out-dir DIR] [--verify] [--help]
  --release-dir DIR    release set produced by release-artifacts.sh
                       (requires SHA256SUMS; recipe.json recommended)
  --image-tar FILE     docker-save / OCI layout archive of a delivered image
                       (repeatable; at least one tar layer is required for an
                       image subject to carry a layer proof). The tar layout
                       picks the syft reader: a manifest.json member at the
                       tar root reads as docker-archive (every docker save
                       export, including the hybrid OCI layout modern docker
                       writes); a pure OCI layout (index.json + oci-layout,
                       e.g. buildx type=oci exports) reads as oci-archive.
                       Both carry index.json + blobs/, so the per-layer
                       diff_id proof applies to either. Legacy docker-save
                       archives without index.json are refused.
  --npm-tarball FILE   delivered npm tarball (repeatable)
  --out-dir DIR        inventory output directory (default: <release-dir>/delivered-inventory)
  --verify             do not regenerate: re-verify an existing inventory
                       against the current bytes (SBOM-SUBJECTS.json + SHA256SUMS-FULL)
Environment:
  SOURCE_DATE_EPOCH    integer unix seconds; stamps generated metadata instead
                       of wall-clock time (unset: determinism epoch 0)
  SYFT_BIN             explicit syft binary (version and binary sha256 still
                       checked against the repository pin)
  RELEASE_SYFT_ALLOW_UNPINNED=1  accept a scanner whose version or bytes
                       differ from the repository pin (recorded in
                       SBOM-SUBJECTS.json metadata; the release gate will
                       BLOCK such an inventory)
Modes: build inventory (default) or verify (re-check SBOM-SUBJECTS + SHA256SUMS-FULL drift).
Exit codes: 0 ok; 1 inventory/coverage/verification failure; 2 usage error.
USAGE
}

die() { echo "FAIL: $*" >&2; exit 1; }
usage_die() { usage >&2; echo "FAIL: $*" >&2; exit 2; }
warn() { echo "WARN: $*" >&2; }
log() { echo "inventory: $*"; }

# Symlink guard for output paths: a pre-placed link at a path this script
# writes would silently redirect release-set bytes outside the verified set.
# Refuse by name before any scanner runs or any byte moves.
refuse_link() {
    if [ -L "$1" ]; then
        die "refusing to write through a symlink: $1 (remove the link and rerun)"
    fi
}

RELEASE_DIR=""
OUT_DIR=""
VERIFY=0
IMAGE_TARS=()
NPM_TARS=()

while [ $# -gt 0 ]; do
    case "$1" in
        --release-dir) [ $# -ge 2 ] || usage_die "--release-dir requires a directory argument"; RELEASE_DIR="${2:-}"; shift 2 ;;
        --image-tar) [ $# -ge 2 ] || usage_die "--image-tar requires a file argument"; [ -n "${2:-}" ] || usage_die "--image-tar requires a file argument"; IMAGE_TARS+=("$2"); shift 2 ;;
        --npm-tarball) [ $# -ge 2 ] || usage_die "--npm-tarball requires a file argument"; [ -n "${2:-}" ] || usage_die "--npm-tarball requires a file argument"; NPM_TARS+=("$2"); shift 2 ;;
        --out-dir) [ $# -ge 2 ] || usage_die "--out-dir requires a directory argument"; OUT_DIR="${2:-}"; shift 2 ;;
        --verify) VERIFY=1; shift ;;
        --help|-h) usage; exit 0 ;;
        *) usage_die "unknown argument: $1" ;;
    esac
done

[ -n "$RELEASE_DIR" ] || usage_die "--release-dir is required"
[ -d "$RELEASE_DIR" ] || die "release dir not found: $RELEASE_DIR"
RELEASE_DIR=$(cd "$RELEASE_DIR" && pwd -P)
OUT_DIR="${OUT_DIR:-$RELEASE_DIR/delivered-inventory}"

# Mode split BEFORE any filesystem change: --verify is strictly read-only
# (it must never create or mkdir the inventory dir), the build branch is the
# only writer. Both refuse to traverse OUT_DIR links — a link would redirect
# every produced SBOM outside the verified set.
if [ "$VERIFY" -eq 1 ]; then
    if [ -L "$OUT_DIR" ]; then
        die "refusing to verify through a symlink: $OUT_DIR (verify is read-only; pass the real directory)"
    fi
    [ -d "$OUT_DIR" ] || die "verify: delivered inventory not found: $OUT_DIR (run delivered_inventory.sh without --verify first)"
else
    refuse_link "$OUT_DIR"
    mkdir -p "$OUT_DIR"
    refuse_link "$OUT_DIR/sbom"
    mkdir -p "$OUT_DIR/sbom"
    # Fixed build outputs (stage 4/5): same link rule as the per-subject
    # SBOM redirects. Regular files left by a documented rerun are
    # overwritten (the convergence case) — only links are refused.
    for fixed in "$OUT_DIR/SBOM-SUBJECTS.json" "$OUT_DIR/asset-inventory.json" \
                 "$OUT_DIR/cache-scan.json" "$OUT_DIR/coverage-report.json" \
                 "$RELEASE_DIR/SHA256SUMS-FULL"; do
        refuse_link "$fixed"
    done
fi
OUT_DIR=$(cd "$OUT_DIR" && pwd -P)
command -v python3 > /dev/null 2>&1 || die "python3 is required for JSON assembly and OCI parsing"
command -v shasum > /dev/null 2>&1 || die "shasum is required (same dependency as release-artifacts.sh)"

sha_of() { shasum -a 256 "$1" | awk '{print $1}'; }

# Subject references and image records are matched by downstream verifiers
# (release_gate_check.sh, verify_signature_composition.sh) against absolute
# paths, so every input subject is normalized to one absolute form up front.
abs_path() {
    [ -f "$1" ] || die "input file not found: $1"
    local dir file
    dir=$(cd "$(dirname "$1")" && pwd -P)
    file=$(basename "$1")
    printf '%s/%s\n' "$dir" "$file"
}

for i in "${!IMAGE_TARS[@]}"; do
    IMAGE_TARS[$i]=$(abs_path "${IMAGE_TARS[$i]}")
done
for i in "${!NPM_TARS[@]}"; do
    NPM_TARS[$i]=$(abs_path "${NPM_TARS[$i]}")
done

# ---------------------------------------------------------------------------
# Verify mode (downstream consumption + drift guard): re-check an EXISTING
# inventory against current bytes WITHOUT regenerating anything — a stale or
# foreign SBOM, a swapped asset or digest drift fails the run. Build mode
# always regenerates from scratch; verification of fresh output runs at the
# end of the build path. Verify mode never resolves or runs a scanner: it
# only binds recorded digests to the delivered bytes.
# ---------------------------------------------------------------------------
verify_inventory() {
    local subj="$OUT_DIR/SBOM-SUBJECTS.json"
    [ -f "$subj" ] || die "verify: SBOM-SUBJECTS.json not found in $OUT_DIR"
    python3 - "$subj" "$OUT_DIR" "$RELEASE_DIR" <<'PYEOF'
import hashlib, json, os, sys

subj_path, out_dir, release_dir = sys.argv[1:4]

def fsha(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for c in iter(lambda: fh.read(1 << 20), b""):
            h.update(c)
    return h.hexdigest()

def load(p):
    try:
        with open(p) as fh:
            return json.load(fh)
    except (OSError, ValueError) as e:
        raise SystemExit("FAIL: verify: malformed/unreadable JSON %s: %s" % (p, e))

doc = load(subj_path)
stale, foreign, swapped = [], [], []
subject_list = doc.get("subjects")
if not isinstance(subject_list, list):
    raise SystemExit("FAIL: verify: SBOM-SUBJECTS.json has no subjects array")
for s in subject_list:
    for key in ("sbom_spdx", "sbom_cdx"):
        p = os.path.join(out_dir, s[key])
        if not os.path.isfile(p):
            stale.append(s[key]); continue
        if fsha(p) != s[key + "_sha256"]:
            swapped.append(s[key])
    ref = s["reference"]
    if not os.path.isfile(ref):
        foreign.append(s["subject"]); continue
    if fsha(ref) != s["subject_sha256"]:
        swapped.append(s["subject"])
full_path = os.path.join(release_dir, "SHA256SUMS-FULL")
if not os.path.isfile(full_path):
    raise SystemExit("FAIL: verify: SHA256SUMS-FULL missing")
rep = load(os.path.join(out_dir, "coverage-report.json"))
print("verify: subjects=%d stale_sbom=%d foreign_subject=%d swapped=%d coverage_ok=%s"
      % (len(doc["subjects"]), len(stale), len(foreign), len(swapped), rep.get("ok")))
if stale or foreign or swapped or not rep.get("ok"):
    raise SystemExit("FAIL: verify: inventory drift detected "
                     "(stale=%s foreign=%s swapped=%s)" % (stale, foreign, swapped))
PYEOF
}

if [ "$VERIFY" -eq 1 ]; then
    verify_inventory
    log "verify OK: inventory matches delivered bytes"
    exit 0
fi

# ---------------------------------------------------------------------------
# Scanner pin: version AND bytes. The repository pins one syft version and
# its official per-platform binary sha256 in
# scripts/quality/tests/syft_provision.py; a scanner whose version or BYTES
# differ from that pin is refused unless RELEASE_SYFT_ALLOW_UNPINNED=1 — the
# override, the pin facts and the actual scanner version + sha256 are
# recorded in SBOM-SUBJECTS.json metadata, and the release gate BLOCKs
# inventories whose generator pin was not byte-verified.
# syft is mandatory: the buildinfo fallback is NOT a full SBOM (the same
# honesty rule RELEASE_STRICT enforces in release-artifacts.sh).
# ---------------------------------------------------------------------------
SYFT_PIN_FILE="$ROOT/scripts/quality/tests/syft_provision.py"
[ -f "$SYFT_PIN_FILE" ] || die "repository syft pin not found: $SYFT_PIN_FILE (cannot resolve the pinned scanner)"
SYFT_PIN_FACTS=$(python3 "$SYFT_PIN_FILE") || die "cannot read the syft pin facts from $SYFT_PIN_FILE (broken pin module)"
pin_fact() { printf '%s' "$SYFT_PIN_FACTS" | python3 -c 'import json, sys
value = json.load(sys.stdin).get(sys.argv[1])
print("" if value is None else value)' "$1"; }
SYFT_PIN=$(pin_fact pin)
SYFT_PIN_PLATFORM=$(pin_fact platform)
SYFT_PIN_BINARY_SHA256=$(pin_fact binary_sha256)
SYFT_PIN_ARCHIVE_URL=$(pin_fact archive_url)
SYFT_PIN_ARCHIVE_SHA256=$(pin_fact archive_sha256)
[ -n "$SYFT_PIN" ] || die "cannot read the pinned syft version from $SYFT_PIN_FILE"
if [ -n "${SYFT_BIN:-}" ]; then
    [ -x "$SYFT_BIN" ] || die "SYFT_BIN is not an executable file: $SYFT_BIN"
    SYFT_CMD="$SYFT_BIN"
else
    command -v syft > /dev/null 2>&1 || die "syft (SPDX/CycloneDX SBOM) is required — the go version -m buildinfo fallback is NOT a full SBOM (RELEASE_STRICT honesty rule)"
    SYFT_CMD=$(command -v syft)
fi
SYFT_RAW_VERSION=$("$SYFT_CMD" version 2>&1) || die "syft version probe failed (exit $?) for $SYFT_CMD — the scanner is not runnable or not syft"
SYFT_VERSION=$(printf '%s\n' "$SYFT_RAW_VERSION" | awk -F': *' '/^Version:/ {print $2; exit}')
[ -n "$SYFT_VERSION" ] || die "cannot determine syft version from '$SYFT_CMD version' output (installed syft too old or partial PATH shadowing)"
SYFT_SHA256=$(sha_of "$SYFT_CMD")
SYFT_PIN_DIGEST_VERIFIED="none"
pin_refuse=""
if [ -n "$SYFT_PIN_BINARY_SHA256" ]; then
    if [ "$SYFT_SHA256" = "$SYFT_PIN_BINARY_SHA256" ]; then
        SYFT_PIN_DIGEST_VERIFIED="binary-sha256"
    else
        pin_refuse="syft binary sha256 $SYFT_SHA256 does not match the repository pin $SYFT_PIN_BINARY_SHA256 (platform $SYFT_PIN_PLATFORM)"
    fi
else
    pin_refuse="no pinned syft binary sha256 is recorded for platform ${SYFT_PIN_PLATFORM:-unknown} in $SYFT_PIN_FILE"
fi
if [ "$SYFT_VERSION" != "$SYFT_PIN" ]; then
    if [ "${RELEASE_SYFT_ALLOW_UNPINNED:-}" = "1" ]; then
        warn "syft $SYFT_VERSION does not match the repository pin $SYFT_PIN — override recorded in SBOM-SUBJECTS.json metadata"
        SYFT_PIN_OVERRIDE=1
    else
        die "syft $SYFT_VERSION does not match the repository pin $SYFT_PIN ($SYFT_PIN_FILE); install the pinned scanner or export RELEASE_SYFT_ALLOW_UNPINNED=1 to record an explicit override"
    fi
else
    SYFT_PIN_OVERRIDE=""
fi
if [ "$SYFT_PIN_DIGEST_VERIFIED" != "binary-sha256" ]; then
    if [ "${RELEASE_SYFT_ALLOW_UNPINNED:-}" = "1" ]; then
        warn "$pin_refuse — override recorded in SBOM-SUBJECTS.json metadata (generator_pin_digest_verified=none; the release gate will BLOCK this inventory)"
    else
        die "$pin_refuse ($SYFT_PIN_FILE); install the pinned scanner or export RELEASE_SYFT_ALLOW_UNPINNED=1 to record an explicit override"
    fi
fi
log "syft $SYFT_VERSION (pin $SYFT_PIN, sha256 $SYFT_SHA256, pin digest: $SYFT_PIN_DIGEST_VERIFIED)"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/delivered-inventory.XXXXXX")
trap 'rm -rf "$WORK"' EXIT

SDE="${SOURCE_DATE_EPOCH:-}"
case "$SDE" in
    "") GENERATED_EPOCH="";;
    *[!0-9]*) die "SOURCE_DATE_EPOCH must be an integer unix timestamp (got: '$SDE')";;
    *) GENERATED_EPOCH="$SDE";;
esac

# Deterministic SBOM emission: syft embeds a wall-clock creation timestamp, a
# random SPDX documentNamespace / CycloneDX serialNumber and random 16-hex
# bom-ref tokens on every invocation. For dir: scans (npm tarball subjects) it
# additionally embeds the PER-RUN scan root — the mktemp extraction directory —
# into path-derived fields. Those change per run, so the emitted SBOM files —
# and every digest derived from them (subjects doc, SHA256SUMS-FULL, signature
# composition) — would never converge across reruns of the same release set.
# The normalizer rewrites exactly those generated fields to values derived
# from SOURCE_DATE_EPOCH and the subject name; every cataloged package fact is
# untouched. Unset SOURCE_DATE_EPOCH normalizes to the unix epoch reference so
# rerun determinism never depends on ambient time. After normalization any
# surviving occurrence of the release dir or the scan root fails the run
# (delivered SBOM bytes must not leak the build location).
NORM_EPOCH="${GENERATED_EPOCH:-0}"
NORM_PY='
import datetime, json, re, sys, uuid
fmt, subject, sde = sys.argv[1], sys.argv[2], int(sys.argv[3])
scan_root = sys.argv[4] if len(sys.argv) > 4 else ""
leak_guard = sys.argv[5] if len(sys.argv) > 5 else ""
doc = json.load(sys.stdin)
ts = datetime.datetime.fromtimestamp(sde, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
def det_uuid(salt):
    return str(uuid.uuid5(uuid.NAMESPACE_URL, "yabanin-release-sbom:%s:%d" % (salt, sde)))
if scan_root:
    # Canonicalize the per-run dir-scan root so the path-derived fields depend
    # only on the subject name. Covers the raw path (doc name, package name,
    # CDX metadata.component.name), the leading-slash-stripped raw form
    # (documentNamespace base) and both slash-sanitized forms (SPDXRef ids +
    # refs).
    variants = [scan_root, scan_root.lstrip("/")]
    san = re.sub(r"[^A-Za-z0-9.\-]", "-", scan_root)
    variants += [san, san.lstrip("-"), scan_root.replace("/", "-")]
    def scrub_str(s):
        if not any(v in s for v in variants):
            return s
        for v in sorted(variants, key=len, reverse=True):
            pat = re.escape(v)
            if v == scan_root:
                pat = "(^|(?<=/))" + pat
            s = re.sub(pat, lambda _m: subject, s)
        return s
    def scrub(node):
        if isinstance(node, dict):
            return {k: scrub(v) for k, v in node.items()}
        if isinstance(node, list):
            return [scrub(v) for v in node]
        if isinstance(node, str):
            return scrub_str(node)
        return node
    doc = scrub(doc)
if fmt == "spdx":
    ci = doc.get("creationInfo")
    if isinstance(ci, dict):
        ci["created"] = ts
    ns = doc.get("documentNamespace")
    if isinstance(ns, str):
        base = re.sub(r"-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", "", ns)
        doc["documentNamespace"] = "%s-%s" % (base, det_uuid("ns:" + base))
elif fmt == "cdx":
    md = doc.get("metadata")
    if isinstance(md, dict):
        md["timestamp"] = ts
    if "serialNumber" in doc:
        doc["serialNumber"] = "urn:uuid:" + det_uuid("serial:" + subject)
    refmap = {}
    def det_refs(node, key=None):
        if isinstance(node, dict):
            return {k: det_refs(v, k) for k, v in node.items()}
        if isinstance(node, list):
            return [det_refs(v, key) for v in node]
        if (key in ("bom-ref", "ref", "dependsOn") and isinstance(node, str)
                and re.fullmatch(r"[0-9a-f]{16}", node)):
            return refmap.setdefault(node, "ref-%04d" % (len(refmap) + 1))
        return node
    doc = det_refs(doc)
out = json.dumps(doc, indent=2) + "\n"
for leak in (scan_root, leak_guard):
    if leak and leak in out:
        raise SystemExit("FAIL: normalized SBOM for %s leaks the build path %s "
                         "(no SBOM claimed)" % (subject, leak))
sys.stdout.write(out)
'
normalize_sbom() { # normalize_sbom <spdx|cdx> <subject-name> [dir-scan-root]  (stdin -> stdout)
    python3 -c "$NORM_PY" "$1" "$2" "$NORM_EPOCH" "${3:-}" "$RELEASE_DIR"
}

# ---------------------------------------------------------------------------
# Stage 1: release-set subjects. The payload list comes from SHA256SUMS (the
# authoritative produced artifact list from release-artifacts.sh); everything
# else is metadata.
# ---------------------------------------------------------------------------
SHAFILE="$RELEASE_DIR/SHA256SUMS"
[ -f "$SHAFILE" ] || die "SHA256SUMS not found in release dir: $RELEASE_DIR (run release-artifacts.sh first)"

# Manifest hygiene guards: every line must be '<64 lowercase hex>  <relative
# path>' staying inside the release set, and no line may exceed 4096 bytes.
# Refusals are named, never silent, and a hostile manifest can never become a
# bytes/existence oracle outside the release directory.
badln=$(grep -nvE '^[0-9a-f]{64}  ' "$SHAFILE" | head -1 | cut -d: -f1 || true)
[ -z "$badln" ] || die "SHA256SUMS line $badln: malformed entry (expected '<sha256>  <relative path>')"
# Check path segments portably (no interval regexes — mawk) and refuse BEFORE
# anything is hashed; the refusal names the path only.
badtr=$(awk '
    {
        i = index($0, "  ")
        if (i == 0) { next }
        p = substr($0, i + 2)
        if (substr(p, 1, 1) == "/") { print p; exit }
        n = split(p, seg, "/")
        for (j = 1; j <= n; j++) {
            if (seg[j] == "..") { print p; exit }
        }
    }' "$SHAFILE")
[ -z "$badtr" ] || die "SHA256SUMS entry outside the release set: $badtr"
badlen=$(awk 'length > 4096 { print NR; exit }' "$SHAFILE")
[ -z "$badlen" ] || die "SHA256SUMS line $badlen: entry exceeds 4096 bytes (not a sums manifest)"

PAYLOAD_LIST="$WORK/payload.txt"
: > "$PAYLOAD_LIST"
while read -r sum path; do
    [ -n "$sum" ] || continue
    case "$path" in
        *$'\t'*|*$'\n'*|*$'\r'*) die "SHA256SUMS entry carries a control character (not a subject name): $path" ;;
    esac
    [ -f "$RELEASE_DIR/$path" ] || die "SHA256SUMS covers missing payload file: $path"
    actual=$(sha_of "$RELEASE_DIR/$path")
    [ "$actual" = "$sum" ] || die "payload digest drift for $path: SHA256SUMS=$sum actual=$actual"
    printf '%s\n' "$path" >> "$PAYLOAD_LIST"
done < "$SHAFILE"
PAYLOAD_COUNT=$(grep -c . "$PAYLOAD_LIST" || true)
log "payload subjects: $PAYLOAD_COUNT (SHA256SUMS re-verified byte-for-byte)"

# ---------------------------------------------------------------------------
# Stage 2: OCI image archives — digests without a container runtime. Modern
# docker save exports an OCI layout (blobs/ + index.json, possibly nested
# indexes with attestation manifests) plus a legacy manifest.json view. The
# identity model is recorded at every level, honestly labeled:
#   * index digest        — top-level descriptor;
#   * manifest digest     — platform manifest descriptor (what registries
#                           serve and cosign verifies);
#   * config digest       — legacy image-ID form; binds rootfs.diff_ids;
#   * per-layer digests   — oci_digest (compressed blob, registry-served) and
#                           diff_id (uncompressed content); drift vs the
#                           config's diff_ids FAILS the run.
# ---------------------------------------------------------------------------
IMAGE_JSON="$WORK/images.json"
if [ "${#IMAGE_TARS[@]}" -gt 0 ]; then
    args=()
    for t in "${IMAGE_TARS[@]}"; do args+=(--tar "$t"); done
    python3 - "${args[@]}" > "$IMAGE_JSON" <<'PYEOF'
import hashlib, json, sys, tarfile, gzip, tempfile

CACHE_PATTERNS = (
    "var/cache/apk/", "var/lib/apt/lists/", "root/.cache/", "home/.cache/",
    "usr/local/share/.cache/", ".git/", "__pycache__/", "node_modules/",
    "var/tmp/", "tmp/buildkit/",
)
# File-class receipts: absence proofs for models/fonts/python in delivered
# image bytes. Examples are bounded; counts are exact.
FILE_CLASS_SUFFIXES = (
    (".ttf", "fonts"), (".otf", "fonts"), (".woff", "fonts"), (".woff2", "fonts"),
    (".safetensors", "models"), (".gguf", "models"), (".onnx", "models"),
    (".ckpt", "models"), (".pt", "models"), (".pth", "models"),
    (".py", "python"), (".pyc", "python"), (".pyd", "python"),
)
FILE_CLASS_PATHS = (
    ("usr/bin/python", "python"), ("usr/local/bin/python", "python"),
    ("usr/local/lib/python", "python"), ("lib/python3", "python"),
)
FILE_CLASS_EXAMPLE_CAP = 100

def classify_path(n):
    for suf, cls in FILE_CLASS_SUFFIXES:
        if n.endswith(suf):
            return cls
    for pref, cls in FILE_CLASS_PATHS:
        if n.startswith(pref):
            return cls
    return None
TAR_MEDIA = ("application/vnd.oci.image.layer.v1.tar",
             "application/vnd.oci.image.layer.v1.tar+gzip",
             "application/vnd.docker.image.rootfs.diff.tar",
             "application/vnd.docker.image.rootfs.diff.tar.gzip")

def fsha_path(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()

def fsha_obj(fh):
    h = hashlib.sha256()
    for chunk in iter(lambda: fh.read(1 << 20), b""):
        h.update(chunk)
    return h.hexdigest()

def blob_fh(tf, digest, tar_name):
    try:
        fh = tf.extractfile("blobs/sha256/" + digest)
    except (tarfile.TarError, KeyError, OSError) as e:
        raise SystemExit("FAIL: cannot read OCI blob %s in %s: %s" % (digest, tar_name, e))
    if fh is None:
        raise SystemExit("FAIL: OCI blob missing from archive %s: blobs/sha256/%s" % (tar_name, digest))
    return fh

def read_blob(tf, digest, tar_name):
    """Spool a blob once: return (spooled_file, sha256 of raw bytes)."""
    fh = blob_fh(tf, digest, tar_name)
    data = tempfile.SpooledTemporaryFile(max_size=64 << 20)
    h = hashlib.sha256()
    for chunk in iter(lambda: fh.read(1 << 20), b""):
        data.write(chunk)
        h.update(chunk)
    data.seek(0)
    return data, h.hexdigest()

def read_member(tf, name, tar_name):
    """Read a non-blob archive member (index.json / manifest.json)."""
    try:
        fh = tf.extractfile(name)
    except (tarfile.TarError, KeyError, OSError) as e:
        raise SystemExit("FAIL: cannot read archive member %s in %s: %s" % (name, tar_name, e))
    if fh is None:
        raise SystemExit("FAIL: archive member missing from %s: %s" % (tar_name, name))
    return fh

def load_json_blob_from_name(tf, name, tar_name):
    try:
        return json.load(read_member(tf, name, tar_name))
    except ValueError as e:
        raise SystemExit("FAIL: malformed JSON member %s in %s: %s" % (name, tar_name, e))

def open_layer(raw):
    """docker-save layer blobs are OCI blobs: usually gzip-compressed.
    Returns (uncompressed_sha256, tar_stream, media_type)."""
    raw.seek(0)
    magic = raw.read(2)
    raw.seek(0)
    if magic == b"\x1f\x8b":
        diff = fsha_obj(gzip.GzipFile(fileobj=raw, mode="rb"))
        raw.seek(0)
        stream = tarfile.open(fileobj=gzip.GzipFile(fileobj=raw, mode="rb"), mode="r|")
        return diff, stream, "application/vnd.oci.image.layer.v1.tar+gzip"
    diff = fsha_obj(raw)
    raw.seek(0)
    return diff, tarfile.open(fileobj=raw, mode="r|"), "application/vnd.oci.image.layer.v1.tar"

def walk_layer(tf, digest, expected_diff_id, tar_name, class_acc):
    raw, oci_digest = read_blob(tf, digest, tar_name)
    diff_sha, layer_tar, media = open_layer(raw)
    hits = []
    try:
        members = list(layer_tar)
    except (tarfile.TarError, OSError, EOFError) as e:
        raise SystemExit("FAIL: unreadable layer tar %s in %s: %s" % (digest, tar_name, e))
    for member in members:
        n = member.name
        while n.startswith("./"):
            n = n[2:]  # strip the "./" prefix (tar normalization), never a
        n = n.lstrip("/")  # character set: ".git/..." must stay ".git/..."
        if not n or n.endswith("/"):
            continue
        for pat in CACHE_PATTERNS:
            if n.startswith(pat) or ("/" + pat) in ("/" + n):
                hits.append(n)
                break
        cls = classify_path(n)
        if cls:
            entry = class_acc.setdefault(cls, {"count": 0, "examples": []})
            entry["count"] += 1
            if len(entry["examples"]) < FILE_CLASS_EXAMPLE_CAP:
                entry["examples"].append(n)
    return {"oci_digest": oci_digest,
            "diff_id": diff_sha,
            "diff_id_match": expected_diff_id is not None and expected_diff_id == diff_sha,
            "media_type": media,
            "cache_path_hits": hits}

def load_json_blob(tf, digest, tar_name):
    fh = blob_fh(tf, digest, tar_name)
    try:
        return json.load(fh)
    except ValueError as e:
        raise SystemExit("FAIL: malformed OCI JSON blob %s in %s: %s" % (digest, tar_name, e))

def handle_descriptor(tf, desc, via, out_images, tar_name):
    digest = desc.get("digest", "").split(":", 1)[-1]
    blob = load_json_blob(tf, digest, tar_name)
    if blob.get("manifests") and "layers" not in blob:
        # nested index: recurse, tracking provenance
        for sub in blob["manifests"]:
            handle_descriptor(tf, sub, via=digest, out_images=out_images, tar_name=tar_name)
        return
    # image (or artifact) manifest
    cfg_desc = blob.get("config") or {}
    cfg_digest = cfg_desc.get("digest", "").split(":", 1)[-1]
    cfg_sha, cfg = None, {}
    if cfg_digest:
        raw, cfg_sha = read_blob(tf, cfg_digest, tar_name)
        try:
            cfg = json.loads(raw.read().decode())
        except (ValueError, UnicodeDecodeError) as e:
            raise SystemExit("FAIL: malformed image config %s in %s: %s" % (cfg_digest, tar_name, e))
    diff_ids = [d.split(":", 1)[-1] for d in cfg.get("rootfs", {}).get("diff_ids", [])]
    layers, attest_layers = [], []
    class_acc = {}
    tar_layers = 0
    for li, ld in enumerate(blob.get("layers", [])):
        ldigest = ld.get("digest", "").split(":", 1)[-1]
        lmedia = ld.get("mediaType", "")
        if lmedia in TAR_MEDIA:
            tar_layers += 1
            expected = diff_ids[li] if li < len(diff_ids) else None
            if expected is None:
                raise SystemExit("FAIL: image config in %s lists fewer diff_ids than tar layers "
                                 "(layer %d unverifiable — no layer proof possible)" % (tar_name, li))
            rec = walk_layer(tf, ldigest, expected, tar_name, class_acc)
            if not rec["diff_id_match"]:
                raise SystemExit("FAIL: layer diff_id drift in %s layer %d: config=%s actual=%s"
                                 % (tar_name, li, expected, rec["diff_id"]))
            rec["index"] = li
            layers.append(rec)
        else:
            attest_layers.append({"oci_digest": ldigest, "media_type": lmedia})
    if tar_layers and not layers:
        raise SystemExit("FAIL: %s: tar layers present but none could be verified" % tar_name)
    platform = desc.get("platform") or {}
    out_images.append({
        "manifest_digest": digest,
        "manifest_via": via,
        "platform": {"architecture": platform.get("architecture"),
                     "os": platform.get("os"),
                     "variant": platform.get("variant")},
        "config_sha256": cfg_sha,
        "created": cfg.get("created"),
        "history_nonempty": [h.get("created_by", "") for h in cfg.get("history", []) if not h.get("empty_layer", False)],
        "layers": layers,
        "attestation_layers": attest_layers,
        "file_class_receipts": class_acc,
    })

out = []
tars = []
argv = sys.argv[1:]
current_tar = [""]
i = 0
while i < len(argv):
    if argv[i] == "--tar":
        tars.append(argv[i + 1]); i += 2
    else:
        raise SystemExit("FAIL: unexpected arg: %s" % argv[i])
for path in tars:
    current_tar[0] = path
    rec = {"tar": path, "tar_sha256": fsha_path(path), "oci_index_digest": None, "images": []}
    try:
        tf = tarfile.open(path, "r:")
    except (tarfile.TarError, OSError) as e:
        raise SystemExit("FAIL: unreadable image archive %s: %s" % (path, e))
    with tf:
        names = set(tf.getnames())
        if "index.json" not in names:
            raise SystemExit("FAIL: not an inventoryable image archive (no index.json at the "
                             "tar root — modern docker-save and OCI layout archives both "
                             "carry one; legacy tar format without index.json is refused): %s" % path)
        top = load_json_blob_from_name(tf, "index.json", path)
        manifests = top.get("manifests") if isinstance(top, dict) else None
        if not isinstance(manifests, list) or not manifests:
            raise SystemExit("FAIL: OCI index.json in %s carries no manifests — nothing to inventory" % path)
        rec["oci_index_digest"] = manifests[0].get("digest", "").split(":", 1)[-1]
        # syft reader selection (Stage 3), decided from the SAME parse so no
        # second scan of a multi-GB archive is needed: a manifest.json member
        # at the tar root means a docker-save archive (modern docker writes a
        # hybrid: manifest.json view + full OCI layout), read as
        # docker-archive; a layout without manifest.json (e.g. buildx
        # type=oci exports) is a pure OCI layout, read as oci-archive. Both
        # forms walk the same index.json + blobs/ chain above, so the
        # per-layer diff_id proof applies to either.
        rec["syft_scheme"] = "docker-archive" if "manifest.json" in names else "oci-archive"
        for desc in manifests:
            handle_descriptor(tf, desc, via="index.json", out_images=rec["images"], tar_name=path)
        if "manifest.json" in names:
            legacy = load_json_blob_from_name(tf, "manifest.json", path)
            rec["legacy"] = [{"repo_tags": m.get("RepoTags", []),
                              "config_name": m.get("Config")} for m in legacy]
    out.append(rec)
print(json.dumps(out, indent=2, sort_keys=True))
PYEOF
    log "image archives parsed: ${#IMAGE_TARS[@]}"
else
    echo '[]' > "$IMAGE_JSON"
fi

# ---------------------------------------------------------------------------
# Stage 3: per-subject syft SBOMs (SPDX + CycloneDX). --source-name pins the
# document name to the release-relative subject so no scan path leaks into the
# delivered bytes.
# ---------------------------------------------------------------------------
SBOM_DIR="$OUT_DIR/sbom"
SUBJECT_LIST="$WORK/subjects.txt"   # name<TAB>kind<TAB>reference<TAB>sha256
: > "$SUBJECT_LIST"
emit_subject() { printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >> "$SUBJECT_LIST"; }

while read -r path; do
    sha=$(sha_of "$RELEASE_DIR/$path")
    emit_subject "$path" binary "$RELEASE_DIR/$path" "$sha"
    mkdir -p "$SBOM_DIR/$(dirname "$path")"
    refuse_link "$SBOM_DIR/$path.spdx.json"
    refuse_link "$SBOM_DIR/$path.cdx.json"
    "$SYFT_CMD" "file:$RELEASE_DIR/$path" --source-name "$path" -o spdx-json 2>"$WORK/syft.err" \
        | normalize_sbom spdx "$path" > "$SBOM_DIR/$path.spdx.json" \
        || die "syft SPDX failed for binary $path: $(tail -2 "$WORK/syft.err")"
    "$SYFT_CMD" "file:$RELEASE_DIR/$path" --source-name "$path" -o cyclonedx-json 2>>"$WORK/syft.err" \
        | normalize_sbom cdx "$path" > "$SBOM_DIR/$path.cdx.json" \
        || die "syft CycloneDX failed for binary $path"
    log "binary subject: $path ($sha)"
done < "$PAYLOAD_LIST"

for t in ${IMAGE_TARS[@]+"${IMAGE_TARS[@]}"}; do
    name=$(basename "$t")
    sha=$(sha_of "$t")
    # The layout-detection decision comes from the Stage-2 parse of THIS run
    # (images.json), not from re-scanning the archive here. Default keeps
    # docker-archive for records produced by older runs of this tool.
    scheme=$(python3 -c '
import json, sys
recs = {r["tar"]: r.get("syft_scheme") for r in json.load(open(sys.argv[1]))}
print(recs.get(sys.argv[2]) or "docker-archive")' "$IMAGE_JSON" "$t")
    case "$scheme" in
        docker-archive|oci-archive) ;;
        *) die "unrecognized image-archive scheme for $t: $scheme" ;;
    esac
    emit_subject "$name" image "$t" "$sha"
    refuse_link "$SBOM_DIR/$name.spdx.json"
    refuse_link "$SBOM_DIR/$name.cdx.json"
    "$SYFT_CMD" "$scheme:$t" --source-name "$name" -o spdx-json 2>"$WORK/syft.err" \
        | normalize_sbom spdx "$name" > "$SBOM_DIR/$name.spdx.json" \
        || die "syft SPDX failed for image $name: $(tail -2 "$WORK/syft.err")"
    "$SYFT_CMD" "$scheme:$t" --source-name "$name" -o cyclonedx-json 2>>"$WORK/syft.err" \
        | normalize_sbom cdx "$name" > "$SBOM_DIR/$name.cdx.json" \
        || die "syft CycloneDX failed for image $name"
    log "image subject: $name ($sha, $scheme)"
done

for t in ${NPM_TARS[@]+"${NPM_TARS[@]}"}; do
    name=$(basename "$t")
    sha=$(sha_of "$t")
    emit_subject "$name" npm-tarball "$t" "$sha"
    ext="$WORK/npm-$name"
    mkdir -p "$ext"
    tar -xzf "$t" -C "$ext"
    # npm tarballs unpack to package/; point syft at the package root so the
    # npm manifest (name/version) is cataloged, not the temp directory.
    # javascript-package-cataloger (package.json) is image-scoped upstream and
    # absent from default dir: cataloger sets — request it explicitly.
    syft_root="$ext"
    if [ -d "$ext/package" ]; then syft_root="$ext/package"; fi
    refuse_link "$SBOM_DIR/$name.spdx.json"
    refuse_link "$SBOM_DIR/$name.cdx.json"
    "$SYFT_CMD" "dir:$syft_root" --source-name "$name" -o spdx-json --select-catalogers "+javascript-package-cataloger" \
        2>"$WORK/syft.err" | normalize_sbom spdx "$name" "$syft_root" > "$SBOM_DIR/$name.spdx.json" \
        || die "syft SPDX failed for npm tarball $name: $(tail -2 "$WORK/syft.err")"
    "$SYFT_CMD" "dir:$syft_root" --source-name "$name" -o cyclonedx-json --select-catalogers "+javascript-package-cataloger" \
        2>>"$WORK/syft.err" | normalize_sbom cdx "$name" "$syft_root" > "$SBOM_DIR/$name.cdx.json" \
        || die "syft CycloneDX failed for npm tarball $name"
    log "npm-tarball subject: $name ($sha)"
done

# Pin every SBOM file to 0644. These files are digest inputs (SBOM-SUBJECTS.json,
# SHA256SUMS-FULL, signature composition), so their modes are part of the
# delivered artifact contract; redirection inherits the process umask.
find "$SBOM_DIR" -type f -exec chmod 0644 {} +

# ---------------------------------------------------------------------------
# Stage 4: SBOM-SUBJECTS.json — subject digest ↔ SBOM digests ↔ generator.
# Also records metadata assets (release-set files beyond the payload list).
# ---------------------------------------------------------------------------
SUBJECTS_JSON="$OUT_DIR/SBOM-SUBJECTS.json"
INVENTORY_JSON="$OUT_DIR/asset-inventory.json"
CACHE_JSON="$OUT_DIR/cache-scan.json"

python3 - "$SUBJECT_LIST" "$SBOM_DIR" "$RELEASE_DIR" "$PAYLOAD_LIST" "$IMAGE_JSON" \
    "$SUBJECTS_JSON" "$INVENTORY_JSON" "$CACHE_JSON" "$SYFT_VERSION" "$SYFT_SHA256" "$GENERATED_EPOCH" \
    "$SYFT_PIN" "${SYFT_PIN_OVERRIDE:-}" "$SYFT_PIN_DIGEST_VERIFIED" "$SYFT_PIN_BINARY_SHA256" \
    "$SYFT_PIN_ARCHIVE_URL" "$SYFT_PIN_ARCHIVE_SHA256" <<'PYEOF'
import hashlib, json, os, sys

subject_list, sbom_dir, release_dir, payload_list, image_json, \
    subjects_out, inventory_out, cache_out, syft_ver, syft_sha, gen_epoch, \
    syft_pin, syft_pin_override, pin_digest_verified, pin_binary_sha, \
    pin_archive_url, pin_archive_sha = sys.argv[1:18]

def fsha(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for c in iter(lambda: fh.read(1 << 20), b""):
            h.update(c)
    return h.hexdigest()

subjects = []
with open(subject_list) as fh:
    for line in fh:
        name, kind, ref, sha = line.rstrip("\n").split("\t")
        subjects.append({
            "subject": name, "kind": kind, "reference": ref, "subject_sha256": sha,
            "sbom_spdx": "sbom/%s.spdx.json" % name,
            "sbom_spdx_sha256": fsha(os.path.join(sbom_dir, name + ".spdx.json")),
            "sbom_cdx": "sbom/%s.cdx.json" % name,
            "sbom_cdx_sha256": fsha(os.path.join(sbom_dir, name + ".cdx.json")),
        })

meta = {"generator": "syft", "generator_version": syft_ver, "generator_sha256": syft_sha,
        "generator_pin": syft_pin,
        "generator_pin_archive_url": pin_archive_url or None,
        "generator_pin_archive_sha256": pin_archive_sha or None,
        "generator_pin_binary_sha256": pin_binary_sha or None,
        "generator_pin_digest_verified": pin_digest_verified,
        "sbom_formats": ["spdx-json", "cyclonedx-json"],
        "buildinfo_is_full_sbom": False, "source_only_scan_is_layer_proof": False}
if syft_pin_override:
    meta["generator_pin_override"] = True
if gen_epoch:
    meta["generated_epoch"] = int(gen_epoch)
doc = {"subjects": subjects, "metadata": meta}
with open(subjects_out, "w") as fh:
    json.dump(doc, fh, indent=2, sort_keys=True); fh.write("\n")
os.chmod(subjects_out, 0o644)

images = json.load(open(image_json))
payload = [l.strip() for l in open(payload_list) if l.strip()]
meta_assets = []
for root, _dirs, files in os.walk(release_dir):
    for f in sorted(files):
        p = os.path.relpath(os.path.join(root, f), release_dir)
        if p.startswith("delivered-inventory/"):
            continue  # inventory outputs are covered via SBOM-SUBJECTS + SHA256SUMS-FULL
        if p in payload:
            continue
        if p == "SHA256SUMS-FULL":
            continue  # SHA256SUMS-FULL is written AFTER this snapshot — a
            # recorded digest is invalidated by that rewrite, so reruns never
            # converge. Excluding it makes rerun outputs byte-identical to
            # the first run.
        meta_assets.append({"path": p, "sha256": fsha(os.path.join(release_dir, p))})
meta_assets.sort(key=lambda a: a["path"])

inv = {
    "metadata": dict(meta),
    "release_dir": release_dir,
    "payload": [{"subject": p, "kind": "binary",
                 "sha256": next(s["subject_sha256"] for s in subjects if s["subject"] == p)}
                for p in payload],
    "metadata_assets": meta_assets,
    "metadata_assets_note": "metadata_assets lists every non-payload asset EXCEPT "
                            "SHA256SUMS-FULL, which this tool itself rewrites after "
                            "the snapshot (a recorded digest would self-reference and "
                            "break rerun convergence). Consumers that need the sums "
                            "digest must read SHA256SUMS-FULL or sbom-handoff.json "
                            "directly.",
    "images": images,
    "npm_tarballs": [{"subject": s["subject"], "sha256": s["subject_sha256"]}
                     for s in subjects if s["kind"] == "npm-tarball"],
}
with open(inventory_out, "w") as fh:
    json.dump(inv, fh, indent=2, sort_keys=True); fh.write("\n")
os.chmod(inventory_out, 0o644)

cache = []
for rec in images:
    for img in rec["images"]:
        hits = [h for l in img["layers"] for h in l["cache_path_hits"]]
        cache.append({"tar": rec["tar"], "config_sha256": img["config_sha256"],
                      "cache_path_hits": hits,
                      "file_class_receipts": img.get("file_class_receipts", {})})
with open(cache_out, "w") as fh:
    json.dump({"cache_patterns_checked": True, "images": cache}, fh, indent=2, sort_keys=True); fh.write("\n")
os.chmod(cache_out, 0o644)
print("assembled: %d subjects, %d metadata assets, %d image archives" % (len(subjects), len(meta_assets), len(images)))
PYEOF
log "SBOM-SUBJECTS.json + asset-inventory.json written"

# ---------------------------------------------------------------------------
# Stage 5: SHA256SUMS-FULL — covers EVERY payload and metadata asset (and the
# inventory outputs) before signing. SHA256SUMS-FULL cannot cover itself.
# Then the coverage report: legacy-SHA256SUMS delta is REPORTED in
# coverage-report.json, never silently patched.
# ---------------------------------------------------------------------------
FULL="$RELEASE_DIR/SHA256SUMS-FULL"
: > "$WORK/full.tmp"
find "$RELEASE_DIR" -type f ! -path "$OUT_DIR/tmp-*" -print0 2>/dev/null | while IFS= read -r -d '' f; do
    rel=${f#"$RELEASE_DIR"/}
    [ "$rel" = "SHA256SUMS-FULL" ] && continue
    # coverage-report.json is written AFTER this snapshot and describes it
    # (a recorded digest would self-reference); assemble_bundle's refresh
    # covers it. Excluding it here keeps standalone reruns byte-identical
    # from the first run onward.
    [ "$rel" = "delivered-inventory/coverage-report.json" ] && continue
    printf '%s  %s\n' "$(sha_of "$f")" "$rel" >> "$WORK/full.tmp"
done
LC_ALL=C sort -k2 "$WORK/full.tmp" > "$FULL"
chmod 0644 "$FULL"

python3 - "$RELEASE_DIR" "$FULL" "$OUT_DIR/coverage-report.json" <<'PYEOF'
import hashlib, json, os, sys

release_dir, full_path, out = sys.argv[1:4]

def fsha(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for c in iter(lambda: fh.read(1 << 20), b""):
            h.update(c)
    return h.hexdigest()

full = {}
def parse_sums(fh, label):
    """Parse a sha256sums manifest with hard guards: malformed
    entries, digest shapes, oversized lines and path traversal are refused
    with a named failure — never a traceback, never a bytes/existence
    oracle outside the release set."""
    sums = {}
    for lineno, raw in enumerate(fh, 1):
        line = raw.rstrip("\n")
        if not line:
            continue
        if len(line) > 4096:
            raise SystemExit("FAIL: %s line %d: entry exceeds 4096 bytes "
                             "(not a sums manifest)" % (label, lineno))
        parts = line.split("  ", 1)
        if len(parts) != 2:
            raise SystemExit("FAIL: %s line %d: malformed entry (expected "
                             "'<sha256>  <relative path>')" % (label, lineno))
        sha, path = parts
        norm = os.path.normpath(path)
        if os.path.isabs(path) or norm == ".." or norm.startswith("../"):
            raise SystemExit("FAIL: %s entry outside the release set: %s"
                             % (label, path))
        if len(sha) != 64 or not all(c in "0123456789abcdef" for c in sha):
            raise SystemExit("FAIL: %s line %d: digest is not 64 lowercase "
                             "hex chars: %s" % (label, lineno, sha[:12]))
        sums[path] = sha
    return sums

full = parse_sums(open(full_path), "SHA256SUMS-FULL")

missing = [p for p in full if not os.path.isfile(os.path.join(release_dir, p))]
drift = []
for p, sha in full.items():
    fp = os.path.join(release_dir, p)
    if p not in missing and fsha(fp) != sha:
        drift.append(p)

legacy = parse_sums(open(os.path.join(release_dir, "SHA256SUMS")),
                    "SHA256SUMS")

uncovered_by_legacy = sorted(p for p in full if p not in legacy)
extra_in_legacy = sorted(p for p in legacy if p not in full)
report = {
    "sha256sums_full": "SHA256SUMS-FULL",
    "verification_boundaries": {
        "image_layers": "this inventory records OCI digests read from docker-save "
                        "archives only (index, manifest, config, per-layer); "
                        "byte-level layer verification — secrets, forbidden file "
                        "classes, history leaks — is scan_delivered_bytes.sh's "
                        "mandate and is NOT claimed by this report",
        "buildinfo": "go version -m buildinfo provenance is a fallback, never a "
                     "full SBOM; syft is mandatory and enforced before any "
                     "inventory is built",
        "legacy_sums": "legacy SHA256SUMS is never modified by this tool, so "
                       "old-configuration consumers keep verifying against it "
                       "byte-for-byte unchanged; SHA256SUMS-FULL is purely "
                       "additive coverage",
        "metadata_assets_shape": "asset-inventory.json metadata_assets excludes "
                                 "SHA256SUMS-FULL by design (self-referential "
                                 "digest)",
    },
    "covered_total": len(full),
    "payload_covered_by_legacy": sum(1 for p in full if p in legacy),
    "metadata_uncovered_by_legacy": uncovered_by_legacy,
    "legacy_only": extra_in_legacy,
    "legacy_covers_metadata_before_signing": False if uncovered_by_legacy else True,
    "note": "legacy SHA256SUMS (release-artifacts.sh) covers the payload list only; "
            "SHA256SUMS-FULL extends coverage to every payload and metadata asset "
            "pre-signing. Reported, not silently patched.",
    "missing_from_disk": missing,
    "digest_drift": drift,
    "self_covered": False,
}
ok = not missing and not drift
report["ok"] = ok
with open(out, "w") as fh:
    json.dump(report, fh, indent=2, sort_keys=True); fh.write("\n")
os.chmod(out, 0o644)
print("coverage: %d assets; legacy-uncovered metadata: %d; missing: %d; drift: %d"
      % (len(full), len(uncovered_by_legacy), len(missing), len(drift)))
if not ok:
    raise SystemExit("FAIL: SHA256SUMS-FULL coverage inconsistent")
PYEOF

# ---------------------------------------------------------------------------
# Stage 6: fresh builds must leave a verifiable inventory behind (a stale
# inventory immediately after generation is a bug, not a warning).
# Verify-only entrypoint is handled early (no regeneration).
# ---------------------------------------------------------------------------
verify_inventory
log "inventory complete: $OUT_DIR (subjects re-verified against delivered bytes)"
