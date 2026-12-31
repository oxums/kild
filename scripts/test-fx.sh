#!/bin/sh
# Coding tasks with the real fx (fx.sh, D457): the oldest release that Kild takes (fxOldest in core/coding/fx.go) and the
# newest that it was tested with. Each does a task with tool calls to its pull request, goes on with the next message, reads
# what is said while it works, learns what it did not hear, is stopped and cancelled in the middle of a command, and has a
# model that fails. The model is made up (ai/fake), behind Kild's gateway; the sandbox's commands run on this machine, in
# folders of the test. Linux on x86_64 or arm64; needs git, curl and Go.
#   sh scripts/test-fx.sh            both releases
#   sh scripts/test-fx.sh 0.0.21     one
# A new release: add its version and the sums of its two archives (<archive>.sha256 beside them on GitHub).
set -eu
cd "$(dirname "$0")/.."
sums='0.0.20 x86_64 20bd61ac3d0558344d540f114d05088fc9f9f4cfeacfed394e785c9ac5af684a
0.0.20 aarch64 cbe0e41a57e031d841f333a83ca18acc3dd0a33943ecbe91a428420a6adb72c8
0.0.21 x86_64 60aed37d851e524c262187e4b7a3403ed6a85581f0dbf735a1f71b01467a22b1
0.0.21 aarch64 4577b9ee7bdd052a4ff77301b7205ddf39fad1ad7060a1535e9a9b18ef015bfa'
arch=$(uname -m)
[ "$(uname -s)" = Linux ] || { echo "test-fx: this needs Linux: a sandbox's commands run on this machine" >&2; exit 1; }
[ $# -gt 0 ] || set -- 0.0.20 0.0.21
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
fx=
for v in "$@"; do
	sum=$(printf '%s\n' "$sums" | awk -v v="$v" -v a="$arch" '$1 == v && $2 == a {print $3}')
	[ -n "$sum" ] || { echo "test-fx: no checksum of fx $v for $arch here: add it to scripts/test-fx.sh" >&2; exit 1; }
	mkdir "$dir/$v"
	curl -fsSL --retry 3 -o "$dir/fx.tar.gz" "https://github.com/vercel-labs/fx/releases/download/v$v/fx-linux-$arch.tar.gz"
	echo "$sum  $dir/fx.tar.gz" | sha256sum -c - >/dev/null || { echo "test-fx: fx $v is not the file that was pinned" >&2; exit 1; }
	tar -xzf "$dir/fx.tar.gz" -C "$dir/$v" fx
	fx="$fx $dir/$v/fx"
done
sh scripts/build-kild-fx.sh
KILD_TEST_FX="$fx" go test -count=1 -v -timeout 10m -run '^TestFx(DoesTheWork|FollowUp|Steer|SteerStop|CatchesUp|Stop|Cancel|ModelFails)$' ./core/coding/
