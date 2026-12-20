#!/usr/bin/env bash
# AUDIT_DIST_PLATFORMS selects the cross-builds sharing one pinned pack tree.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

PLATFORMS="${AUDIT_DIST_PLATFORMS:-darwin/arm64 darwin/amd64 linux/amd64 linux/arm64}"

mkdir -p dist
python3 scripts/residency_bundle.py --stage dist
install -m 0644 LICENSE NOTICE dist/
VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT=$(git rev-parse --short HEAD 2>/dev/null || echo unknown)
binaries=()
for plat in $PLATFORMS; do
    GOOS=${plat%/*}; GOARCH=${plat#*/}
    name="yb-$VERSION-$GOOS-$GOARCH"
    case " ${binaries[*]-} " in *" $name "*) continue ;; esac
    echo "building dist/$name (CGO_ENABLED=0)"
    CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" go build \
        -trimpath \
        -ldflags "-s -w -X github.com/reireirei/yabanin/pkg/trcli.version=$VERSION -X github.com/reireirei/yabanin/pkg/trcli.commit=$COMMIT" \
        -o "dist/$name" ./cmd/yb || exit 1
    binaries+=("$name")
done
[ -n "${binaries[*]-}" ] || { echo "No yb build platforms selected" >&2; exit 1; }
echo "computing SHA256SUMS"
cd dist
shasum -a 256 "${binaries[@]}" LICENSE NOTICE packs/residency/*.json packs/verticals/*.json packs/emissions/*.json > SHA256SUMS
cat SHA256SUMS
