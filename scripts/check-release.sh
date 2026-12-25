#!/bin/sh
# Checks a GoReleaser dist/ before anything of it is signed off or published: every archive of kild
# and kild-cli that a release has to have is there and in SHA256SUMS with the right sum, and the
# riscv64 ones hold a riscv64 program. Anything missing stops the release.
#
#   sh scripts/check-release.sh <dist> [version]     version: default, the one of the archives
#   sh scripts/check-release.sh --self-test          with made-up archives (no build needed)
set -eu

die() { printf '%s%s\n' "${GITHUB_ACTIONS:+::error::}" "check-release: $*" >&2; exit 1; }

# Every archive, by the name install.sh, install.ps1 and the self-updates ask for.
names() {
	for a in amd64 arm64 riscv64; do
		echo "kild_$1_linux_$a.tar.gz"
		echo "kild-cli_$1_linux_$a.tar.gz"
	done
	for a in amd64 arm64; do echo "kild-cli_$1_windows_$a.zip"; done
	echo "kild-cli_$1_darwin_arm64.tar.gz" # Apple silicon only: Kild is not built for Intel Macs
}

check() {
	dist=$1 v=${2:-}
	[ -f "$dist/SHA256SUMS" ] || die "$dist/SHA256SUMS is missing: run goreleaser first (just release-snapshot, or goreleaser release --clean --skip=publish)."
	if [ -z "$v" ]; then
		v=$(sed -n 's/^[0-9a-f]*  kild_\(.*\)_linux_amd64\.tar\.gz$/\1/p' "$dist/SHA256SUMS" | head -n 1)
		[ -n "$v" ] || die "$dist/SHA256SUMS names no kild_<version>_linux_amd64.tar.gz: did the kild build of .goreleaser.yaml run?"
	fi
	n=0
	for f in $(names "$v"); do
		[ -f "$dist/$f" ] || die "$dist has no $f, so nothing is published: does .goreleaser.yaml still build it, and does the tag match the version $v?"
		grep -qxF "$(sha256sum <"$dist/$f" | cut -d' ' -f1)  $f" "$dist/SHA256SUMS" ||
			die "$dist/SHA256SUMS does not have $f with its sum, so nothing is published: an update to it would be refused. Look at checksum and archives in .goreleaser.yaml."
		n=$((n + 1))
	done
	for p in 'kild_.*_amd64\.deb' 'kild_.*_arm64\.deb' 'kild_.*_riscv64\.deb' 'kild-.*\.x86_64\.rpm' 'kild-.*\.aarch64\.rpm' 'kild-.*\.riscv64\.rpm'; do
		grep -qE "^[0-9a-f]{64}  $p\$" "$dist/SHA256SUMS" || die "$dist/SHA256SUMS has no package like $p, so nothing is published: look at nfpms in .goreleaser.yaml."
	done
	for f in "kild_${v}_linux_riscv64.tar.gz" "kild-cli_${v}_linux_riscv64.tar.gz"; do
		# ELF header: 7f 45 4c 46, class 02 (64-bit); e_machine at byte 18 is f3 00 (243, RISC-V).
		h=$(tar -xzOf "$dist/$f" kild | od -An -tx1 -N20 | tr -d ' \n')
		case $h in
		7f454c4602*f300) ;;
		*) die "the program in $f is not one for 64-bit RISC-V (its header: ${h:-empty}): look at goarch in .goreleaser.yaml." ;;
		esac
	done
	echo "check-release: SHA256SUMS of $v covers all $n archives of kild and kild-cli, and the packages"
}

self_test() {
	t=$(mktemp -d)
	trap 'rm -rf "$t"' EXIT
	mkdir "$t/dist"
	printf '\177ELF\002\001\001\0\0\0\0\0\0\0\0\0\002\0\363\0' >"$t/kild"
	for f in $(names 1.2.3); do tar -czf "$t/dist/$f" -C "$t" kild; done
	for a in amd64 arm64 riscv64; do : >"$t/dist/kild_1.2.3_$a.deb"; done
	for a in x86_64 aarch64 riscv64; do : >"$t/dist/kild-1.2.3-1.$a.rpm"; done
	(cd "$t/dist" && sha256sum --text -- *) >"$t/SHA256SUMS"
	cp "$t/SHA256SUMS" "$t/dist/"
	sh "$0" "$t/dist" >/dev/null || die "self-test: a whole release is refused"
	refused() { # WHAT
		if sh "$0" "$t/dist" 1.2.3 2>/dev/null; then die "self-test: $1 passes"; fi
	}
	grep -v 'kild_1.2.3_linux_riscv64' "$t/SHA256SUMS" >"$t/dist/SHA256SUMS"
	refused "SHA256SUMS without the riscv64 archive"
	grep -v 'riscv64\.rpm' "$t/SHA256SUMS" >"$t/dist/SHA256SUMS"
	refused "SHA256SUMS without the riscv64 package"
	cp "$t/SHA256SUMS" "$t/dist/"
	mv "$t/dist/kild-cli_1.2.3_linux_riscv64.tar.gz" "$t/"
	refused "a missing archive"
	printf '\177ELF\002\001\001\0\0\0\0\0\0\0\0\0\002\0\076\0' >"$t/kild" # x86-64
	tar -czf "$t/dist/kild-cli_1.2.3_linux_riscv64.tar.gz" -C "$t" kild
	(cd "$t/dist" && rm SHA256SUMS && sha256sum --text -- *) >"$t/SHA256SUMS"
	cp "$t/SHA256SUMS" "$t/dist/"
	refused "an x86-64 program in the riscv64 archive"
	echo "check-release: self-test passed"
}

case ${1:-} in
--self-test) self_test ;;
'') die "say which folder: sh scripts/check-release.sh dist" ;;
*) check "$@" ;;
esac
