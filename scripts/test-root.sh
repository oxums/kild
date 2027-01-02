#!/bin/sh
# shellcheck shell=sh disable=SC2329
# (SC2329: the group_* functions are called by name, at the end)
#
# Prepares this Linux machine as root and runs the Go tests that need it: a real containerd, nftables
# and WireGuard, btrfs, ZFS, project quotas and cgroups. CI (job linux-root) and a developer run the same:
#
#   just test-root               everything
#   just test-root btrfs zfs     some groups: container net mesh btrfs zfs quota obs builds nodebuilds checks memory
#   just test-kvm                the groups microvm-*, which are not in "everything": they build a kernel first
#   just test-timetravel         the group timetravel, which is not in it either: it takes some minutes
#
# What is missing is installed with the commands Kild shows its users (plugins/hostreq, printed by
# scripts/hostreq), and stays installed. The rest is this run's own: a containerd on a private socket,
# filesystems in sparse files, everything below KILD_TEST_ROOT_DIR plus the few names the tests
# themselves fix. It is removed on exit, also after a failure, and what a killed run left behind is
# removed by the next one. The machine's own containerd and Docker are never used.
#
# Go runs as the person who called sudo, so their build cache never gets files owned by root.
# Exit status: 0 all passed, 1 something failed, 2 it could not start.
set -u
umask 022

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=${KILD_TEST_ROOT_DIR:-/var/lib/kild-test-root}
SOCK=${KILD_TEST_ROOT_SOCKET:-$DIR/containerd.sock}
POOL=${KILD_TEST_ROOT_POOL:-kild-test-root}
BTRFS_SIZE=${KILD_TEST_ROOT_BTRFS_SIZE:-4G} # sparse: only what the tests write is used
ZFS_SIZE=${KILD_TEST_ROOT_ZFS_SIZE:-4G}
QUOTA_FS=${KILD_TEST_ROOT_QUOTA_FS:-ext4 xfs}
TIMEOUT=${KILD_TEST_ROOT_TIMEOUT:-10m} # per package
VM_TIMEOUT=${KILD_TEST_ROOT_VM_TIMEOUT:-3m} # per test with VMs, which on CI are VMs in a VM
BUILDER=${KILD_TEST_ROOT_USER:-${SUDO_USER:-root}}
# Pulled before the tests, which give a container 30 seconds to run, download included.
IMAGES=${KILD_TEST_ROOT_IMAGES:-docker.io/library/nginx:1.27-alpine docker.io/library/alpine:3.20}

die() {
	printf 'test-root: %s\n' "$@" >&2
	exit 2
}

[ "$(uname -s)" = Linux ] || die "these tests need Linux, and this is $(uname -s): they start containers, load firewall rules and mount filesystems." \
	"Run 'just test-root' on a Linux machine, or push and read CI's linux-root job."
[ "$(id -u)" = 0 ] || die "these tests need root: they start containers, load firewall rules and mount filesystems." \
	"Run 'just test-root', which calls this script with sudo."
PATH=$PATH:/usr/local/sbin:/usr/sbin:/sbin
export PATH
command -v go >/dev/null || die "go is not on root's PATH ($PATH): sudo resets it." \
	"Run 'just test-root', which passes yours on. If go is not installed at all: mise install"
case $DIR in
/*/*) ;;
*) die "KILD_TEST_ROOT_DIR is '$DIR', and this script deletes that directory: name an absolute path below another directory, e.g. /var/lib/kild-test-root" ;;
esac
[ $# -gt 0 ] || set -- container net mesh btrfs zfs quota obs builds nodebuilds checks memory
for g in "$@"; do
	case $g in
	container | net | mesh | btrfs | zfs | quota | obs | builds | nodebuilds | checks | memory | timetravel) ;;
	microvm-host | microvm-start | microvm-suite | microvm-failures | microvm-state | microvm-snapshots | microvm-builds) ;;
	*) die "there is no group '$g'. Groups: container net mesh btrfs zfs quota obs builds nodebuilds checks memory, and timetravel microvm-host microvm-start microvm-suite microvm-failures microvm-state microvm-snapshots microvm-builds" ;;
	esac
done
if [ -e "$DIR" ] && [ ! -e "$DIR/pid" ]; then
	die "$DIR exists and this script did not make it, so it will not delete it." "Move it away, or set KILD_TEST_ROOT_DIR to another path."
fi
old=$(cat "$DIR/pid" 2>/dev/null)
if [ -n "$old" ] && grep -q test-root "/proc/$old/cmdline" 2>/dev/null; then
	die "another run is still going (process $old), and the two would remove each other's containers." "Wait for it, or stop it: sudo kill $old"
fi

# ---- cleaning up ----
# Everything is found by its name, never from what this run remembers, so a killed run's is found too.
# kild-runtime-*, kild-net*, kild-tm* and kild-obs* are fixed in the tests.

PROCS="^(($DIR|/tmp/kild-net)/|[^ ]*containerd --config $DIR/|[^ ]*containerd-shim[^ ]* .*-address $SOCK)"
FILES="^($DIR/|/var/lib/kild-runtime-(quota-|test-vol))"

mounts() { awk '{print $5}' /proc/self/mountinfo | grep -E "$FILES" | sort -r; }

pool_is_ours() { zpool list -vHP "$POOL" 2>/dev/null | grep -qF "$DIR/"; }

cleanup() {
	cd /
	rm -f /dev/kild-test-gpu*
	for cg in /sys/fs/cgroup/kild-runtime-test /sys/fs/cgroup/kild-microvm-test /sys/fs/cgroup/kild-obs-demo /sys/fs/cgroup/kild-builds/livetest*; do
		[ ! -e "$cg/cgroup.kill" ] || echo 1 >"$cg/cgroup.kill" # containers first: they hold mounts
	done
	pkill -TERM -f "$PROCS"
	i=0
	while pgrep -f "$PROCS" >/dev/null && [ $i -lt 10 ]; do
		sleep 0.5
		i=$((i + 1))
	done
	pkill -KILL -f "$PROCS" && sleep 0.5
	find /sys/fs/cgroup/kild-runtime-test /sys/fs/cgroup/kild-microvm-test /sys/fs/cgroup/kild-obs-demo /sys/fs/cgroup/kild-builds/livetest* -depth -type d -exec rmdir {} \; 2>/dev/null
	sh "$ROOT/plugins/network/bridge/hosttest/cleanup.sh" kild-net- >/dev/null 2>&1
	sh "$ROOT/plugins/network/bridge/hosttest/cleanup.sh" kild-tm >/dev/null 2>&1
	[ ! -e "$DIR/userns" ] || sysctl -qw kernel.apparmor_restrict_unprivileged_userns=1
	rm -rf /var/tmp/kild-bl*
	if pool_is_ours; then zpool destroy -f "$POOL"; fi
	mounts | while read -r m; do umount "$m" 2>/dev/null || umount -l "$m"; done
	losetup -nlO NAME,BACK-FILE 2>/dev/null | awk -v f="$FILES" '$2 ~ f {print $1}' | while read -r l; do losetup -d "$l"; done
	if [ -n "$(mounts)" ] || pool_is_ours; then
		echo "test-root: could not unmount everything below, so $DIR stays. Unmount it, then run this again:" >&2
		mounts >&2
		return
	fi
	rm -rf /run/containerd/runc/kild-runtime-test "$DIR" /tmp/kild-net /var/lib/kild-runtime-quota-ext4 /var/lib/kild-runtime-quota-xfs /var/lib/kild-runtime-test-vol /var/lib/kild-runtime-test-gpu /var/lib/kild-obs/demo
	rmdir /var/lib/kild-obs 2>/dev/null
}

cleanup
[ ! -e "$DIR" ] || exit 2 # cleanup said why
[ ! -e "$SOCK" ] || die "$SOCK exists already: another containerd may be using it." "Set KILD_TEST_ROOT_SOCKET to a path that does not exist."
trap 'rc=$?; cleanup; exit $rc' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
mkdir -p "$DIR/bin" "$DIR/tmp" "$DIR/victoria" || die "could not create $DIR (see above). Set KILD_TEST_ROOT_DIR to a directory with a few GB free."
echo $$ >"$DIR/pid"
chown "$BUILDER" "$DIR/bin"

# ---- helpers ----

failed=0
result() { # result ok|FAIL|skip NAME [WHY]
	printf '%-4s  %s%s\n' "$1" "$2" "${3:+: $3}" >>"$DIR/summary"
	[ "$1" != FAIL ] || failed=1
}

as_builder() {
	if [ "$BUILDER" = root ]; then "$@"; else runuser -u "$BUILDER" -- env "PATH=$PATH" "$@"; fi
}

build() { # build OUTPUT PACKAGE: a package's tests (OUTPUT ends in .test) or a program
	echo "-- compiling $2"
	case $1 in
	*.test) as_builder go test -c -buildvcs=false -o "$1" "./$2" ;;
	*) as_builder go build -buildvcs=false -o "$1" "./$2" ;;
	esac || { result FAIL "$2" "does not compile (see above)"; return 1; }
}

# run "PACKAGE [NOTE]" "TESTS" COMMAND...: runs COMMAND in the package's directory. TESTS must have
# passed by name: a test that skipped itself because its variable was wrong is a failure here.
run() {
	name=$1 tests=$2
	shift 2
	echo
	echo "== $name"
	(cd "$ROOT/${name%% *}" && TMPDIR=$DIR/tmp "$@") >"$DIR/out" 2>&1 # a file: a process left behind would keep a pipe open
	rc=$?
	cat "$DIR/out"
	why=$(sed -n 's/^ *--- FAIL: \([^ ]*\).*/\1/p' "$DIR/out" | tr '\n' ' ')
	for t in $tests; do
		grep -q "^--- \(PASS\|FAIL\): $t " "$DIR/out" || why="$why$t did not run "
	done
	if [ "$rc" = 0 ] && [ -z "$why" ]; then
		result ok "$name"
		return
	fi
	result FAIL "$name" "exit status $rc${why:+ (${why% })}"
	return 1
}

# module NAME PACKAGE: loads a kernel module. Ubuntu keeps some in a package of their own per kernel
# (linux-modules-extra up to 6.17, linux-main-modules-zfs from 26.04), so that is tried once.
module() {
	modprobe -q "$1" || grep -qw "$1" /proc/filesystems ||
		{ command -v apt-get && apt-get install -y "$2-$(uname -r)" && modprobe "$1"; } >/dev/null 2>&1
}

# ---- what the tests need ----

cd "$ROOT" || exit 2
echo "== host requirements (plugins/hostreq) on $(uname -srm)"
as_builder go run -buildvcs=false ./scripts/hostreq >"$DIR/missing" || result FAIL plugins/hostreq "did not name an install command for everything (see above)"
while IFS="$(printf '\t')" read -r name cmd; do
	echo "-- $name: $cmd"
	(
		command -v sudo >/dev/null || sudo() { env "$@"; } # a root shell in a container has none
		eval "$cmd"
	) </dev/null >"$DIR/out" 2>&1 && continue
	tail -n 30 "$DIR/out"
	result FAIL "plugins/hostreq ($name)" "its install command failed: $cmd"
done <"$DIR/missing"

# ---- the groups ----

# containerd of our own. Version 2 of the config is read by 1.7 and by every 2.x (containerd's
# RELEASES.md). cri would open a port, and nri takes over /var/run/nri/nri.sock, which is on by default
# since 2.0 (docs/NRI.md), from the machine's containerd.
start_containerd() {
	[ ! -S "$SOCK" ] || return 0 # another group's
	cat >"$DIR/containerd.toml" <<-TOML
		version = 2
		root = "$DIR/containerd"
		state = "$DIR/state"
		disabled_plugins = ["io.containerd.grpc.v1.cri", "io.containerd.nri.v1.nri"]
		[grpc]
		address = "$SOCK"
		[ttrpc]
		address = "$SOCK.ttrpc"
		[debug]
		address = "$DIR/debug.sock"
	TOML
	containerd --config "$DIR/containerd.toml" >"$DIR/containerd.log" 2>&1 </dev/null &
	i=0
	until ctr --address "$SOCK" version >/dev/null 2>&1; do
		i=$((i + 1))
		[ "$i" -le 60 ] || return 1
		sleep 0.5
	done
}

pull_images() {
	for image in $IMAGES; do # kild-runtime-test is the tests' namespace
		for pause in 5 15 0; do
			ctr --address "$SOCK" --namespace kild-runtime-test images pull "$image" >"$DIR/out" 2>&1 && continue 2
			sleep "$pause"
		done
		echo "could not pull $image, so the tests will try it themselves: $(tail -n 1 "$DIR/out")"
	done
}

group_container() {
	pkg=plugins/container/container
	build "$DIR/bin/container.test" "$pkg" && build "$DIR/bin/c-container" "$pkg/cmd/c-container" || return
	if ! start_containerd; then
		tail -n 30 "$DIR/containerd.log"
		result FAIL "$pkg" "the test's own containerd did not start within 30 seconds (its log is above)"
		return
	fi
	pull_images
	run "$pkg" "TestConformanceContainerd TestHostileLive TestHostileCorpusLive TestWrongLayerLive TestWakeLive TestPauseLive TestExecInputLive TestStopSignalLive TestShiftOwnershipFinishesAnInterruptedWalk TestDeviceCgroup TestGPUWithUserNamespaces TestShimSilent" \
		env KILD_TEST_CONTAINERD="$SOCK" KILD_TEST_C_CONTAINER="$DIR/bin/c-container" "$DIR/bin/container.test" -test.v -test.timeout "$TIMEOUT" && return
	echo "-- the end of this containerd's log"
	tail -n 50 "$DIR/containerd.log"
}

# The network suite has its own root script: nftables rules, namespaces, and WireGuard devices (host-paths).
group_net() {
	pkg=plugins/network/bridge
	as_builder mkdir -p bin/linux/net
	build bin/linux/net/net-bridge "$pkg/cmd/net-bridge" && build bin/linux/net/kild cmd/kild || return
	run "$pkg" "" timeout "$TIMEOUT" sh hosttest/conformance.sh
	build "$DIR/bin/bridge.test" "$pkg" || return
	run "$pkg (live)" TestGrantLive env KILD_TEST_NET=1 "$DIR/bin/bridge.test" -test.v -test.run '^TestGrantLive$' -test.timeout "$TIMEOUT"
}

# The network between nodes (D353): three network namespaces as machines, each with net-bridge, kernel WireGuard
# and nftables of its own, and the server's side of it from core/mesh.
group_mesh() {
	pkg=core/mesh
	build "$DIR/bin/mesh.test" "$pkg" && build "$DIR/bin/net-bridge" plugins/network/bridge/cmd/net-bridge || return
	run "$pkg" "TestLiveAlone TestLiveAddressGivenAgain TestLargeResponseOverMesh TestLiveInsideTailscale TestCrossEnvironmentDropped TestSpoofedSourceRefused TestLiveAsymmetricUdp TestLiveNamesWithoutServer TestReachableAcrossNodes TestLiveWithoutUDP TestLiveLargePacketsLost" \
		env KILD_TEST_MESH="$DIR/bin/net-bridge" "$DIR/bin/mesh.test" -test.v -test.timeout "$TIMEOUT"
}

make_btrfs() { # make_btrfs NAME: a btrfs filesystem in $DIR/btrfs, or the result of NAME says why not
	[ ! -d "$DIR/btrfs" ] || return 0 # another group's
	if ! module btrfs linux-modules-extra; then
		result skip "$1" "this kernel ($(uname -r)) has no btrfs module"
		return 1
	fi
	truncate -s "$BTRFS_SIZE" "$DIR/btrfs.img" && mkfs.btrfs -q "$DIR/btrfs.img" && mkdir "$DIR/btrfs" &&
		mount -o loop "$DIR/btrfs.img" "$DIR/btrfs" && return
	result FAIL "$1" "could not make a btrfs filesystem on a loop device (see above)"
	return 1
}

# A pool on a file needs no loop device: ZFS takes files as disks "for experimental purposes" (zpoolconcepts(7)).
make_zfs() { # make_zfs NAME: the pool $POOL, or the result of NAME says why not
	[ ! -e "$DIR/zfs.img" ] || return 0
	if ! module zfs linux-main-modules-zfs; then
		result skip "$1" "this kernel ($(uname -r)) has no zfs module"
		return 1
	fi
	truncate -s "$ZFS_SIZE" "$DIR/zfs.img" && zpool create -m none -o cachefile=none "$POOL" "$DIR/zfs.img" && return
	result FAIL "$1" "could not make the ZFS pool $POOL (see above; if a pool has that name, set KILD_TEST_ROOT_POOL to another)"
	return 1
}

group_btrfs() {
	pkg=plugins/volume/btrfs
	make_btrfs "$pkg" && build "$DIR/bin/btrfs.test" "$pkg" || return
	run "$pkg" TestConformance env KILD_TEST_BTRFS_ROOT="$DIR/btrfs" "$DIR/bin/btrfs.test" -test.v -test.timeout "$TIMEOUT"
}

group_zfs() {
	pkg=plugins/volume/zfs
	make_zfs "$pkg" && build "$DIR/bin/zfs.test" "$pkg" || return
	run "$pkg" TestConformance env KILD_TEST_ZFS_PARENT="$POOL/kild" "$DIR/bin/zfs.test" -test.v -test.timeout "$TIMEOUT"
}

# Going back in time (D379) with real data: Postgres, a service with two volumes and a key-value store, on both
# filesystems, while somebody writes. The components run as they do under the agent.
group_timetravel() {
	pkg=core/api
	btrfs='' zfs=''
	make_btrfs "$pkg (timetravel, btrfs)" && btrfs=$DIR/btrfs/travel
	make_zfs "$pkg (timetravel, zfs)" && zfs=$DIR/zfs
	[ -n "$btrfs$zfs" ] || return
	build "$DIR/bin/api.test" "$pkg" && build "$DIR/bin/c-container" plugins/container/container/cmd/c-container &&
		build "$DIR/bin/v-btrfs" plugins/volume/btrfs/cmd/v-btrfs && build "$DIR/bin/v-zfs" plugins/volume/zfs/cmd/v-zfs || return
	if ! start_containerd; then
		tail -n 30 "$DIR/containerd.log"
		result FAIL "$pkg (timetravel)" "the test's own containerd did not start within 30 seconds (its log is above)"
		return
	fi
	IMAGES="docker.io/library/postgres:17-alpine docker.io/library/alpine:3.20" pull_images
	run "$pkg (timetravel)" TestTravelLive env KILD_TEST_TRAVEL="$DIR/bin" KILD_TEST_CONTAINERD="$SOCK" KILD_TEST_BTRFS_ROOT="$btrfs" \
		KILD_TEST_ZFS_ROOT="$zfs" KILD_TEST_ZFS_PARENT="$POOL/travel" "$DIR/bin/api.test" -test.v -test.run '^TestTravelLive$' -test.timeout 25m && return
	echo "-- the end of this containerd's log"
	tail -n 50 "$DIR/containerd.log"
}

# The test makes its own loop filesystem and only needs to be told which kind.
group_quota() {
	# How a volume's files travel to another node (D356): only root keeps their owners and makes devices.
	pkg=plugins/volume/tree
	build "$DIR/bin/tree.test" "$pkg" && run "$pkg" "TestSocketsAndDevicesAreSkipped TestOwnersAreShiftedBack TestHostileArchives" "$DIR/bin/tree.test" -test.v -test.timeout "$TIMEOUT"
	pkg=plugins/volume/dir
	build "$DIR/bin/dir.test" "$pkg" || return
	for fs in $QUOTA_FS; do
		need=$fs
		[ "$fs" != ext4 ] || need=quota_v2 # ext4 leaves the quota format to this module, XFS has its own
		if ! module "$need" linux-modules-extra; then
			result skip "$pkg ($fs)" "this kernel ($(uname -r)) has no $need module"
			continue
		fi
		if ! command -v "mkfs.$fs" >/dev/null && ! apt-get install -y xfsprogs >"$DIR/out" 2>&1; then
			cat "$DIR/out"
			result FAIL "$pkg ($fs)" "mkfs.$fs is missing and could not be installed: install xfsprogs (or e2fsprogs) by hand"
			continue
		fi
		run "$pkg ($fs)" TestProjectQuota env KILD_TEST_PRJQUOTA="$fs" "$DIR/bin/dir.test" -test.v -test.timeout "$TIMEOUT"
	done
}

# Logs and metrics of a process in a real cgroup, through VictoriaLogs and VictoriaMetrics (downloaded, checksummed).
group_obs() {
	if [ ! -e /sys/fs/cgroup/cgroup.controllers ]; then
		result skip core/api "this machine has no cgroup v2"
		return
	fi
	build "$DIR/bin/api.test" core/api || return
	run core/api TestObservabilityDemo env KILD_OBS_DEMO=1 KILD_OBS_DEMO_BIN="$DIR/victoria" \
		"$DIR/bin/api.test" -test.v -test.run '^TestObservabilityDemo$' -test.timeout "$TIMEOUT"
}

# Builds under limits (builder.limits.*, D393) with a real BuildKit, as root and as the user who called sudo: one
# over its memory is ended and says so, and one with busy processes keeps to its CPU.
group_builds() {
	pkg=plugins/builder/dockerfile
	if [ ! -e /sys/fs/cgroup/cgroup.controllers ]; then
		result skip "$pkg" "this machine has no cgroup v2"
		return
	fi
	as_builder sh scripts/build-kild-folders.sh || { result FAIL "$pkg" "kild-folders does not compile"; return; } # it is embedded
	build "$DIR/bin/builds.test" "$pkg" || return
	tests="TestLimitedBuildRootful TestLayersOfServices TestFoldersOfABuild TestOwnCacheOfAService"
	[ "$BUILDER" = root ] || tests="$tests TestLimitedBuildRootless" # nobody else to build as
	# Ubuntu keeps user namespaces from programs without an AppArmor profile, which rootless BuildKit is.
	userns=$(sysctl -n kernel.apparmor_restrict_unprivileged_userns 2>/dev/null)
	[ "$userns" != 1 ] || { : >"$DIR/userns" && sysctl -qw kernel.apparmor_restrict_unprivileged_userns=0; } # cleanup turns it on again
	run "$pkg" "$tests" env KILD_TEST_BUILD_LIMITS="$BUILDER" "$DIR/bin/builds.test" -test.v -test.run "^($(echo "$tests" | tr ' ' '|'))\$" -test.timeout "$TIMEOUT"
}

# Builds of a node (D412) with a real BuildKit, as root of namespaces of their own whose user nobody here has: they
# need no setting of the kernel, so Ubuntu's stays on. An agent that is killed leaves no process and no source.
group_nodebuilds() {
	pkg=core/buildhost
	if [ ! -e /sys/fs/cgroup/cgroup.controllers ]; then
		result skip "$pkg" "this machine has no cgroup v2"
		return
	fi
	build "$DIR/bin/buildhost.test" "$pkg" || return
	run "$pkg" TestBuildsAsNobody env KILD_TEST_BUILDHOST=1 "$DIR/bin/buildhost.test" -test.v -test.timeout "$TIMEOUT"
}

# The checks of "How to fix" (D399): run as nobody, and gone with the request that asked for them.
group_checks() {
	tests="TestCheckRunsAsNobody TestCheckEndsWithItsRequest"
	build "$DIR/bin/agent.test" core/agent || return
	run core/agent "$tests" "$DIR/bin/agent.test" -test.v -test.run "^($(echo "$tests" | tr ' ' '|'))\$" -test.timeout "$TIMEOUT"
}

# Memory (D417, D418): what the kernel gives back of a service that does not use it, and what a stop frees.
group_memory() {
	pkg=core/hostmem
	if [ ! -e /sys/fs/cgroup/cgroup.controllers ]; then
		result skip "$pkg" "this machine has no cgroup v2"
		return
	fi
	build "$DIR/bin/hostmem.test" "$pkg" || return
	run "$pkg" "TestReclaimColdLive TestReclaimTooMuchLive TestStuckLive TestGainIsNotCacheLive TestLowerSwapLive TestFrozenGivesMemoryLive" env KILD_TEST_MEMORY=1 "$DIR/bin/hostmem.test" -test.v -test.run Live -test.timeout "$TIMEOUT"
	pkg=core/swapfile
	build "$DIR/bin/swapfile.test" "$pkg" || return
	run "$pkg" TestKilledAgentLive env KILD_TEST_MEMORY=1 "$DIR/bin/swapfile.test" -test.v -test.run Live -test.timeout "$TIMEOUT"
}

# Virtual machines (D357), in parts that CI runs side by side (.github/workflows/kvm.yml).
group_microvm() { # group_microvm PART
	pkg=plugins/container/microvm
	[ -e "$DIR/bin/microvm.test" ] || build "$DIR/bin/microvm.test" "$pkg" || return
	case $1 in
	host) # starts no VM
		run "$pkg ($1)" "TestPidReuse TestHostLimits TestCgroupEnd TestHostileBlockDevice TestJailMounts TestHostileGuestNetwork TestImageConversion TestConversionDiskFull TestHostileImage TestProbeNet" \
			"$DIR/bin/microvm.test" -test.v -test.timeout "$TIMEOUT"
		return
		;;
	start) vms="TestBootCheck TestDistrolessGuest TestJailedFirecracker TestVsockIsolation" ;;
	suite) vms=TestConformanceMicrovm ;;
	failures) vms="TestRealGuestOom TestRealGuestPanic TestRealLogFlood TestRealClock TestVMInSwap" ;;
	state) vms="TestMicrovmReattach TestRealVolume TestReachByName" ;;
	snapshots) vms="TestTenStarts TestCloneUniqueness TestSnapshotHasNoSecrets TestPauseAndResume TestPauseTrouble TestPauseDuringExec TestClockAfterResume TestStaleConnectionsReset TestRealSnapshotCorrupt TestHeldVM" ;;
	builds) vms="TestBuildInMicrovm TestRealBuildMicrovmOom" ;; # fetches BuildKit and a base image
	esac
	if [ ! -c /dev/kvm ]; then
		why="this machine has no /dev/kvm, so no VM was started"
		if [ -n "${KILD_TEST_ROOT_NEED_KVM:-}" ]; then result FAIL "$pkg ($1)" "$why"; else result skip "$pkg ($1)" "$why"; fi
		return
	fi
	prepare_vms || { result FAIL "$pkg ($1)" "there is nothing to start VMs with (see above)"; return; }
	[ "$1" != suite ] || pull_images
	run "$pkg ($1)" "$vms" env KILD_TEST_KVM=1 KILD_TEST_CONSOLES="$DIR/consoles" KILD_TEST_CONTAINERD="$SOCK" KILD_TEST_GUEST_KERNEL="$kernel" KILD_TEST_KILD_INIT="$init" \
		KILD_TEST_C_MICROVM="$DIR/bin/c-microvm" KILD_TEST_C_CONTAINER="$DIR/bin/c-container" KILD_TEST_NET_BRIDGE="$DIR/bin/net-bridge" KILD_TEST_PROBE="$DIR/bin/probe" \
		KILD_HELPERS_DIR="$DIR/helpers" KILD_CONFORMANCE_SCENARIO_TIMEOUT="$VM_TIMEOUT" \
		"$DIR/bin/microvm.test" -test.v -test.run "^($(echo "$vms" | tr ' ' '|'))\$" -test.timeout "$TIMEOUT" && return
	for f in "$DIR"/consoles/*/*.log; do # of a test that was cut off: the others have printed theirs
		[ -e "$f" ] || continue
		echo "-- the console of a VM: ${f#"$DIR/consoles/"}"
		tail -n 300 "$f" | tr -cd '\11\12\40-\176' | sed 's/^/| /'
		rm -f "$f"
	done
	echo "-- the end of this containerd's log"
	tail -n 50 "$DIR/containerd.log"
	echo "-- the end of this machine's kernel log"
	dmesg | tail -n 50
}

# prepare_vms: what a VM boots, built from this tree unless a variable names it, and what the tests start. Sets
# kernel and init. The kernel takes some ten minutes and is kept in bin/microvm.
prepare_vms() {
	[ ! -e "$DIR/consoles" ] || return "$vms_failed" # another part did it
	mkdir "$DIR/consoles" || return
	vms_failed=1
	arch=$(go env GOARCH)
	kernel=${KILD_TEST_ROOT_GUEST_KERNEL:-$ROOT/bin/microvm/kild-guest-kernel-$(sed -n 's/^VERSION=//p' tools/guest-kernel/build.sh)-$arch}
	if [ -e "$kernel" ]; then
		echo "-- using the guest kernel $kernel; delete it to build it anew"
	elif [ -n "${KILD_TEST_ROOT_GUEST_KERNEL:-}" ]; then
		echo "KILD_TEST_ROOT_GUEST_KERNEL names $kernel, which does not exist. Without that variable the kernel is built"
		return 1
	elif ! as_builder sh tools/guest-kernel/build.sh "$arch" "$(dirname "$kernel")"; then
		return 1
	fi
	target=$(uname -m)-unknown-linux-musl
	init=${KILD_TEST_ROOT_KILD_INIT:-$ROOT/tools/kild-init/target/$target/release/kild-init}
	if [ -z "${KILD_TEST_ROOT_KILD_INIT:-}" ]; then
		echo "-- compiling tools/kild-init"
		if ! (cd tools/kild-init && as_builder cargo build --locked --release --target "$target"); then
			echo "kild-init does not build. It needs Rust: https://rustup.rs, then: rustup target add $target"
			return 1
		fi
	elif [ ! -e "$init" ]; then
		echo "KILD_TEST_ROOT_KILD_INIT names $init, which does not exist. Without that variable it is built"
		return 1
	fi
	for p in plugins/container/microvm plugins/container/container plugins/network/bridge; do
		for c in "$p"/cmd/*; do build "$DIR/bin/${c##*/}" "$c" || return; done
	done
	CGO_ENABLED=0 build "$DIR/bin/probe" plugins/container/microvm/testdata/probe || return
	if ! start_containerd; then
		tail -n 30 "$DIR/containerd.log"
		echo "the test's own containerd did not start within 30 seconds (its log is above)"
		return 1
	fi
	vms_failed=0
}

for g in "$@"; do
	case $g in
	microvm-*) group_microvm "${g#microvm-}" ;;
	*) "group_$g" ;;
	esac
done

echo
echo "== summary"
cat "$DIR/summary"
exit $failed
