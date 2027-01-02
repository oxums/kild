#!/bin/sh
# Which parts of ci.yml have something to test: those whose code changed since the last green run on master.
# Prints one line per part, name=true or name=false, for $GITHUB_OUTPUT.
#
#   sh scripts/ci-changes.sh <commit>     compare with that commit
#   sh scripts/ci-changes.sh --branch     compare with where this branch left master, and test only the Go packages it
#                                         changed (gopackages): the run on master tests those that use them
#   sh scripts/ci-changes.sh              everything
#   sh scripts/ci-changes.sh --self-test
set -eu

# A part and the files it tests. What only a full run does (Windows, arm64, riscv64) has no line here.
parts() {
	cat <<'P'
go ^(core|cmd|plugins|proto|gen|test|sdk/go)/|^go\.(mod|sum)$|^mise\.toml$
windows _windows(_test)?\.go$|^cmd/kild-shim/|^core/netx/
web ^(web|assets)/|^mise\.toml$
kildtcp ^tools/kild-tcp/
root ^core/(agent|buildhost|gpu|hostmem|mesh|swapfile|toolcache/folders)/|^cmd/kild-folders/|^core/telemetry/cgroup/|^sdk/go/cutoff/|^plugins/(builder|container/container|hostreq|internal|network|volume)/|^scripts/test-root\.sh$|^go\.mod$
emulation ^core/(agent/)?emulation|^core/helpers/|^deploy/systemd/kild-agent\.service$|^plugins/builder/(internal/bk|dockerfile|railpack)/|^scripts/test-emulat
kvm ^plugins/container/microvm/|^sdk/go/cutoff/|^tools/(guest-kernel|kild-init)/|^proto/kild/guest/|^\.github/workflows/kvm\.yml$
nodes ^core/(agent|buildhost|buildnodes|image|nodes|mesh|placement|portprobe)/|^core/registry/(cachegrant|grant|nodes|source)|^core/api/(ops_(build_machines|nodes|ports_via|routers)|port_probes)|^core/deploy/(build_nodes|(volume_)?place|via)|^plugins/builder/internal/bk/pack|^plugins/network/|^plugins/ingress/caddy/l4|^proto/kild/node/|^scripts/two-nodes\.sh$|^test/twonodes/
pitr ^core/pitr/
timetravel ^core/(timetravel|projdb)/|^core/backup/(swappatch|travel_seam|copycheck|restore)|^core/kvs/travel|^core/api/ops_timetravel|^plugins/volume/(btrfs|cow|zfs)/
pgupgrade ^core/pgupgrade/
pgha ^core/pgha/|^images/postgres-ha/
kubernetes ^plugins/container/kubernetes/|^sdk/go/|^test/conformance/|^scripts/test-kubernetes\.sh$
presets ^plugins/function/source/
sql ^core/dataapi/|^scripts/test-sql\.sh$
store ^core/(store|dr/dbfile)/
wake ^plugins/container/docker/|^sdk/go/cutoff/|^core/deploy/(wake|sleep)
terraform ^sdk/terraform/|^core/iac/|^core/api/ops_iac|^scripts/test-terraform\.sh$
browsersdk ^core/issues/|^core/api/(ops_issues|testdata/browsersdk)
fx ^cmd/kild-fx/|^core/coding/|^core/ai/(ai\.go$|gateway/)|^core/sandbox/exec|^core/nodes/link/tunnel|^scripts/(build-kild-fx|test-fx)\.sh$
installer ^scripts/((test-)?install\.sh$|testdata/install/)
toolcaches ^core/toolcache/|^scripts/test-toolcaches\.sh$
workflows ^sdk/workflows/|^core/workflows/|^core/api/ops_workflows|^core/deploy/hold|^test/(workflows/|parity/p4b_workflows)|^templates/workflows
P
}

# files on stdin; "all" as the first argument: everything
decide() {
	files=$(cat)
	echo "full=$([ "${1:-}" = all ] && echo true || echo false)"
	parts | while read -r name re; do
		if [ "${1:-}" = all ] || printf '%s\n' "$files" | grep -qE "$re"; then echo "$name=true"; else echo "$name=false"; fi
	done
}

# files on stdin: the folders with Go packages to test, or "all" when a change reaches every package
go_folders() {
	files=$(cat)
	if printf '%s\n' "$files" | grep -qE '^go\.(mod|sum)$|^mise\.toml$|^\.github/workflows/ci\.yml$'; then echo all; return; fi
	{
		printf '%s\n' "$files" | grep -E '^(core|cmd|plugins|test|sdk/go)/.*/' | sed 's|/[^/]*$||; s|/testdata\(/.*\)*$||' || true
		if printf '%s\n' "$files" | grep -qE '^(plugins|sdk/go)/'; then echo test/conformance; fi
	} | sort -u | xargs
}

if [ "${1:-}" = --self-test ]; then
	t() { # files, the parts they start
		got=$(printf '%b' "$1" | decide | sed -n 's/=true$//p' | xargs)
		[ "$got" = "$2" ] || { echo "ci-changes: $1 starts '$got', not '$2'" >&2; exit 1; }
	}
	t 'docs/01-decisions.md\n' ''
	t 'web/src/app.tsx\n' 'web'
	t 'core/pitr/retention.go\ndocs/a.md\n' 'go pitr'
	t 'core/timetravel/run.go\n' 'go timetravel'
	t 'core/deploy/wake.go\n' 'go wake'
	t 'core/store/sqlite/users.go\n' 'go store'
	t 'core/emulation/emulation.go\n' 'go emulation'
	t 'core/api/ops_nodes.go\n' 'go nodes'
	t 'core/buildhost/host.go\n' 'go root nodes'
	t 'core/gpu/host.go\n' 'go root'
	t 'core/telemetry/cgroup/limit_linux.go\n' 'go root'
	t 'core/deploy/build_nodes.go\n' 'go nodes'
	t 'core/deploy/via.go\n' 'go nodes'
	t 'plugins/container/microvm/vm.go\n' 'go kvm'
	t 'tools/kild-tcp/src/main.rs\n' 'kildtcp'
	t 'core/update/swap_windows.go\n' 'go windows'
	t 'core/netx/listen.go\n' 'go windows'
	t 'sdk/workflows/ts/src/index.ts\n' 'workflows'
	t 'templates/workflows-go.yaml\n' 'workflows'
	t 'core/issues/sourcemap/map.go\n' 'go browsersdk'
	t 'sdk/go/cutoff/cutoff.go\n' 'go root kvm kubernetes wake'
	t 'core/deploy/hold.go\n' 'go workflows'
	t 'scripts/install.sh\n' 'installer'
	t 'core/ai/gateway/chat.go\n' 'go fx'
	t 'core/toolcache/env.go\n' 'go toolcaches'
	t 'core/toolcache/folders/table.go\n' 'go root toolcaches'
	[ "$(decide all </dev/null | grep -c '=false')" = 0 ] || { echo "ci-changes: 'all' leaves something out" >&2; exit 1; }
	got=$(printf 'docs/a.md\ncore/tcphttp/a.go\ncore/tcphttp/testdata/b/c.txt\nplugins/kv/redis/r.go\n' | go_folders)
	[ "$got" = "core/tcphttp plugins/kv/redis test/conformance" ] || { echo "ci-changes: the Go folders are '$got'" >&2; exit 1; }
	echo "ci-changes: ok"
	exit 0
fi

base=${1:-}
if [ "$base" = --branch ]; then
	base=$(git merge-base origin/master HEAD)
	echo "gopackages=$(git diff --name-only --no-renames "$base" HEAD | go_folders)"
else
	echo "gopackages=all"
fi
if [ -z "$base" ] || ! git cat-file -e "$base^{commit}" 2>/dev/null; then
	echo "ci-changes: no commit to compare with, so everything runs" >&2
	decide all </dev/null
else
	git diff --name-only --no-renames "$base" HEAD | decide # no-renames: a file that moved away counts too
fi
