#!/bin/sh
# Builds c/kubernetes for Linux on amd64 and arm64 and writes the two packages
# a server installs, c-kubernetes-<version>.kpkg and v-csi-<version>.kpkg, into
# the given folder (default: plugins/container/kubernetes/dist).
#   KILD              the kild program that packs (default: built from this tree)
#   MINISIGN_KEY      a minisign secret key file without a password: signs the packages. Without it they are
#                     unsigned, and a server loads them only with component.packages.allow_unsigned.
# It writes files and publishes nothing.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
src=$root/plugins/container/kubernetes
out=${1:-$src/dist}
version=$(sed -n 's/^[[:space:]]*Version = "\(.*\)"$/\1/p' "$src/kubernetes.go")
[ -n "$version" ] || { echo "pack-kubernetes.sh: no Version in $src/kubernetes.go" >&2; exit 1; }
if [ -n "${MINISIGN_KEY:-}" ] && ! command -v minisign >/dev/null; then
    echo "pack-kubernetes.sh: MINISIGN_KEY is set, but there is no minisign: apt-get install -y minisign" >&2; exit 1
fi
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export GOFLAGS="${GOFLAGS:-} -buildvcs=false"
if [ -z "${KILD:-}" ]; then
    KILD=$work/kild$(go env GOEXE)
    (cd "$root" && go build -o "$KILD" ./cmd/kild)
fi
mkdir -p "$out"
for arch in amd64 arm64; do
    (cd "$src" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags="-s -w" -o "$work/bin/c-kubernetes-linux-$arch" ./cmd/c-kubernetes)
done
for part in kubernetes csi; do
    mkdir -p "$work/$part"
    cp -R "$work/bin" "$work/$part/"
    sed "s/^version: .*/version: $version/" "$src/package/$part/manifest.yaml" >"$work/$part/manifest.yaml"
    if [ -n "${MINISIGN_KEY:-}" ]; then
        "$KILD" components pack "$work/$part" --sums
        minisign -S -s "$MINISIGN_KEY" -m "$work/$part/SHA256SUMS" </dev/null
    fi
    "$KILD" components pack "$work/$part" -o "$out/$(sed -n 's/^id: \(.*\)\/\(.*\)$/\1-\2/p' "$work/$part/manifest.yaml")-$version.kpkg"
done
ls -l "$out"
