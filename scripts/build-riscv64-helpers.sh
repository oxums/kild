#!/usr/bin/env bash
# Builds the programs whose makers publish no riscv64 build but whose source compiles for it
# (D378): VictoriaMetrics, VictoriaLogs, VictoriaTraces and Grype, all in Go without cgo and under the
# Apache License 2.0. From the tags core/helpers/manifest.json pins, with the makers' own flags and
# file names, into <out>/*.tar.gz with the licence in each, SHA256SUMS, and manifest.json: the
# "linux/riscv64" entries to paste into core/helpers/manifest.json.
#
#   scripts/build-riscv64-helpers.sh <out> <address the files will be published under>
#
# .github/workflows/victoria-riscv.yml runs it. Needs git, Go, jq and Linux with QEMU for riscv64
# (or a riscv64 machine), because every program has to start before it is packed.
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:?say where to: scripts/build-riscv64-helpers.sh <out> <address>} BASE=${2:?and the address they are published under}
mkdir -p "$OUT" && OUT=$(cd "$OUT" && pwd)
WORK=$(mktemp -d)
trap 'chmod -R u+w "$WORK" 2>/dev/null; rm -rf "$WORK"' EXIT
export GOOS=linux GOARCH=riscv64 CGO_ENABLED=0 GOTOOLCHAIN=auto # each says which Go it needs
echo '{}' >"$OUT/manifest.json"

version() { jq -er --arg n "$1" '.helpers[] | select(.name == $n).version' core/helpers/manifest.json; }

# build HELPER REPOSITORY PACKAGE PROGRAM ARCHIVE LDFLAGS [TAGS]
build() {
  local name=$1 repo=$2 pkg=$3 bin=$4 archive=$5 ld=$6 tags=${7:-} v src commit said
  v=$(version "$name") src=$WORK/$name
  git -c advice.detachedHead=false clone --quiet --depth 1 --branch "v$v" "https://github.com/$repo" "$src"
  commit=$(git -C "$src" rev-parse HEAD)
  echo "$name $v: $repo at $commit"
  head -n 3 "$src/LICENSE" | grep -q 'Apache License' || { echo "::error::$repo v$v is no longer under the Apache License: do not publish a build before somebody read the new one"; exit 1; }
  mkdir -p "$WORK/$name.out"
  ld=${ld//@VERSION@/$v} ld=${ld//@COMMIT@/$commit}
  (cd "$src" && go build -trimpath -tags "$tags" -ldflags "$ld" -o "$WORK/$name.out/$bin" "$pkg")
  # VictoriaMetrics' programs take one dash, Grype two; Go's flag package reads both.
  said=$("$WORK/$name.out/$bin" --version 2>&1) || { echo "::error::$name does not start on riscv64: $said"; exit 1; }
  case $said in *"$v"*) ;; *) echo "::error::$name says it is \"$said\", not $v"; exit 1 ;; esac
  cp "$src/LICENSE" "$WORK/$name.out/"
  archive=${archive//@VERSION@/$v}
  tar --owner=0 --group=0 --numeric-owner --mtime='2000-01-01 00:00Z' --sort=name -C "$WORK/$name.out" -cf - "$bin" LICENSE | gzip -n -9 >"$OUT/$archive"
  jq --arg n "$name" --arg v "$v" --arg url "$BASE/$archive" --arg bin "$bin" --arg sum "$(sha256sum <"$OUT/$archive" | cut -d' ' -f1)" \
    --argjson size "$(stat -c %s "$OUT/$archive")" --argjson unpacked "$(du -bc "$WORK/$name.out/$bin" "$WORK/$name.out/LICENSE" | awk 'END { print $1 }')" \
    '. + {($n + " " + $v): {"linux/riscv64": {url: $url, sha256: $sum, size: $size, unpacked: $unpacked, archive: "tar.gz", files: [$bin]}}}' \
    "$OUT/manifest.json" >"$WORK/manifest.json"
  mv "$WORK/manifest.json" "$OUT/manifest.json"
}

INFO=github.com/VictoriaMetrics/VictoriaMetrics/lib/buildinfo.Version # also in VictoriaLogs and VictoriaTraces, which vendor it
for one in "victoria-metrics VictoriaMetrics/VictoriaMetrics" "victoria-logs VictoriaMetrics/VictoriaLogs" "victoria-traces VictoriaMetrics/VictoriaTraces"; do
  read -r name repo <<<"$one"
  build "$name" "$repo" "./app/$name" "$name-prod" "$name-linux-riscv64-v@VERSION@.tar.gz" "-s -w -X $INFO=$name-kild-tags-v@VERSION@-@COMMIT@"
done
build grype anchore/grype ./cmd/grype grype "grype_@VERSION@_linux_riscv64.tar.gz" "-s -w -X main.version=@VERSION@ -X main.gitCommit=@COMMIT@" "containers_image_openpgp exclude_graphdriver_btrfs"
(cd "$OUT" && sha256sum -- *.tar.gz >SHA256SUMS && cat SHA256SUMS manifest.json)
