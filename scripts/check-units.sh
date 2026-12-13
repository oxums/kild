#!/bin/sh
# Asserts that scripts/install.sh, rendering with default paths, produces exactly
# deploy/systemd/kild.service, kild-agent.service,
# kild-docker-forward.service, kild-update.service and kild-update.path, so the canonical units and
# what the installer writes never drift.
#   sh scripts/check-units.sh           check (exit 1 and a diff on drift)
#   sh scripts/check-units.sh --write   regenerate the files from install.sh
# Runs anywhere with a POSIX sh (Linux, macOS, Git Bash): --print-unit needs no
# root and touches nothing. Renders with a clean environment so KILD_* variables
# of the caller do not leak in.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
rc=0
for kind in server agent docker-forward update update-path; do
	file=$root/deploy/systemd/kild.service
	[ "$kind" = server ] || file=$root/deploy/systemd/kild-$kind.service
	[ "$kind" = update-path ] && file=$root/deploy/systemd/kild-update.path
	want=$(env -i PATH="$PATH" sh "$root/scripts/install.sh" --print-unit "$kind")
	if [ "${1:-}" = --write ]; then
		printf '%s\n' "$want" >"$file"
		echo "wrote $file"
	elif [ "$(cat "$file" 2>/dev/null)" != "$want" ]; then
		echo "DRIFT: $file differs from: sh scripts/install.sh --print-unit $kind" >&2
		printf '%s\n' "$want" | diff -u "$file" - >&2 || true
		echo "fix: sh scripts/check-units.sh --write (after checking the change is intended)" >&2
		rc=1
	else
		echo "ok   $file"
	fi
done
exit $rc
