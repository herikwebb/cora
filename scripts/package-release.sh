#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || ! $1 =~ ^v0\.1\.0-alpha\.(0|[1-9][0-9]*)$ ]]; then
  echo "Usage: $0 v0.1.0-alpha.N" >&2
  exit 2
fi

cd "$(git rev-parse --show-toplevel)"
version=$1
sha=$(git rev-parse HEAD)
built=$(date -u +%Y-%m-%dT%H:%M:%SZ)
host="$(go env GOHOSTOS)/$(go env GOHOSTARCH)"

# Refuse to mix old assets into a new release. Ship only tracked documentation.
mkdir dist
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
git archive "$sha" README.md docs examples prompts/review-writing.md | tar -xf - -C "$stage"

for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  CGO_ENABLED=0 GOOS=${target%/*} GOARCH=${target#*/} \
    make build VERSION="$version" SOURCE_SHA="$sha" BUILD_TIME="$built"
  if [[ $target == "$host" ]]; then
    bin/cora --version | grep -Fx "cora version $version (source $sha, built $built)"
  fi
  cp bin/cora "$stage/cora"
  tar -czf "dist/cora_${version#v}_${target/\//_}.tar.gz" -C "$stage" \
    cora README.md docs examples prompts/review-writing.md
done

cd dist
sha256sum cora_*.tar.gz > SHA256SUMS
