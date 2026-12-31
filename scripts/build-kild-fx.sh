#!/bin/sh
# Build kild-fx, which runs fx in a coding sandbox (cmd/kild-fx, D457), for the processors that fx has, into
# core/coding/fxbin, which kild embeds. Run it before `go build ./cmd/kild`: without them kild works too, and coding
# tasks use Kild's own agent.
set -eu
cd "$(dirname "$0")/.."
out=core/coding/fxbin
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for arch in amd64 arm64; do
	GOFLAGS= CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$tmp/kild-fx" ./cmd/kild-fx
	gzip -9 -n -c "$tmp/kild-fx" >"$out/kild-fx-$arch.gz"
done
echo "build-kild-fx: wrote $out"
