#!/usr/bin/env bash
# Regenerates all code and fails if any of the given files, or any file under the given directories, changed.
# Works in a dirty tree too: it compares file hashes before and after `just gen`,
# not against git. Usage: scripts/check-drift.sh <path>...   (called by `just check-drift`)
set -euo pipefail

snapshot() {
	for path in "$@"; do
		if [ -e "$path" ]; then find "$path" -type f; fi
	done | LC_ALL=C sort | xargs -r sha256sum
}

before=$(mktemp)
after=$(mktemp)
trap 'rm -f "$before" "$after"' EXIT

snapshot "$@" >"$before"
just gen
snapshot "$@" >"$after"

if diff -q "$before" "$after" >/dev/null; then
	echo "✓ generated code is up to date"
	exit 0
fi

echo "✗ generated code was out of date. 'just gen' has now rewritten it; commit these files:" >&2
diff "$before" "$after" | sed -n 's/^[<>] [0-9a-f]* [ *]//p' | LC_ALL=C sort -u | sed 's/^/    /' >&2
exit 1
