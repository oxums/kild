#!/bin/sh
# Build kild-folders, which fills and packs the cache folders of builds (cmd/kild-folders, D470), into
# plugins/builder/internal/bk/foldersbin, which kild embeds. Run it before `go build ./cmd/kild`: without it kild works
# too, and builds start with empty cache folders on a new machine, as they did before.
set -eu
cd "$(dirname "$0")/.."
out=plugins/builder/internal/bk/foldersbin
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for arch in amd64 arm64 riscv64; do
	GOFLAGS= CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$tmp/kild-folders" ./cmd/kild-folders
	gzip -9 -n -c "$tmp/kild-folders" >"$out/kild-folders-$arch.gz"
done
echo "build-kild-folders: wrote $out"
