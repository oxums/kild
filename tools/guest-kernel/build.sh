#!/bin/sh
# Builds the kernel Kild's microVMs boot (D357, README.md).
#
#   sh build.sh <amd64|arm64> <out dir> [linux-<version>.tar.xz]
#
# Writes to the out dir:
#   kild-guest-kernel-<version>-<arch>          vmlinux on amd64, Image on arm64
#   kild-guest-kernel-<version>-<arch>.sha256
#   kild-guest-kernel-<version>-<arch>.config   the configuration it was built with
#
# Runs on Linux of the same architecture: no cross build. The third argument
# is a downloaded source archive, for building without internet; its checksum
# is checked too. Environment:
#   JOBS          compilers at once (default: one per processor)
#   TMPDIR        where the sources are unpacked (default: /tmp)
#   MIN_FREE_MB   free space asked for there (default: 6000)
set -eu

# To update: README.md, "Updating".
VERSION=6.18.70
SHA256=92226180b2aebb92a50e71842f84d94d032ac5bbca38adbb9fd975ddeba4c31c # https://cdn.kernel.org/pub/linux/kernel/v6.x/sha256sums.asc
URL="https://cdn.kernel.org/pub/linux/kernel/v${VERSION%%.*}.x/linux-$VERSION.tar.xz"
PACKAGES="build-essential flex bison bc libelf-dev xz-utils curl"

fail() {
	echo "build.sh: $*" >&2
	exit 1
}

usage="usage: sh build.sh <amd64|arm64> <out dir> [linux-$VERSION.tar.xz]"
if [ $# -lt 2 ] || [ $# -gt 3 ]; then fail "$usage"; fi
arch=$1
here=$(cd "$(dirname "$0")" && pwd)

case $arch in
amd64) machine=x86_64 target=vmlinux built=vmlinux ;;
arm64) machine=aarch64 target=Image built=arch/arm64/boot/Image ;;
*) fail "there is no guest kernel for \"$arch\", only for amd64 and arm64. $usage" ;;
esac
[ "$(uname -s)" = Linux ] || fail "a kernel can only be built on Linux, and this is $(uname -s). Run it on a Linux machine, or push the change: .github/workflows/microvm-guest.yml builds it"
[ "$(uname -m)" = "$machine" ] || fail "this machine is $(uname -m), and there is no cross build: build $arch on a $machine machine (GitHub: ubuntu-latest is amd64, ubuntu-24.04-arm is arm64)"

missing=
for tool in make gcc ld strip readelf flex bison bc perl xz tar curl sha256sum; do
	command -v "$tool" >/dev/null 2>&1 || missing="$missing $tool"
done
# objtool, which the x86_64 build runs, reads object files with libelf.
if command -v gcc >/dev/null 2>&1 && ! echo '#include <gelf.h>' | gcc -E - >/dev/null 2>&1; then missing="$missing gelf.h"; fi
[ -z "$missing" ] || fail "these programs or headers are missing:$missing. Install them: sudo apt-get update && sudo apt-get install -y $PACKAGES"

mkdir -p "$2" || fail "the out dir $2 could not be made: choose a directory you can write to"
out=$(cd "$2" && pwd)
archive=
if [ $# -eq 3 ]; then
	[ -f "$3" ] || fail "$3 is not a file: give the path of linux-$VERSION.tar.xz, or leave it out to download it"
	archive=$(cd "$(dirname "$3")" && pwd)/$(basename "$3")
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/kild-guest-kernel.XXXXXX") || fail "no temporary directory could be made in ${TMPDIR:-/tmp}: set TMPDIR to a directory you can write to"
trap 'rm -rf "$work"' EXIT
trap 'exit 130' INT TERM

min=${MIN_FREE_MB:-6000}
free=$(df -Pm "$work" | awk 'NR == 2 { print $4 }')
[ "$free" -ge "$min" ] || fail "$free MB are free in ${TMPDIR:-/tmp} and the build needs about $min MB (MIN_FREE_MB): free some space, or set TMPDIR to a directory on a larger disk"

if [ -z "$archive" ]; then
	archive=$work/linux.tar.xz
	echo "Downloading $URL"
	curl -fsSL --retry 3 --connect-timeout 30 -o "$archive" "$URL" ||
		fail "$URL could not be downloaded (see above). Without internet, download it elsewhere and give its path as the third argument"
fi
sum=$(sha256sum "$archive" | cut -d' ' -f1)
[ "$sum" = "$SHA256" ] || fail "$archive has the checksum $sum and not $SHA256, so it is not the source this script was written for. A broken download: run it again. A new version: see Updating in README.md"

mkdir "$work/linux"
tar -xJf "$archive" -C "$work/linux" --strip-components=1 --no-same-owner || fail "$archive could not be unpacked to $work (see above): is the disk full?"
cd "$work/linux"

# The same input gives the same file: Documentation/kbuild/reproducible-builds.rst.
# The date is the release's, which every file in the archive carries. The
# compiler's version is part of the kernel, so only the same gcc gives the same sum.
unset CFLAGS CPPFLAGS LDFLAGS KCFLAGS KCPPFLAGS KAFLAGS MAKEFLAGS LOCALVERSION KCONFIG_CONFIG CROSS_COMPILE ARCH SOURCE_DATE_EPOCH || true
export LC_ALL=C TZ=UTC
KBUILD_BUILD_TIMESTAMP=$(date -u -r Makefile)
export KBUILD_BUILD_TIMESTAMP KBUILD_BUILD_USER=kild KBUILD_BUILD_HOST=kild KBUILD_BUILD_VERSION=1

set -- "$here/kild.config" "$here/kild-$arch.config"

# With modules off, an option on "m" becomes "y" without a word: kild*.config has to decide about each.
undecided=
# shellcheck disable=SC2013 # option names hold no spaces
for option in $(sed -n 's/^CONFIG_\([A-Za-z0-9_]*\)=m$/\1/p' "$here/base-$arch.config" "$here/base-ci.config"); do
	grep -qE "^(# )?CONFIG_${option}[= ]" "$@" || undecided="$undecided $option"
done
[ -z "$undecided" ] || fail "the base configuration has these options as modules, and this kernel has no modules:$undecided. Turn each on or off in kild.config"

# For an option set twice Kconfig takes the last one (and warns).
cat "$here/base-$arch.config" "$here/base-ci.config" "$@" >.config
make olddefconfig

# olddefconfig drops what does not fit without failing, so compare.
find . -name 'Kconfig*' -exec sed -n 's/^[[:space:]]*\(menu\)\{0,1\}config[[:space:]]\{1,\}\([A-Za-z0-9_]\{1,\}\).*/\2/p' {} + | sort -u >"$work/options"
wrong=0
while IFS= read -r line; do
	case $line in
	CONFIG_*=*)
		option=${line%%=*}
		if grep -qxF "$line" .config; then continue; fi
		;;
	'# CONFIG_'*' is not set')
		option=${line#\# }
		option=${option%% *}
		if ! grep -q "^$option=" .config && grep -qx "${option#CONFIG_}" "$work/options"; then continue; fi
		;;
	'' | '#'*) continue ;;
	*) fail "kild.config or kild-$arch.config has a line that is not a setting: $line" ;;
	esac
	wrong=$((wrong + 1))
	if grep -qx "${option#CONFIG_}" "$work/options"; then
		got=$(grep -E "^$option=|^# $option is not set" .config || echo "nothing: something it depends on is missing")
	else
		got="nothing: Linux $VERSION has no such option"
	fi
	echo "  asked: $line" >&2
	echo "    got: $got" >&2
done <<EOF
$(cat "$@")
EOF
[ "$wrong" -eq 0 ] || fail "$wrong of the settings above did not end up as asked. Look each up in https://github.com/gregkh/linux/tree/v$VERSION (\"depends on\", \"select\") and correct kild.config or kild-$arch.config"
echo "All settings of kild.config and kild-$arch.config are in place."

make -j"${JOBS:-$(nproc)}" "$target" || fail "the kernel did not build (see the first error above). Killed without an error message means out of memory: set JOBS lower"

name=kild-guest-kernel-$VERSION-$arch
if [ "$arch" = amd64 ]; then
	strip -o "$out/$name" "$built"
	# Firecracker starts an uncompressed kernel through this note; strip has to leave it.
	readelf -nW "$out/$name" | grep -q Xen || fail "$out/$name has no PVH note, so Firecracker cannot start it the PVH way: is CONFIG_PVH off, or did strip remove .notes?"
else
	cp "$built" "$out/$name"
	# The arm64 boot protocol's magic number (Documentation/arch/arm64/booting.rst).
	[ "$(dd if="$out/$name" bs=1 skip=56 count=4 2>/dev/null)" = ARMd ] || fail "$out/$name is not an uncompressed arm64 Image, the only kind Firecracker starts"
fi
chmod 644 "$out/$name"
cp .config "$out/$name.config"
cd "$out"
sha256sum "$name" >"$name.sha256"
ls -l "$name"
cat "$name.sha256"
