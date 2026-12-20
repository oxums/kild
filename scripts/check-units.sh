#!/bin/sh
# Asserts that scripts/install.sh, rendering with default paths, produces exactly
# the canonical service files under deploy/, so they and what the installer
# writes never drift:
#   deploy/systemd/    kild.service, kild-agent.service, kild-docker-forward.service,
#                      kild-update.service, kild-update.path
#   deploy/launchers/  kild.run, kild-agent.run, kild-update.run: what the
#                      services of the other init systems run (D194)
#   deploy/openrc/, deploy/sysvinit/   kild, kild-agent, kild-update
#   deploy/runit/      <service>/run and <service>/log/run
# The generated shell scripts are also parsed with sh -n.
#   sh scripts/check-units.sh           check (exit 1 and a diff on drift)
#   sh scripts/check-units.sh --write   regenerate the files from install.sh
# Runs anywhere with a POSIX sh (Linux, macOS, Git Bash): --print-unit needs no
# root and touches nothing. Renders with a clean environment so KILD_* variables
# of the caller do not leak in. scripts/units_test.go runs it in `go test`.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
mode=${1:-}
rc=0

# check FILE KIND [--init SYSTEM]: FILE under deploy/ against --print-unit KIND.
check() {
	file=$root/deploy/$1
	shift
	want=$(env -i PATH="$PATH" sh "$root/scripts/install.sh" --print-unit "$@")
	case $file in
	*/systemd/*) ;;
	*)
		if ! printf '%s\n' "$want" | sh -n; then
			echo "SYNTAX: sh -n rejects: sh scripts/install.sh --print-unit $*" >&2
			rc=1
		fi
		;;
	esac
	if [ "$mode" = --write ]; then
		mkdir -p "$(dirname "$file")"
		printf '%s\n' "$want" >"$file"
		echo "wrote $file"
	elif [ "$(cat "$file" 2>/dev/null)" != "$want" ]; then
		echo "DRIFT: $file differs from: sh scripts/install.sh --print-unit $*" >&2
		printf '%s\n' "$want" | diff -u "$file" - >&2 || true
		echo "fix: sh scripts/check-units.sh --write (after checking the change is intended)" >&2
		rc=1
	else
		echo "ok   $file"
	fi
}

check systemd/kild.service server
check systemd/kild-agent.service agent
check systemd/kild-docker-forward.service docker-forward
check systemd/kild-update.service update
check systemd/kild-update.path update-path
for svc in server:kild agent:kild-agent update:kild-update; do
	kind=${svc%%:*} name=${svc#*:}
	check "launchers/$name.run" "$kind-run" --init runit
	check "openrc/$name" "$kind" --init openrc
	check "runit/$name/run" "$kind" --init runit
	check "runit/$name/log/run" "$kind-log" --init runit
	check "sysvinit/$name" "$kind" --init sysvinit
done
exit $rc
