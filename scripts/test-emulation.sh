#!/bin/sh
# The emulation button (D391, core/agent/emulation.go) on this machine's kernel: on, a container of the
# other processor, a reboot, somebody else's handler, off. It runs with the limits of the agent's unit,
# so what systemd takes away from the agent would fail here too. Needs Linux with systemd, sudo, Docker
# and Go, and a machine that emulates nothing yet. It leaves the kernel's list as it was.
set -eu
cd "$(dirname "$0")/.."
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go test -c -o "$bin/agent.test" ./core/agent
limits=$(sed -n 's/^\(LockPersonality\|Protect[A-Za-z]*\|Private[A-Za-z]*\|Restrict[A-Za-z]*\|SystemCall[A-Za-z]*\|NoNewPrivileges\|Delegate\)=\(.*\)$/-p \1=\2/p' deploy/systemd/kild-agent.service)
echo "limits of the unit:" $limits
# shellcheck disable=SC2086 # one word each
sudo systemd-run --quiet --wait --pipe --collect $limits -p WorkingDirectory="$PWD/core/agent" \
	-E KILD_TEST_EMULATION=1 -E KILD_TEST_EMULATION_IMAGE="${KILD_TEST_EMULATION_IMAGE:-public.ecr.aws/docker/library/alpine:3.20}" \
	-E PATH="$PATH" -E HOME=/root "$bin/agent.test" -test.run '^TestEmulationReal$' -test.v -test.timeout 10m | tee "$bin/out"
grep -q '^--- PASS: TestEmulationReal' "$bin/out" # a test that was skipped or not found is no proof
