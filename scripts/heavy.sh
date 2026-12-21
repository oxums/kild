#!/usr/bin/env bash
# Run a heavy command (go build/test of many packages, vite build, tsc -b, the
# full vitest run, just e2e, Linux cross-builds, WSL demos, image builds) one at
# a time across every agent on this machine, with capped parallelism.
#   scripts/heavy.sh go test ./core/...
# Waits for the machine-wide lock; a lock whose owner died, or older than
# KILD_HEAVY_STALE_MIN (default 45) minutes, is taken over.
set -u
lock="${KILD_HEAVY_LOCK:-$(cd "$(dirname "$0")/.." && pwd)/.heavy.lock}"
stale="${KILD_HEAVY_STALE_MIN:-45}"
waited=0
until mkdir "$lock" 2>/dev/null; do
  owner=$(cat "$lock/pid" 2>/dev/null || echo "")
  if [ -n "$owner" ] && ! kill -0 "$owner" 2>/dev/null; then
    echo "heavy: lock owner $owner is gone, taking over" >&2; rm -rf "$lock"; continue
  fi
  if [ -n "$(find "$lock" -maxdepth 0 -mmin +"$stale" 2>/dev/null)" ]; then
    echo "heavy: lock older than ${stale} min ($(cat "$lock/cmd" 2>/dev/null)), taking over" >&2; rm -rf "$lock"; continue
  fi
  [ $((waited % 60)) -eq 0 ] && echo "heavy: waiting for: $(cat "$lock/cmd" 2>/dev/null)" >&2
  sleep 5; waited=$((waited + 5))
done
echo $$ >"$lock/pid"; echo "$*" >"$lock/cmd"
trap 'rm -rf "$lock"' EXIT INT TERM
# Go never limits its build cache's size (it only drops what 5 days left unused), and our test runs
# write tens of GB a day. Holding the lock, so no other heavy command is reading it.
min_free="${KILD_HEAVY_MIN_FREE_GB:-60}"
free=$(df -Pk "$(dirname "$0")" 2>/dev/null | awk 'NR==2 {print int($4 / 1048576)}')
if [ -n "$free" ] && [ "$free" -lt "$min_free" ] && command -v go >/dev/null; then
  echo "heavy: ${free} GB free, under ${min_free} (KILD_HEAVY_MIN_FREE_GB): clearing the Go build cache, this run is slower" >&2
  go clean -cache || true
fi
export GOFLAGS="-p=${KILD_HEAVY_GO_P:-2} ${GOFLAGS:-}" GOMAXPROCS="${KILD_HEAVY_PROCS:-4}"
export KILD_TEST_WORKERS="${KILD_TEST_WORKERS:-2}" NODE_OPTIONS="--max-old-space-size=${KILD_HEAVY_NODE_MB:-2048} ${NODE_OPTIONS:-}"
"$@"
