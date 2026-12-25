#!/usr/bin/env bash
# Kild as riscv64 programs (D378), on a riscv64 machine or on any Linux with QEMU's user mode
# registered (docker run --privileged --rm tonistiigi/binfmt --install riscv64).
#
#   scripts/test-riscv64.sh go [package...]   the tests of the packages that care about the machine. What
#                                             is skipped is listed with its reason, and too few tests that
#                                             ran are a failure: "green" never means "nothing ran"
#   scripts/test-riscv64.sh helpers [kild]    every program Kild downloads: it starts, or is refused with
#                                             the reason
#   scripts/test-riscv64.sh installer         scripts/install.sh in a riscv64 Ubuntu container (Docker),
#                                             as far as a container without systemd goes
#
# Emulated programs are several times slower, so limits get KILD_RUNTIME_SLOW_HOST_FACTOR (5).
# $GITHUB_STEP_SUMMARY gets the same report as the terminal.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOOS=linux GOARCH=riscv64 CGO_ENABLED=0
export KILD_RUNTIME_SLOW_HOST_FACTOR="${KILD_RUNTIME_SLOW_HOST_FACTOR:-5}"
IMAGE="${KILD_TEST_RISCV64_IMAGE:-ubuntu:24.04}"
# The fewest tests that have to run and pass; far below today's number, far above an accident.
LEAST="${KILD_TEST_RISCV64_LEAST:-150}"
# What starts processes, reads the machine, stores data or talks to the kernel. The rest of Kild is the
# same Go on every architecture.
PACKAGES=(./core/agent ./core/component ./core/doctor ./core/helpers ./core/image ./core/initsys ./core/registry ./core/secrets
  ./core/slowhost ./core/store/sqlite ./core/update ./plugins/builder/internal/bk ./plugins/container/container
  ./plugins/hostreq ./plugins/network/bridge ./plugins/telemetry/victoria ./plugins/volume/dir)

say() { printf '%s\n' "$*"; [ -z "${GITHUB_STEP_SUMMARY:-}" ] || printf '%s\n' "$*" >>"$GITHUB_STEP_SUMMARY"; }
die() { printf '%s%s\n' "${GITHUB_ACTIONS:+::error::}" "$*" >&2; exit 1; }
emulated() { [ "$(uname -m)" != riscv64 ]; }
can_run() {
  [ "$(uname -s)" = Linux ] || die "these run on Linux only (here: $(uname -s))"
  ! emulated || [ -e /proc/sys/fs/binfmt_misc/qemu-riscv64 ] ||
    die "this is $(uname -m), and QEMU for riscv64 is not registered with the kernel. Register it: docker run --privileged --rm tonistiigi/binfmt --install riscv64"
}

go_tests() {
  can_run
  [ $# -gt 0 ] || set -- "${PACKAGES[@]}"
  local out status=0
  out=$(mktemp)
  go test -json -count=1 -timeout 25m "$@" >"$out" || status=$?
  # Top-level tests only: subtests would make the number look better than it is.
  local top='select(.Test != null and (.Test | contains("/") | not))'
  local passed failed skipped
  passed=$(jq -r "$top | select(.Action == \"pass\") | .Test" "$out" | wc -l)
  failed=$(jq -r "$top | select(.Action == \"fail\") | .Test" "$out" | wc -l)
  skipped=$(jq -r "$top | select(.Action == \"skip\") | .Test" "$out" | wc -l)
  say "### Go tests as riscv64 programs$(emulated && echo ', emulated by QEMU')"
  say ""
  say "$passed passed, $failed failed, $skipped skipped, in $# packages."
  if [ "$skipped" -gt 0 ]; then
    say ""
    say "| Skipped | Why |"
    say "|---|---|"
    # The reason is the last output line of a skipped test before its --- SKIP line's own.
    jq -rs '[.[] | select(.Test != null and (.Test | contains("/") | not))] | group_by(.Package + " " + .Test)[]
      | select(any(.[]; .Action == "skip"))
      | [ (.[0].Package | split("/") | .[3:] | join("/")) + " " + .[0].Test,
          ([.[] | select(.Action == "output") | .Output | select(test("^\\s*(===|---)") | not)] | last // "no reason given") ]
      | "| `" + .[0] + "` | " + (.[1] | gsub("[|\n]"; " ") | sub("^\\s*[A-Za-z0-9_.-]+\\.go:[0-9]+: "; "")) + " |"' "$out" |
      while IFS= read -r line; do say "$line"; done
  fi
  if [ "$status" -ne 0 ]; then
    # The output of what failed, each test on its own; a package that broke outside a test has no .Test.
    jq -rs '([.[] | select(.Action == "fail") | [.Package, .Test]] | unique) as $bad
      | ($bad | map(select(.[1] != null)) | map("failed: " + .[0] + " " + .[1])[]),
        (group_by([.Package, .Test])[] | select(.[0].Action == "build-output" or (.[0] | [.Package, .Test] | IN($bad[])))
          | [.[] | select(.Action == "output" or .Action == "build-output") | .Output] | .[-60:] | add // empty)' "$out" || true
    die "tests failed (their names and output are above)"
  fi
  [ "$passed" -ge "$LEAST" ] || die "only $passed tests ran, fewer than $LEAST (KILD_TEST_RISCV64_LEAST): something skips or leaves out most of them"
}

helpers() {
  can_run
  local kild=${1:-bin/kild-linux-riscv64} data name line bad=0
  [ -x "$kild" ] || die "$kild is missing: just build-riscv64"
  data=$(mktemp -d)
  say "### Programs Kild downloads"
  say ""
  say "| Program | On riscv64 |"
  say "|---|---|"
  while read -r name; do
    if ! "$kild" helpers list --json --data "$data" | jq -e --arg n "$name" '.[] | select(.name == $n).supported' >/dev/null; then
      if line=$("$kild" helpers fetch "$name" --data "$data" 2>&1); then
        bad=1; line="no build is listed, and yet it was downloaded"
      fi
      say "| $name | refused: $(printf '%s' "$line" | tr '\n|' '  ' | tr -s ' ' | cut -c1-220) |"
      continue
    fi
    if ! line=$("$kild" helpers fetch "$name" --data "$data" 2>&1); then
      bad=1; say "| $name | **not downloaded**: $(printf '%s' "$line" | tail -n 2 | tr '\n|' '  ') |"
      continue
    fi
    local dir f
    dir=$("$kild" helpers list --json --data "$data" | jq -r --arg n "$name" '.[] | select(.name == $n).path')
    [ -d "$dir" ] || dir=$(dirname "$dir")
    while read -r f; do
      # Caddy has a command for it, VictoriaMetrics' programs and Go's flag package take one dash.
      if line=$(timeout 60 "$f" --version 2>&1) || line=$(timeout 60 "$f" version 2>&1) || line=$(timeout 60 "$f" -version 2>&1); then
        say "| $name: ${f##*/} | starts: $(printf '%s' "$line" | head -n 1 | tr '|' ' ') |"
      else
        bad=1; say "| $name: ${f##*/} | **does not start**: $(printf '%s' "$line" | tail -n 1 | tr '|' ' ') |"
      fi
    done < <(find "$dir" -type f -perm -u+x)
  done < <("$kild" helpers list --json --data "$data" | jq -r '.[].name')
  rm -rf "$data"
  [ "$bad" = 0 ] || die "a program of the table above neither starts nor is refused"
}

installer() {
  can_run
  local v
  mkdir -p bin/riscv64-logs
  for v in 1 2; do
    # Always built: test-install.sh's own name for them, which may hold another machine's programs.
    go build -ldflags "-s -w -X main.version=0.0.$v-t" -o "bin/linux/kild-install-v$v" ./cmd/kild
  done
  # The steps of a container without systemd. What needs systemd (happy, upgrade, resume...) is the
  # owner's Linux machine's to run, on its own architecture.
  local cases="golden help nosystemd local_binary userland node"
  docker run --rm --platform linux/riscv64 -v "$PWD:/src:ro" -v "$PWD/bin/riscv64-logs:/logs" -e KILD_TEST_LOGS=/logs "$IMAGE" sh -c '
    set -e
    [ "$(uname -m)" = riscv64 ]
    apt-get update -qq && apt-get install -y -qq ca-certificates curl iproute2 python3 uidmap >/dev/null
    sh /src/scripts/test-install.sh '"$cases"'
    # And by hand, as somebody with such a board does: it finishes, and says what this machine has not got.
    sh /src/scripts/install.sh --binary /src/bin/linux/kild-install-v1 --yes >/logs/plain.log 2>&1 && { echo "an install without an init system reports success"; exit 1; }
    grep -q "(systemd-missing)" /logs/plain.log
    sh /src/scripts/install.sh --binary /src/bin/linux/kild-install-v1 --init none --yes >/logs/none.log 2>&1 || { cat /logs/none.log; exit 1; }
    grep -q "riscv64 is experimental" /logs/none.log
    kild doctor --group host >/logs/doctor.log 2>&1 || true
    grep -q "What works on this machine" /logs/doctor.log
    cat /logs/doctor.log
  ' || die "the installer failed in a riscv64 container: its logs are in bin/riscv64-logs"
  say "### Installer in a riscv64 container ($IMAGE)"
  say ""
  say "Passed: $cases, and an install without services. It stops for services at systemd, which a container does not have, and says so. Not run here: what needs systemd, containerd or nftables."
}

case "${1:-}" in
  go) shift; go_tests "$@" ;;
  helpers) shift; helpers "$@" ;;
  installer) installer ;;
  *) sed -n '2,/^set -e/s/^# \{0,1\}//p' "$0"; exit 2 ;;
esac
