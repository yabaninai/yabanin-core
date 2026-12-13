#!/usr/bin/env bash
# Fingerprint paths, octal modes and content hashes in byte order. The schema marker
# invalidates old stamps when the encoding changes. GNU stat -f reports filesystem
# usage, so only use that mode flag with BSD stat.
set -euo pipefail

# Bump on ANY change that alters the hash input or its encoding.
FP_SCHEMA_VERSION="fpv2"

# fp_detect_stat_flavor: print "gnu" when stat understands GNU format strings
# (`stat -c FMT`), "bsd" when it understands BSD format strings (`stat -f FMT`),
# "unknown" when neither works (we then fail loudly instead of hashing garbage).
fp_detect_stat_flavor() {
  if stat -c '%a' / >/dev/null 2>&1; then
    printf 'gnu\n'
  elif stat -f '%Lp' / >/dev/null 2>&1; then
    printf 'bsd\n'
  else
    printf 'unknown\n'
  fi
}

# fp_file_mode <path>: permission bits in octal (644, 4755, ...) for the stat
# flavor detected by fp_detect_stat_flavor (caller sets $FP_STAT_FLAVOR).
fp_file_mode() {
  case "$FP_STAT_FLAVOR" in
    gnu) stat -c '%a' "$1" ;;
    bsd) stat -f '%Lp' "$1" ;;
    *)
      echo "build-fingerprint: no supported stat flavor (need GNU 'stat -c FMT' or BSD 'stat -f FMT')" >&2
      return 1
      ;;
  esac
}

# fp_fingerprint <path>...: one sha256 hex line over the deterministic input.
fp_fingerprint() {
  {
    printf 'fp-schema=%s\n' "$FP_SCHEMA_VERSION"
    (
      for p in "$@"; do
        if [ -f "$p" ] || [ -d "$p" ]; then
          find "$p" -type f
        else
          echo "build-fingerprint: path not found: $p" >&2
          exit 1
        fi
      done
    ) | LC_ALL=C sort | while IFS= read -r f; do
      # Assignment (not an inline substitution) so a failed stat aborts the
      # fingerprint under set -e instead of hashing an empty mode silently.
      mode="$(fp_file_mode "$f")"
      printf '%s %s ' "$f" "$mode"
      shasum -a 256 "$f" | cut -d' ' -f1
      printf '\n'
    done
  } | shasum -a 256 | cut -d' ' -f1
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  if [ "$#" -lt 1 ]; then
    echo "usage: build-fingerprint.sh <path>..." >&2
    exit 2
  fi
  FP_STAT_FLAVOR="$(fp_detect_stat_flavor)"
  fp_fingerprint "$@"
fi
