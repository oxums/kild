#!/bin/sh
# Builds for another processor (D391) with a real BuildKit: a Go, a Node and a Python app and one that
# Railpack plans, for ARM on x64 and for x64 on ARM, first without root and then with it. Nothing is
# registered with the kernel, so BuildKit has to use the emulators it brings along. Needs Linux, Go,
# sudo, uidmap and the network, and a machine that emulates nothing yet.
set -eu
cd "$(dirname "$0")/.."
bin=$(mktemp -d /var/tmp/kild-emb.XXXXXX) # not /tmp, which may be small or noexec
trap 'rm -rf "$bin"' EXIT
chmod 755 "$bin"
go test -c -o "$bin/builds.test" ./plugins/builder/railpack
command -v newuidmap >/dev/null || sudo apt-get install -y uidmap
sudo sysctl -qw kernel.apparmor_restrict_unprivileged_userns=0 2>/dev/null || true # for a daemon without root
one() { # name, command
	name=$1
	shift
	# Its status is the test's, and a test that was skipped or not found is no proof.
	"$@" "$bin/builds.test" -test.run '^TestEmulatedBuilds$' -test.v -test.timeout 12m >"$bin/$name.log" 2>&1 &&
		grep -q '^--- PASS: TestEmulatedBuilds' "$bin/$name.log"
}
one rootless env KILD_TEST_EMULATED_BUILDS=1 & rootless=$!
one root sudo env KILD_TEST_EMULATED_BUILDS=1 & root=$!
bad=0
wait $rootless || bad=1
wait $root || bad=1
cat "$bin/rootless.log" "$bin/root.log"
exit $bad
