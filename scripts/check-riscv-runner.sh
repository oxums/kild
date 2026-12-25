#!/bin/sh
# riscv.yml can run on machines of the RISE project (the repository variable KILD_RISCV_RUNNER, D378). The
# owner's condition: no secret and no token that can write ever gets there. GitHub hands a job only what its
# workflow names, so this checks what riscv.yml names, and that no other workflow goes to those machines.
#
#   sh scripts/check-riscv-runner.sh [folder with the workflows]      ci.yml runs it, on GitHub's own machines
set -eu
cd "$(dirname "$0")/.."
dir=${1:-.github/workflows} bad=0
f=$dir/riscv.yml
no() { echo "check-riscv-runner: $*" >&2; bad=1; }
# Without comments, for what is allowed to be named in one. GitHub fills in \${{ }} everywhere, also in a
# shell comment, so those are looked for in the whole file.
code() { sed 's/^[[:space:]]*#.*//; s/[[:space:]]#.*//' "$1"; }

[ -f "$f" ] || { echo "check-riscv-runner: $f is missing" >&2; exit 1; }
found=$(grep -nEi '\$\{\{[^}]*(secret|token|github *\)|tojson)' "$f") &&
	no "$f hands a secret or a token to somebody else's machine:
$found"
found=$(code "$f" | grep -nEi 'secrets[.:[]|github\.token|id-token|inherit|write|pull_request_target|workflow_run|environment:') &&
	no "$f runs on somebody else's machines, so it may not name a secret, a token, an environment or a right to write. Move the job that needs it to another workflow. Found:
$found"
[ "$(code "$f" | grep -c 'permissions:')" = 1 ] && code "$f" | grep -A1 '^permissions:$' | grep -qx '  contents: read' ||
	no "$f needs one permissions block, at the top: contents: read"
code "$f" | grep -qx 'cache-mode: read' || no "$f needs cache-mode: read at the top: a release restores the caches it could write"
[ "$(code "$f" | grep -c 'uses: actions/checkout@')" = "$(code "$f" | grep -c 'persist-credentials: false')" ] ||
	no "every checkout in $f needs persist-credentials: false"
for other in "$dir"/*.yml "$dir"/*.yaml; do
	[ "$other" = "$f" ] || [ ! -f "$other" ] && continue
	code "$other" | grep -qE 'KILD_RISCV_RUNNER|ubuntu-[0-9.]+-riscv' && no "$other uses the riscv64 machines too: only riscv.yml may"
done
[ "$bad" = 0 ] && echo "check-riscv-runner: no secret and no write access in riscv.yml"
exit "$bad"
