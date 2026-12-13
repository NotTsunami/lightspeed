#!/usr/bin/env bash
# Builds the release archives for one version into dist/:
#
#   scripts/package.sh v1.2.0
#
# One archive per platform, each holding both programs, the example config and
# the docs, plus checksums.txt. The release workflow runs this; it also runs
# locally, given Go and zip.
set -euo pipefail

version="${1:?usage: scripts/package.sh <version, e.g. v1.2.0>}"
targets="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
stamp="github.com/NotTsunami/lightspeed/internal/buildinfo.version=${version}"

cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist

for target in $targets; do
    os="${target%/*}"
    arch="${target#*/}"
    name="lightspeed_${version#v}_${os}_${arch}"
    echo "building ${name}"
    mkdir "dist/${name}"
    # Pure Go, so every target builds from one machine with no C toolchain.
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
        go build -trimpath -ldflags "-s -w -X ${stamp}" -o "dist/${name}/" ./cmd/...
    cp README.md CHANGELOG.md LICENSE config.example.toml "dist/${name}/"
    if [ "$os" = windows ]; then
        (cd dist && zip -q -r "${name}.zip" "${name}")
    else
        tar -C dist -czf "dist/${name}.tar.gz" "${name}"
    fi
    rm -r "dist/${name}"
done

(cd dist && sha256sum lightspeed_* > checksums.txt)
ls -l dist
