#!/usr/bin/env bash
# Runs `kild dev` and, when web/ exists, the Vite dev server side by side.
# Usage: scripts/dev.sh <bin_dir> [kild dev args...]   (called by `just dev`)
#
# The server is built to <bin_dir>/kild-dev and run directly instead of `go run`:
# on Windows, stopping `go run` leaves its child process alive and holding the port.
set -euo pipefail

bin_dir=$1
shift
exe=""
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) exe=".exe" ;; esac

echo "▸ building kild"
go build -o "$bin_dir/kild-dev$exe" ./cmd/kild

pids=()
stop() {
	trap - EXIT INT TERM
	for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
	wait 2>/dev/null || true
}
trap stop EXIT INT TERM

if [ -f web/package.json ]; then
	echo "▸ starting the web dev server (web/)"
	(cd web && exec bun run dev --bypass-lock) &
	pids+=($!)
else
	echo "· web/ not set up yet: running the server only"
fi

echo "▸ starting kild dev $*"
"$bin_dir/kild-dev$exe" dev "$@" &
pids+=($!)

# When either process exits, stop the other.
wait -n
