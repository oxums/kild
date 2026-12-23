#!/bin/sh
# Builds the Terraform provider (sdk/terraform) for every system and packs it the way
# the registries and Terraform's filesystem mirrors want it. Run from the repository's root:
#
#   package-terraform.sh <version>     e.g. 0.3.1, without a v
#
# In bin/terraform/ (KILD_TERRAFORM_DIST; not dist/, which goreleaser --clean empties):
#   terraform-provider-kild_<version>_<os>_<arch>.zip with the program terraform-provider-kild_v<version>
#   terraform-provider-kild_<version>_manifest.json
#   terraform-provider-kild_<version>_SHA256SUMS      of the files above, for the registries
# Only those names are read there: https://developer.hashicorp.com/terraform/registry/providers/publishing
# .goreleaser.yaml adds them to Kild's SHA256SUMS, publish-r2.sh uploads them.
set -eu

die() { printf 'package-terraform: %s\n' "$*" >&2; exit 1; }
V=${1:-}
case $V in '' | v* | */* | *' '*) die "the version is \"$V\": give it without a v, e.g. 0.3.1" ;; esac
command -v zip >/dev/null || die "zip is not installed: apt install zip"
OUT=${KILD_TERRAFORM_DIST:-bin/terraform}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
rm -f "${OUT:?}"/terraform-provider-kild_*
TMP=$(mktemp -d)
trap 'rm -rf "${TMP:?}"' EXIT
NAME=terraform-provider-kild
for t in linux/amd64 linux/arm64 linux/arm darwin/amd64 darwin/arm64 windows/amd64 windows/arm64 freebsd/amd64 freebsd/arm64; do
	os=${t%/*} arch=${t#*/} exe=""
	[ "$os" != windows ] || exe=.exe
	bin=$TMP/${NAME}_v$V$exe
	(cd sdk/terraform && CGO_ENABLED=0 GOOS=$os GOARCH=$arch GOFLAGS=-buildvcs=false go build -trimpath -ldflags "-s -w -X main.version=$V" -o "$bin" .) || die "it does not build for $t"
	(cd "$TMP" && zip -qX "$OUT/${NAME}_${V}_${os}_${arch}.zip" "${bin##*/}")
	rm -f "$bin"
done
cp sdk/terraform/terraform-registry-manifest.json "$OUT/${NAME}_${V}_manifest.json"
(cd "$OUT" && sha256sum "${NAME}_${V}_"* >"$TMP/sums" && cp "$TMP/sums" "${NAME}_${V}_SHA256SUMS")
printf 'packed %s archives into %s\n' "$(ls "$OUT"/*.zip | wc -l | tr -d ' ')" "$OUT"
