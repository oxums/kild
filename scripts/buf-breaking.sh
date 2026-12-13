#!/usr/bin/env bash
# Checks proto/ for breaking changes against the contracts at a git ref.
# Usage: scripts/buf-breaking.sh <ref>   (called by `just breaking`)
#
# The baseline is extracted with `git archive` instead of buf's `.git#ref=` input,
# so any ref git resolves locally works: a branch, origin/<branch> or a commit SHA.
set -euo pipefail

ref=$1
if ! git rev-parse --verify --quiet "$ref^{commit}" >/dev/null; then
	echo "✗ unknown git ref '$ref' (try 'git fetch' or pass another: just breaking <ref>)" >&2
	exit 1
fi

base=$(mktemp -d)
trap 'rm -rf "$base"' EXIT

if ! git cat-file -e "$ref:buf.yaml" 2>/dev/null; then
	echo "· $ref has no contracts (buf.yaml) yet: nothing to compare"
	exit 0
fi
git archive "$ref" buf.yaml proto | tar -x -C "$base"

buf breaking --against "$base"
echo "✓ no breaking changes against $ref"
