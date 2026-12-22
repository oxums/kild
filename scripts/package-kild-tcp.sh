#!/bin/sh
# Packs kild-tcp (tools/kild-tcp) into its release archives. Run from the repository's root:
#
#   package-kild-tcp.sh <version> <os> <arch> <command> <window>
#       one archive from two built programs: os linux|darwin|windows, arch amd64|arm64.
#       darwin needs a Mac (codesign, sips, iconutil), windows needs 7z.
#   package-kild-tcp.sh check <version>
#       fails unless all six archives of the version are there; prints their paths
#
# The names are a contract with the API's download list (tcpClient in core/api/ops_tcphttp.go):
# kild-tcp_<version>_<os>_<arch>.tar.gz, .zip for windows. .goreleaser.yaml adds the archives to
# SHA256SUMS, publish-r2.sh uploads them.
#   KILD_TCP_DIST=bin/kild-tcp   where the archives go. Not dist/: goreleaser --clean empties it.
set -eu

die() { printf 'package-kild-tcp: %s\n' "$*" >&2; exit 1; }
OUT=${KILD_TCP_DIST:-bin/kild-tcp}

archive() { # archive <version> <os> <arch>
	case $2 in windows) printf 'kild-tcp_%s_%s_%s.zip' "$@" ;; *) printf 'kild-tcp_%s_%s_%s.tar.gz' "$@" ;; esac
}

if [ "${1:-}" = check ]; then
	[ $# -eq 2 ] && [ -n "$2" ] || die "usage: package-kild-tcp.sh check <version>"
	missing=""
	for os in linux darwin windows; do
		for arch in amd64 arm64; do
			f=$OUT/$(archive "$2" "$os" "$arch")
			if [ -s "$f" ]; then printf '%s\n' "$f"; else missing="$missing ${f##*/}"; fi
		done
	done
	[ -z "$missing" ] || die "$OUT has no$missing. A release needs all six kild-tcp archives: see the kild-tcp jobs of .github/workflows/release.yml, and re-run the ones that failed."
	exit 0
fi

[ $# -eq 5 ] || die "usage: package-kild-tcp.sh <version> <os> <arch> <command> <window>, or: check <version>"
VERSION=$1 OS=$2 ARCH=$3 COMMAND=$4 WINDOW=$5
case $VERSION in '' | v* | */*) die "the version is \"$VERSION\": give it without a v, e.g. 0.3.1" ;; esac
case $OS in linux | darwin | windows) ;; *) die "unknown system \"$OS\": linux, darwin or windows" ;; esac
case $ARCH in amd64 | arm64) ;; *) die "unknown architecture \"$ARCH\": amd64 or arm64" ;; esac
for f in "$COMMAND" "$WINDOW"; do
	[ -s "$f" ] || die "\"$f\" is missing or empty: did its cargo build run, with this target directory?"
done
# Both Mac builds come from one Mac, which starts only its own kind: of the other one the architecture is checked.
CPU=$ARCH
if [ "$OS" = darwin ]; then
	CPU=$(uname -m | sed 's/x86_64/amd64/')
	want=$(printf '%s' "$ARCH" | sed 's/amd64/x86_64/')
	for f in "$COMMAND" "$WINDOW"; do
		got=$(lipo -archs "$f") || die "$f is not a Mac program"
		[ "$got" = "$want" ] || die "$f is for $got, not for $want: build it with --target"
	done
fi
if [ "$CPU" = "$ARCH" ]; then
	got=$("$COMMAND" version) || die "$COMMAND does not start on this machine"
	[ "$(printf '%s' "$got" | tr -d '\r')" = "kild-tcp $VERSION" ] || die "$COMMAND calls itself \"$got\", not \"kild-tcp $VERSION\": build it with KILD_TCP_VERSION=$VERSION"
fi
if [ "$OS" = linux ] && ldd "$COMMAND" 2>&1 | grep -q '=>'; then
	die "$COMMAND needs shared libraries: build it for a musl target, so it runs on every distribution"
fi

TMP=$(mktemp -d)
trap 'rm -rf "${TMP:?}"' EXIT
ASSETS=tools/kild-tcp/packaging
NAME=$(archive "$VERSION" "$OS" "$ARCH")
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
rm -f "${OUT:?}/${NAME:?}"
EXE=""
if [ "$OS" = windows ]; then EXE=.exe; fi
cp "$ASSETS/README.txt" "$TMP/README.txt"
cp "$COMMAND" "$TMP/kild-tcp$EXE"
chmod 755 "$TMP/kild-tcp$EXE"

case $OS in
darwin)
	# A bare program opens a Terminal window from Finder, so the window is a bundle.
	APP="$TMP/Kild TCP.app"
	ICONS="$TMP/icon.iconset" # not packed
	mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" "$ICONS"
	cp "$WINDOW" "$APP/Contents/MacOS/kild-tcp-window"
	chmod 755 "$APP/Contents/MacOS/kild-tcp-window"
	sed "s/@VERSION@/${VERSION%%[-+]*}/g" "$ASSETS/Info.plist" >"$APP/Contents/Info.plist" # Apple takes numbers only
	for s in 16 32 128 256 512; do
		sips -z $s $s assets/icon.png --out "$ICONS/icon_${s}x$s.png" >/dev/null
		sips -z $((s * 2)) $((s * 2)) assets/icon.png --out "$ICONS/icon_${s}x$s@2x.png" >/dev/null
	done
	iconutil -c icns -o "$APP/Contents/Resources/icon.icns" "$ICONS"
	# Ad hoc ("-"): Apple silicon refuses unsigned programs. It is no Developer ID, so Gatekeeper
	# still asks (site/src/content/docs/guides/releasing.mdx).
	codesign --force --sign - "$TMP/kild-tcp"
	codesign --force --sign - "$APP"
	codesign --verify --strict "$APP"
	codesign --verify --strict "$TMP/kild-tcp"
	COPYFILE_DISABLE=1 tar --uid 0 --gid 0 -C "$TMP" -czf "$OUT/$NAME" README.txt kild-tcp "Kild TCP.app"
	;;
linux)
	cp "$WINDOW" "$TMP/kild-tcp-window"
	chmod 755 "$TMP/kild-tcp-window"
	tar --owner=0 --group=0 --numeric-owner -C "$TMP" -czf "$OUT/$NAME" README.txt kild-tcp kild-tcp-window
	;;
windows)
	cp "$WINDOW" "$TMP/kild-tcp-window.exe"
	! command -v cygpath >/dev/null || OUT=$(cygpath -m "$OUT") # 7z is a Windows program
	(cd "$TMP" && 7z a -tzip -bso0 -bsp0 "$OUT/$NAME" README.txt kild-tcp.exe kild-tcp-window.exe)
	;;
esac
printf 'packed %s/%s\n' "$OUT" "$NAME"
