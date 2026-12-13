#!/bin/sh
# shellcheck disable=SC2317 # the do_* steps run through step(); shellcheck cannot see the calls
# Upgrade test from every release, plus the self-update demo (docs/23 "ops"), on a Linux host with
# systemd (the WSL test host). Data written by each old release must survive every hop:
#
#   P0 (0.0.1, `kild server`; P0 had no installer)  → owner, project "p0", token
#   → P1 (0.1.0) with P1's own install.sh            → project "p1"
#   → this tree (0.2.0) with today's install.sh      → project "p2"; one-click update units on
#   → `kild update` to 0.3.0 from a local release mirror (download, checksum, stage, back up,
#     swap, health check)
#   → the dashboard's update to a broken 0.3.1 (POST /v1/admin/update/apply → <name>-update.path
#     → root oneshot): it never turns healthy, so it rolls back by itself to 0.3.0
#   → `kild update rollback` back to 0.2.0, then data check again.
#
# Build first (Windows):  sh test/parity/upgrade/build.sh
# Run as root:            MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/test/parity/upgrade/run.sh </dev/null
# Remove leftovers:       … run.sh cleanup
#
# Shared-host rules (docs/23): everything is named kild-ops-up*, lives under /var/lib/kild-ops-up*,
# ports 20101 (release mirror) and 20110-20115 (server and its gateways); processes we start are stopped by PID.
#
# Settings (env): UPG_BINS (default <repo>/bin/linux/upgrade), UPG_PORT (20110), UPG_MIRROR_PORT
# (20101), UPG_AGENT=0 (skip the agent; on by default so the server-then-agent order is exercised),
# UPG_KEEP=1 (leave the install and print the uninstall command).
set -u
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../../.." && pwd)
BINS=${UPG_BINS:-$root/bin/linux/upgrade}
NAME=kild-ops-up
PREFIX=/var/lib/$NAME
DATA=$PREFIX/var/lib/$NAME
KILD=$PREFIX/usr/local/bin/kild
PORT=${UPG_PORT:-20110}
MPORT=${UPG_MIRROR_PORT:-20101}
NETP=kild-opu-
REL=/var/lib/$NAME-release
WORK=/var/lib/$NAME-work
BASE=http://127.0.0.1:$PORT
MIRROR=http://127.0.0.1:$MPORT
PASSWORD='correct horse battery staple'
failed=0
blocked=0

say() { printf '%s\n' "$*"; }
step() { # name, then the command; BLOCKED after the first failure
	name=$1
	shift
	if [ "$blocked" = 1 ]; then
		printf '  BLOCKED %-34s\n' "$name"
		return 1
	fi
	t0=$(date +%s)
	if out=$("$@" 2>&1); then
		printf '  PASS    %-34s %3ss  %s\n' "$name" "$(($(date +%s) - t0))" "$(printf '%s' "$out" | tail -n 1)"
		return 0
	fi
	printf '  FAIL    %-34s %3ss\n' "$name" "$(($(date +%s) - t0))"
	printf '%s\n' "$out" | tail -n 30 | sed 's/^/            /'
	failed=1
	blocked=1
	return 1
}
json() { python3 -c "import json,sys; d=json.load(sys.stdin); v=$1; print(v if v is not None else '')"; }
api() { # METHOD PATH [BODY]: as the owner, with the token made under P0
	tok=$(cat "$WORK/token" 2>/dev/null)
	if [ $# -ge 3 ]; then
		curl -fsS -H "Authorization: Bearer $tok" -X "$1" -H 'Content-Type: application/json' -d "$3" "$BASE$2"
	else
		curl -fsS -H "Authorization: Bearer $tok" -X "$1" "$BASE$2"
	fi
}
health() { curl -fsS --max-time 3 "$BASE/v1/health" 2>/dev/null | json 'd["version"]'; }
wait_health() { # VERSION [SECONDS]
	i=0
	while [ "$i" -lt "${2:-60}" ]; do
		v=$(health)
		[ "$v" = "$1" ] && { echo "healthy at $1"; return 0; }
		sleep 1
		i=$((i + 1))
	done
	echo "server is at '${v:-down}', want $1 after ${2:-60}s"
	systemctl status "$NAME" --no-pager -n 15 2>&1 | tail -n 15
	return 1
}

cleanup() {
	if [ -f "$WORK/p0.pid" ]; then kill "$(cat "$WORK/p0.pid")" 2>/dev/null; fi
	if [ -f "$WORK/mirror.pid" ]; then kill "$(cat "$WORK/mirror.pid")" 2>/dev/null; fi
	if [ "${UPG_KEEP:-0}" = 1 ]; then
		say "kept: sh $root/scripts/install.sh --uninstall --purge --yes --name $NAME --prefix $PREFIX"
		return
	fi
	if [ -x "$KILD" ] || [ -f "/etc/systemd/system/$NAME.service" ]; then
		sh "$root/scripts/install.sh" --uninstall --purge --yes --name "$NAME" --prefix "$PREFIX" >"$REL.uninstall.log" 2>&1 ||
			say "uninstall failed: see $REL.uninstall.log"
	fi
	# Anything a failed run left: only our own names.
	for u in "$NAME-update.path" "$NAME-update.service" "$NAME-agent.service" "$NAME-docker-forward.service" "$NAME.service"; do
		if [ -f "/etc/systemd/system/$u" ]; then
			systemctl disable --now "$u" >/dev/null 2>&1
			rm -f "/etc/systemd/system/$u"
		fi
		systemctl reset-failed "$u" >/dev/null 2>&1
	done
	rm -rf "/etc/systemd/system/$NAME.service.d"
	systemctl daemon-reload
	getent passwd "$NAME" >/dev/null && userdel "$NAME" 2>/dev/null
	for f in /etc/subuid /etc/subgid; do grep -q "^$NAME:" "$f" 2>/dev/null && sed -i "/^$NAME:/d" "$f"; done
	if command -v ctr >/dev/null 2>&1 && ctr namespaces ls -q 2>/dev/null | grep -qx "$NAME"; then
		ctr namespaces rm "$NAME" >/dev/null 2>&1 || say "cleanup: containerd namespace $NAME not removed"
	fi
	[ -d "/sys/fs/cgroup/$NAME" ] && find "/sys/fs/cgroup/$NAME" -depth -type d -exec rmdir {} \; 2>/dev/null
	rm -rf "$PREFIX" "$REL" "$REL.uninstall.log" "$WORK" "/run/$NAME" "/run/$NAME-server"
	left=$(systemctl list-unit-files --no-legend "$NAME*" 2>/dev/null; ls -d /var/lib/$NAME* /run/$NAME* 2>/dev/null; getent passwd "$NAME")
	if [ -n "$left" ]; then say "cleanup left behind:"; printf '%s\n' "$left" | sed 's/^/  /'; else say "cleanup: host clean (no $NAME leftovers)"; fi
}

if [ "$(id -u)" != 0 ]; then
	say "run.sh needs root (it installs systemd units). Run: wsl -d Ubuntu -u root -- sh $0"
	exit 2
fi
trap cleanup EXIT
trap 'exit 130' INT TERM
[ "${1:-}" = cleanup ] && exit 0
for b in kild-p0 kild-p1 kild-0.2.0 kild-0.3.0 install-p1.sh; do
	if [ ! -f "$BINS/$b" ]; then
		say "Missing $BINS/$b. Build the binaries on Windows first: sh test/parity/upgrade/build.sh"
		exit 2
	fi
done
for c in curl python3 tar sha256sum systemctl; do
	command -v "$c" >/dev/null 2>&1 || { say "Missing $c. Install it: apt-get install -y $c"; exit 2; }
done
for p in "$PORT" $((PORT + 1)) $((PORT + 2)) $((PORT + 3)) $((PORT + 4)) $((PORT + 5)) "$MPORT"; do
	if ss -ltnH "sport = :$p" 2>/dev/null | grep -q .; then
		say "Port $p is in use. Free it or pick another: UPG_PORT=… UPG_MIRROR_PORT=… sh $0"
		exit 2
	fi
done
cleanup >/dev/null 2>&1 # a killed earlier run
mkdir -p "$WORK" "$REL"
chmod 0700 "$WORK"
# Run the binaries from local disk: executing big files straight off /mnt/c (drvfs) can fault.
mkdir -p "$WORK/bins" && cp "$BINS"/kild-p0 "$BINS"/kild-p1 "$BINS"/kild-0.2.0 "$BINS"/kild-0.3.0 "$BINS"/install-p1.sh "$WORK/bins/" &&
	chmod 0755 "$WORK"/bins/kild-* && BINS=$WORK/bins || { say "Could not copy the binaries to $WORK/bins (disk full?): df -h /var/lib"; exit 2; }

# release mirror: <base>/v<ver>/kild_<ver>_linux_amd64.tar.gz + SHA256SUMS + NOTES.md, <channel>.txt
release() { # VERSION FILE NOTES
	d=$REL/v$1
	mkdir -p "$d/x"
	cp "$2" "$d/x/kild"
	chmod 0755 "$d/x/kild"
	tar -C "$d/x" -czf "$d/kild_$1_linux_amd64.tar.gz" kild
	rm -rf "$d/x"
	(cd "$d" && sha256sum "kild_$1_linux_amd64.tar.gz" >SHA256SUMS)
	printf '%s\n' "$3" >"$d/NOTES.md"
}
do_mirror() {
	release 0.3.0 "$BINS/kild-0.3.0" "Upgrade test release (this tree)."
	# A release that passes `kild version` but never serves: what a crash at boot looks like.
	printf '#!/bin/sh\n[ "$1" = version ] && { echo "kild 0.3.1 (broken test build)"; exit 0; }\necho "broken test build: exiting" >&2\nexit 1\n' >"$WORK/broken"
	release 0.3.1 "$WORK/broken" "Broken on purpose: the update must roll back."
	echo 0.3.0 >"$REL/stable.txt"
	(cd "$REL" && exec python3 -m http.server "$MPORT" --bind 127.0.0.1 >"$WORK/mirror.log" 2>&1) &
	echo $! >"$WORK/mirror.pid"
	sleep 1
	curl -fsS "$MIRROR/stable.txt"
}

do_p0() { # P0 had no installer: `kild server` on what becomes the installed data dir
	mkdir -p "$DATA"
	cp "$BINS/kild-p0" "$WORK/kild-p0" && chmod 0755 "$WORK/kild-p0"
	"$WORK/kild-p0" server --data "$DATA" --listen "127.0.0.1:$PORT" >"$WORK/p0.log" 2>&1 &
	echo $! >"$WORK/p0.pid"
	wait_health 0.0.1 30 >/dev/null || { tail -n 20 "$WORK/p0.log"; return 1; }
	token=$(sed -n 's/.*setup?token=\([A-Za-z0-9_-]*\).*/\1/p' "$WORK/p0.log" | tail -n 1)
	[ -n "$token" ] || { echo "no setup link in the P0 log"; tail -n 20 "$WORK/p0.log"; return 1; }
	jar=$WORK/p0.jar
	curl -fsS -c "$jar" -H 'Content-Type: application/json' -d "{\"token\":\"$token\",\"name\":\"Upgrade Owner\",\"email\":\"upgrade@example.com\",\"password\":\"$PASSWORD\"}" "$BASE/v1/setup" >/dev/null || return 1
	exp=$(date -u -d '+30 days' +%Y-%m-%dT%H:%M:%SZ)
	curl -fsS -b "$jar" -H 'Content-Type: application/json' -d "{\"type\":\"pat\",\"name\":\"upgrade\",\"expiresAt\":\"$exp\"}" "$BASE/v1/me/tokens" | json 'd["secret"]' >"$WORK/token" || return 1
	api POST /v1/projects '{"name":"p0"}' >/dev/null || return 1
	kill "$(cat "$WORK/p0.pid")" && rm -f "$WORK/p0.pid"
	sleep 2
	echo "owner, token and project p0 under 0.0.1"
}

projects() { api GET /v1/projects | json '",".join(sorted(p["name"] for p in d["projects"]))'; }
check_data() { # EXPECTED project list
	got=$(projects) || { echo "the P0 token no longer works"; return 1; }
	[ "$got" = "$1" ] || { echo "projects: got '$got', want '$1'"; return 1; }
	echo "token works, projects $got"
}

do_p1() { # P1's own installer adopts the P0 data dir
	# Shared host: the server's extra listeners on our own ports, not the defaults (2222, 7690, 4317/8, 5100).
	mkdir -p "/etc/systemd/system/$NAME.service.d"
	printf '[Service]\nEnvironment=KILD_SSHGW_LISTEN=127.0.0.1:%s KILD_S3_GATEWAY_LISTEN=127.0.0.1:%s KILD_TELEMETRY_OTLP_GRPC_LISTEN=127.0.0.1:%s KILD_TELEMETRY_OTLP_HTTP_LISTEN=127.0.0.1:%s KILD_REGISTRY_LISTEN=127.0.0.1:%s\n' \
		$((PORT + 1)) $((PORT + 2)) $((PORT + 3)) $((PORT + 4)) $((PORT + 5)) >"/etc/systemd/system/$NAME.service.d/ports.conf"
	NO_COLOR=1 sh "$BINS/install-p1.sh" --binary "$BINS/kild-p1" --yes --prefix "$PREFIX" --name "$NAME" --user "$NAME" --port "$PORT" --no-agent >"$WORK/install-p1.log" 2>&1 ||
		{ tail -n 30 "$WORK/install-p1.log"; return 1; }
	wait_health 0.1.0 60 >/dev/null || return 1
	check_data p0 >/dev/null || { check_data p0; return 1; }
	api POST /v1/projects '{"name":"p1"}' >/dev/null || return 1
	echo "0.1.0 kept p0, added p1"
}

do_p2() { # today's installer: upgrade in place, agent added, one-click update units written
	agent=--no-agent
	if [ "${UPG_AGENT:-1}" = 1 ]; then
		agent=
		mkdir -p "$PREFIX/etc/$NAME" && printf 'agent:\n  network:\n    prefix: %s\n' "$NETP" >"$PREFIX/etc/$NAME/agent.yaml"
	fi
	# shellcheck disable=SC2086 # one optional flag
	NO_COLOR=1 sh "$root/scripts/install.sh" --binary "$BINS/kild-0.2.0" --yes --prefix "$PREFIX" --name "$NAME" --user "$NAME" --port "$PORT" --base-url "$MIRROR" $agent >"$WORK/install-p2.log" 2>&1 ||
		{ tail -n 30 "$WORK/install-p2.log"; return 1; }
	wait_health 0.2.0 60 >/dev/null || return 1
	check_data p0,p1 >/dev/null || { check_data p0,p1; return 1; }
	api POST /v1/projects '{"name":"p2"}' >/dev/null || return 1
	systemctl is-active --quiet "$NAME-update.path" || { echo "$NAME-update.path is not active"; return 1; }
	grep -q "KILD_UPDATE_BASE_URL=$MIRROR" "/etc/systemd/system/$NAME.service" || { echo "server unit lacks KILD_UPDATE_BASE_URL"; return 1; }
	echo "0.2.0 kept p0,p1, added p2; $NAME-update.path active"
}

do_check() { # unprivileged view of the mirror, and the server's own check
	"$KILD" update check --name "$NAME" >"$WORK/check.log" 2>&1 || { cat "$WORK/check.log"; return 1; }
	grep -q 0.3.0 "$WORK/check.log" || { cat "$WORK/check.log"; return 1; }
	api POST /v1/admin/update/check '{}' | json '"latest " + d["latest"]["version"] + ", available " + str(d["available"]) + ", dashboard " + str(d["dashboard"]["enabled"])'
}

do_cli_update() { # root: kild update (download, checksum, stage, back up, swap, health, agent)
	"$KILD" update --name "$NAME" --yes >"$WORK/update.log" 2>&1 || { tail -n 30 "$WORK/update.log"; return 1; }
	wait_health 0.3.0 10 >/dev/null || return 1
	check_data p0,p1,p2 >/dev/null || { check_data p0,p1,p2; return 1; }
	ls "$DATA"/backups/kild-0.2.0-*.db >/dev/null 2>&1 || { echo "no pre-update database snapshot in $DATA/backups"; return 1; }
	[ -f "$(dirname "$KILD")/kild.previous" ] || { echo "kild.previous missing"; return 1; }
	echo "0.3.0 via kild update; snapshot $(basename "$(ls "$DATA"/backups/kild-0.2.0-*.db | tail -n 1)")"
}

do_dash_broken() { # dashboard → request.json → path unit → root → broken 0.3.1 → automatic rollback
	code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$WORK/token")" -X POST -H 'Content-Type: application/json' -d '{"version":"0.3.1"}' "$BASE/v1/admin/update/apply")
	[ "$code" = 428 ] || { echo "apply without confirm answered $code, want 428"; return 1; }
	api POST /v1/admin/update/apply '{"version":"0.3.1","confirm":true}' >/dev/null || return 1
	i=0
	phase=
	while [ "$i" -lt 240 ]; do
		st=$(api GET /v1/admin/update 2>/dev/null) && phase=$(printf '%s' "$st" | json '(d.get("run") or {}).get("phase","") + ":" + ((d.get("run") or {}).get("to") or "")')
		case $phase in rolled_back:0.3.1 | failed:0.3.1 | done:0.3.1) break ;; esac
		sleep 1
		i=$((i + 1))
	done
	[ "$phase" = rolled_back:0.3.1 ] || {
		echo "run ended as '$phase', want rolled_back:0.3.1"
		journalctl -u "$NAME-update.service" --no-pager -n 30 2>&1 | tail -n 30
		return 1
	}
	printf '%s' "$st" | json '"error: " + d["run"]["error"]["code"] + " · " + d["run"]["error"]["what"]'
	wait_health 0.3.0 30 >/dev/null || return 1
	[ ! -e "$DATA/update/request.json" ] || { echo "request.json still there (the path unit would loop)"; return 1; }
	check_data p0,p1,p2 >/dev/null || { check_data p0,p1,p2; return 1; }
	echo "rolled back to 0.3.0 by itself after $i s; data intact"
}

do_cli_rollback() { # manual rollback to the version before the last update
	"$KILD" update rollback --name "$NAME" --yes >"$WORK/rollback.log" 2>&1 || { tail -n 30 "$WORK/rollback.log"; return 1; }
	wait_health 0.2.0 10 >/dev/null || return 1
	check_data p0,p1,p2 >/dev/null || { check_data p0,p1,p2; return 1; }
	"$KILD" update status --name "$NAME" >"$WORK/status.log" 2>&1 || { cat "$WORK/status.log"; return 1; }
	echo "back on 0.2.0; history: $(grep -c . "$WORK/status.log") lines"
}

do_refusals() { # the updater says no, with a fix, instead of breaking things
	out=$("$KILD" update --name "$NAME" --version 0.1.0 --yes 2>&1) && { echo "downgrade was not refused"; return 1; }
	printf '%s' "$out" | grep -qi "downgrade" || { echo "$out"; return 1; }
	out=$(su -s /bin/sh nobody -c "$KILD update --name $NAME --yes" 2>&1) && { echo "non-root update was not refused"; return 1; }
	printf '%s' "$out" | grep -q "sudo" || { echo "$out"; return 1; }
	echo "downgrade and non-root refused with a fix"
}

say "Kild upgrade test · $NAME · prefix $PREFIX · port $PORT · mirror $MIRROR"
step "release mirror" do_mirror
step "P0 0.0.1: owner, token, project" do_p0
step "P1 0.1.0 (P1 install.sh)" do_p1
step "0.2.0 (install.sh upgrade)" do_p2
step "update check (CLI and API)" do_check
step "kild update → 0.3.0" do_cli_update
step "refusals (downgrade, not root)" do_refusals
step "dashboard update → broken 0.3.1" do_dash_broken
step "kild update rollback → 0.2.0" do_cli_rollback
if [ "$failed" = 0 ]; then say "upgrade test: all steps passed"; else say "upgrade test: FAILED (logs in $WORK until cleanup; UPG_KEEP=1 keeps them)"; fi
exit "$failed"
