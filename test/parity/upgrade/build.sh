#!/bin/sh
# Builds the Linux binaries test/parity/upgrade/run.sh upgrades through (WSL has no Go):
#   P0 (commit 2d1f2bb) as 0.0.1, P1 (commit 26a58b9) as 0.1.0, and this tree as
#   0.2.0 (installed) and 0.3.0 (the release `kild update` fetches).
# There are no git tags yet: the old builds come from `git archive <commit>` (no worktree).
# Run from the repo root on Windows (Git Bash):  sh test/parity/upgrade/build.sh
# Settings (env): UPG_OUT (default bin/linux/upgrade), UPG_P0 / UPG_P1 (commits).
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../../.." && pwd)
out=${UPG_OUT:-$root/bin/linux/upgrade}
mkdir -p "$out"
work=$(mktemp -d "${TMPDIR:-/tmp}/kild-ops-upgrade.XXXXXX")
trap 'rm -rf "$work"' EXIT
export GOOS=linux GOARCH=amd64 CGO_ENABLED=0

old() { # name commit version
	mkdir -p "$work/$1"
	git -C "$root" archive "$2" | tar -x -C "$work/$1"
	(cd "$work/$1" && go build -trimpath -buildvcs=false -ldflags "-X main.version=$3" -o "$out/kild-$1" ./cmd/kild)
	echo "kild-$1 = commit $2 as $3"
}
old p0 "${UPG_P0:-2d1f2bb}" 0.0.1
old p1 "${UPG_P1:-26a58b9}" 0.1.0
git -C "$root" show "${UPG_P1:-26a58b9}:scripts/install.sh" >"$out/install-p1.sh" # P1's own installer (WSL may lack git)
for v in 0.2.0 0.3.0; do
	(cd "$root" && go build -trimpath -buildvcs=false -ldflags "-X main.version=$v" -o "$out/kild-$v" ./cmd/kild)
	echo "kild-$v = this tree"
done
echo "Next: MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/test/parity/upgrade/run.sh </dev/null"
