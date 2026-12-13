#!/bin/sh
# shellcheck disable=SC2317 # the do_* step functions run through step(); shellcheck cannot see the calls
# Disaster-recovery demo on a Linux test host (P2 exit "an instance restored onto
# a fresh host from an export", docs/23):
#   instance A (SQLite) → owner, recovery key, project, service with a sealed
#   variable and a sealed file, a component with a secret, a webhook → export
#   through the API and offline → refusals (wrong key, running server, non-empty
#   target) → an import killed half-way, then --resume → a rerun is a no-op →
#   host B starts from the import: sign in with A's password, every secret opens
#   → the same export into Postgres and MariaDB, a server on each → kild store
#   copy SQLite → Postgres.
#
# Control plane only: plain `kild server` processes, no systemd unit, no agent.
# Prefix kild-backup-dr*, ports 19450-19479 (docs/23 "Linux test host"). Run as root, from Windows:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild-backup ./cmd/kild
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/scripts/dr-demo.sh </dev/null
# Remove a kept run (DR_KEEP=1): … dr-demo.sh cleanup
#
# Sealed variables never leave the server (no API returns them), so "the secrets
# came back" is proven through what the API does decrypt with the same keys: a
# sealed file's content, a webhook's signing secret, and a component's stored
# x-secret (c/fake's Test connection fails exactly when its apiToken is "bad").
# Booting at all also proves it: the server checks every data key opens.
#
# Settings (env):
#   DR_BINARY       kild binary (default <repo>/bin/linux/kild-backup; copied first, so a rebuild mid-run is harmless)
#   DR_PORT         first port (default 19450): servers A, B, Postgres, MariaDB on +0…+3, their SSH gateways on +10…+13
#   DR_NAME         prefix of data dirs, databases and the pid dir (default kild-backup-dr)
#   DR_PG_CONTAINER, DR_PG_URL          Postgres container and URL base (default kild-backup-pg, postgres://kild:kildtest@127.0.0.1:19401)
#   DR_MARIA_CONTAINER, DR_MARIA_URL    MariaDB container and URL base (default kild-backup-mariadb, mariadb://root:kildtest@127.0.0.1:19402)
#   DR_MARIA_PASSWORD                   MariaDB root password for creating/dropping the demo database (default kildtest)
#   DR_ENGINES      target engines besides SQLite (default "postgres mariadb"; "" skips them).
#                   A stopped database container is started, and stopped again at the end.
#   DR_TIMEOUT      seconds to wait for a server, a container or an export (default 60)
#   DR_KEEP=1       leave servers, data dirs and databases in place afterwards
#   DR_VERBOSE=1    print every step's full output, not only its last line
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(dirname -- "$here")
SRC_BIN=${DR_BINARY:-$repo_root/bin/linux/kild-backup}
PORT=${DR_PORT:-19450}
NAME=${DR_NAME:-kild-backup-dr}
DBP=$(printf '%s' "$NAME" | tr -c 'a-z0-9\n' '_') # database names: kild_backup_dr_*
PG_CT=${DR_PG_CONTAINER:-kild-backup-pg}
PG_BASE=${DR_PG_URL:-postgres://kild:kildtest@127.0.0.1:19401}
MARIA_CT=${DR_MARIA_CONTAINER:-kild-backup-mariadb}
MARIA_BASE=${DR_MARIA_URL:-mariadb://root:kildtest@127.0.0.1:19402}
MARIA_PW=${DR_MARIA_PASSWORD:-kildtest}
ENGINES=${DR_ENGINES-postgres mariadb}
TIMEOUT=${DR_TIMEOUT:-60}
DIR_A=/var/lib/$NAME-a
DIR_B=/var/lib/$NAME-b
DIR_PG=/var/lib/$NAME-pg
DIR_MARIA=/var/lib/$NAME-maria
RUN=/run/$NAME # server pid files, so `cleanup` finds a kept run's servers
EMAIL=owner@example.com
PASSWORD='correct horse battery staple'
start=$(date +%s)
failed=0
blocked=0

say() { printf '%s\n' "$*"; }
step() { # name, then the command; marks BLOCKED after the first failure
	name=$1
	shift
	if [ "$blocked" = 1 ]; then
		printf '  BLOCKED %-30s (an earlier step failed)\n' "$name"
		return 1
	fi
	t0=$(date +%s)
	if out=$("$@" 2>&1); then
		printf '  PASS    %-30s %3ss  %s\n' "$name" "$(($(date +%s) - t0))" "$(printf '%s' "$out" | tail -n 1)"
		[ -n "${DR_VERBOSE:-}" ] && printf '%s\n' "$out" | sed '$d' | sed 's/^/            /'
		return 0
	fi
	printf '  FAIL    %-30s %3ss\n' "$name" "$(($(date +%s) - t0))"
	printf '%s\n' "$out" | tail -n 30 | sed 's/^/            /'
	failed=1
	blocked=1
	return 1
}

# json EXPR: reads JSON on stdin, prints the Python expression over `d`.
json() { python3 -c "import json,sys; d=json.load(sys.stdin); v=$1; print(v if v is not None else '')"; }

# use LABEL PORT: later api calls go to that server with that label's cookie jar.
use() { BASE=http://127.0.0.1:$2 JAR=$WORK/$1.cookies; }
api() { # METHOD PATH [BODY]
	if [ $# -ge 3 ]; then
		curl -fsS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" "$BASE$2"
	else
		curl -fsS -b "$JAR" -c "$JAR" -X "$1" "$BASE$2"
	fi
}
apiv() { # like api, but prints the problem body on errors; the last line is "HTTP <code>"
	if [ $# -ge 3 ]; then
		curl -sS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" -w '\nHTTP %{http_code}' "$BASE$2"
	else
		curl -sS -b "$JAR" -c "$JAR" -X "$1" -w '\nHTTP %{http_code}' "$BASE$2"
	fi
}
ok2xx() { case $(printf '%s' "$1" | tail -n 1) in "HTTP 2"*) return 0 ;; esac; printf '%s\n' "$1"; return 1; }

pg() { docker exec -e PGOPTIONS=--client-min-messages=warning "$PG_CT" psql -U kild -d postgres -tAq -v ON_ERROR_STOP=1 "$@"; }
maria() { docker exec "$MARIA_CT" mariadb -uroot "-p$MARIA_PW" -N -e "$1"; }
has_engine() { case " $ENGINES " in *" $1 "*) return 0 ;; esac; return 1; }

# ---- servers ----

start_server() { # label dir port gateway-port
	mkdir -p "$RUN"
	# The SSH gateway (:2222) and the image registry (:5100) default to fixed ports other
	# agents' servers already hold on this shared host: our own port, and no registry.
	KILD_SSHGW_LISTEN=127.0.0.1:$4 KILD_REGISTRY_ENABLED=false "$KBIN" server --data "$2" --listen "127.0.0.1:$3" >>"$WORK/$1.log" 2>&1 &
	echo $! >"$RUN/$1.pid"
	deadline=$(($(date +%s) + TIMEOUT))
	while [ "$(date +%s)" -lt "$deadline" ]; do
		if ! kill -0 "$(cat "$RUN/$1.pid")" 2>/dev/null; then
			echo "server $1 exited; its log:"
			tail -n 20 "$WORK/$1.log"
			return 1
		fi
		v=$(curl -fsS "http://127.0.0.1:$3/v1/health" 2>/dev/null | json 'd["status"] + " " + d["version"]' 2>/dev/null) && [ -n "$v" ] && {
			echo "$1 on 127.0.0.1:$3 (pid $(cat "$RUN/$1.pid")): $v"
			return 0
		}
		sleep 0.3
	done
	echo "server $1 did not answer /v1/health within ${TIMEOUT}s (DR_TIMEOUT); its log:"
	tail -n 20 "$WORK/$1.log"
	return 1
}
stop_server() { # label: SIGTERM by our own pid file, then wait
	f=$RUN/$1.pid
	[ -f "$f" ] || return 0
	pid=$(cat "$f")
	if ours "$pid"; then
		kill "$pid" 2>/dev/null
		for _ in $(seq 1 50); do kill -0 "$pid" 2>/dev/null || break; sleep 0.2; done
		kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null
	fi
	rm -f "$f"
	echo "stopped $1"
}
# ours PID: the process is one of our servers (its command line names our data dir), never a reused pid.
ours() { tr '\0' ' ' <"/proc/$1/cmdline" 2>/dev/null | grep -q -- "--data /var/lib/$NAME-"; }

# ---- cleanup ----

leftovers() {
	for d in /var/lib/"$NAME"-*; do [ -e "$d" ] && echo "dir $d"; done
	[ -e "$RUN" ] && echo "dir $RUN"
	pgrep -af -- "--data /var/lib/$NAME-" 2>/dev/null | sed 's/^/process /'
	ss -ltnH 2>/dev/null | awk '{print $4}' | sed 's/.*://' | awk -v lo="$PORT" -v hi="$((PORT + 29))" '$1>=lo && $1<=hi {print "port " $1}'
	if [ "$(docker inspect -f '{{.State.Running}}' "$PG_CT" 2>/dev/null)" = true ]; then
		pg -c "SELECT datname FROM pg_database WHERE datname LIKE '${DBP}%'" 2>/dev/null | sed '/^$/d; s/^/postgres database /'
	fi
	if [ "$(docker inspect -f '{{.State.Running}}' "$MARIA_CT" 2>/dev/null)" = true ]; then
		maria "SHOW DATABASES LIKE '${DBP}%'" 2>/dev/null | sed 's/^/mariadb database /'
	fi
	return 0
}
drop_databases() {
	if [ "$(docker inspect -f '{{.State.Running}}' "$PG_CT" 2>/dev/null)" = true ]; then
		for db in $(pg -c "SELECT datname FROM pg_database WHERE datname LIKE '${DBP}%'" 2>/dev/null); do
			pg -c "DROP DATABASE IF EXISTS \"$db\" WITH (FORCE)" >/dev/null 2>&1 || say "cleanup: could not drop postgres database $db"
		done
	fi
	if [ "$(docker inspect -f '{{.State.Running}}' "$MARIA_CT" 2>/dev/null)" = true ]; then
		for db in $(maria "SHOW DATABASES LIKE '${DBP}%'" 2>/dev/null); do
			maria "DROP DATABASE IF EXISTS \`$db\`" >/dev/null 2>&1 || say "cleanup: could not drop mariadb database $db"
		done
	fi
}
cleanup() {
	if [ -n "${feeder:-}" ]; then kill "$feeder" 2>/dev/null; fi
	if [ -n "${importer:-}" ]; then kill -9 "$importer" 2>/dev/null; fi
	if [ "${DR_KEEP:-0}" = 1 ]; then
		say "kept: servers (pids in $RUN), /var/lib/$NAME-*, databases ${DBP}*; remove with: sh $0 cleanup"
		say "work files: $WORK"
		return
	fi
	for f in "$RUN"/*.pid; do [ -f "$f" ] && stop_server "$(basename "$f" .pid)" >/dev/null; done
	started=$(cat "$RUN/started-containers" 2>/dev/null)
	rm -rf "$RUN"
	for d in /var/lib/"$NAME"-*; do
		case $d in /var/lib/kild-backup-dr-*) rm -rf "$d" ;; esac # only our throwaway prefix
	done
	drop_databases
	rm -rf "$WORK"
	left=$(leftovers)
	if [ -n "$left" ]; then say "cleanup left behind:"; printf '%s\n' "$left" | sed 's/^/  /'; else say "cleanup: host clean (no $NAME dirs, servers, ports $PORT-$((PORT + 29)) or ${DBP}* databases)"; fi
	for ct in $started; do # the database containers this run started go back to stopped (never removed)
		docker stop "$ct" >/dev/null 2>&1 && say "cleanup: stopped container $ct again (this run started it)"
	done
}

# ensure_container NAME READY-COMMAND…: starts a stopped database container (noted
# so cleanup stops it again) and waits until it accepts connections.
ensure_container() {
	ct=$1
	shift
	running=$(docker inspect -f '{{.State.Running}}' "$ct" 2>/dev/null) || {
		say "No container $ct: create it, point DR_PG_CONTAINER / DR_MARIA_CONTAINER elsewhere, or skip that engine with DR_ENGINES."
		return 1
	}
	if [ "$running" != true ]; then
		docker start "$ct" >/dev/null || return 1
		mkdir -p "$RUN" && echo "$ct" >>"$RUN/started-containers"
	fi
	deadline=$(($(date +%s) + TIMEOUT))
	until docker exec "$ct" "$@" >/dev/null 2>&1; do
		[ "$(date +%s)" -ge "$deadline" ] && { say "$ct did not accept connections within ${TIMEOUT}s (DR_TIMEOUT): docker logs $ct"; return 1; }
		sleep 1
	done
}

if [ "$(id -u)" != 0 ]; then
	say "dr-demo.sh needs root (data dirs under /var/lib, the running-server check reads /proc). Run: wsl -d Ubuntu -u root -- sh $0"
	exit 2
fi
case $NAME in kild-backup-dr*) ;; *)
	say "DR_NAME must start with kild-backup-dr (this host's prefix rule; cleanup removes /var/lib/\$DR_NAME-*). Got: $NAME"
	exit 2 ;;
esac
WORK=$(mktemp -d "/var/tmp/$NAME.XXXXXX") || exit 1
trap cleanup EXIT
trap 'exit 130' INT TERM
if [ "${1:-}" = cleanup ]; then
	DR_KEEP=0
	exit 0 # the EXIT trap runs cleanup
fi
for c in curl python3 docker mkfifo ss; do
	command -v "$c" >/dev/null 2>&1 || { say "dr-demo.sh needs $c: apt-get install -y $(case $c in ss) echo iproute2 ;; mkfifo) echo coreutils ;; docker) echo docker.io '(or Docker Desktop WSL integration)' ;; *) echo "$c" ;; esac)"; exit 2; }
done
if [ ! -x "$SRC_BIN" ]; then
	say "No kild binary at $SRC_BIN. Build it: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild-backup ./cmd/kild"
	exit 2
fi
busy=$(ss -ltnH 2>/dev/null | awk '{print $4}' | sed 's/.*://' | awk -v lo="$PORT" -v hi="$((PORT + 13))" '$1>=lo && $1<=hi' | sort -u | tr '\n' ' ')
if [ -n "$busy" ]; then
	say "Ports $busy are in use (this demo needs $PORT-$((PORT + 13))). A kept run? sh $0 cleanup. Or pick others: DR_PORT=<first port>"
	exit 2
fi
if [ -n "$(leftovers | grep -v '^port ')" ]; then
	say "A previous run left things behind; removing them first:"
	leftovers | sed 's/^/  /'
	cleanup >/dev/null
	WORK=$(mktemp -d "/var/tmp/$NAME.XXXXXX") || exit 1
fi
if has_engine postgres; then ensure_container "$PG_CT" pg_isready -U kild || exit 2; fi
if has_engine mariadb; then ensure_container "$MARIA_CT" mariadb-admin -uroot "-p$MARIA_PW" ping || exit 2; fi
KBIN=$WORK/kild
cp "$SRC_BIN" "$KBIN" && chmod 0755 "$KBIN" || exit 1
export NO_COLOR=1
SECRET_VAR=sv-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
SECRET_FILE=sf-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')

# ---- step 1: instance A ----

do_start_a() { start_server a "$DIR_A" "$PORT" "$((PORT + 10))"; }
do_setup() {
	use a "$PORT"
	link=$DIR_A/setup-link
	[ -s "$link" ] || { echo "no setup link at $link"; return 1; }
	token=$(sed 's/.*token=//' "$link")
	api POST /v1/setup "{\"token\":\"$token\",\"name\":\"DR Demo\",\"email\":\"$EMAIL\",\"password\":\"$PASSWORD\"}" | json '"owner " + d["user"]["email"]'
}
do_recovery() { # what the setup wizard shows, then "I saved it"
	use a "$PORT"
	api GET /v1/setup/recovery-key >"$WORK/recovery.json" || return 1
	json 'd["code"]' <"$WORK/recovery.json" >"$WORK/recovery.code"
	json 'd["text"]' <"$WORK/recovery.json" >"$WORK/recovery.txt"
	json 'd["keyId"]' <"$WORK/recovery.json" >"$WORK/key.id"
	api POST /v1/setup/recovery-key/saved >/dev/null || return 1
	echo "recovery key $(cat "$WORK/key.id") saved ($(json 'd["fileName"]' <"$WORK/recovery.json"))"
}
do_project() {
	use a "$PORT"
	api POST /v1/projects '{"name":"dr-demo"}' >"$WORK/project.json" || return 1
	json 'd["project"]["id"]' <"$WORK/project.json" >"$WORK/project.id"
	json 'd["environment"]["id"]' <"$WORK/project.json" >"$WORK/env.id"
	echo "project $(cat "$WORK/project.id"), environment $(cat "$WORK/env.id")"
}
do_service() { # a sealed variable, a plain one and a sealed file, applied without deploying (no agent)
	use a "$PORT"
	env=$(cat "$WORK/env.id")
	api POST "/v1/environments/$env/changeset/changes" '{"op":"create","input":{"name":"api","kind":"service","source":{"image":"nginx:alpine"},"position":{"x":0,"y":0}}}' >"$WORK/cs.json" || return 1
	json '[c["resourceId"] for c in d["changes"] if c["op"]=="create"][0]' <"$WORK/cs.json" >"$WORK/svc.id"
	svc=$(cat "$WORK/svc.id")
	patch=$(python3 -c 'import json,sys; print(json.dumps({"op":"update","resourceId":sys.argv[1],"patch":{
		"variables":{"PLAIN_VAR":"plain-value"},"sealedVariables":{"SECRET_VAR":sys.argv[2]},
		"files":[{"path":"/run/secrets/token","content":sys.argv[3],"sealed":True,"template":False}]}}))' "$svc" "$SECRET_VAR" "$SECRET_FILE")
	ok2xx "$(apiv POST "/v1/environments/$env/changeset/changes" "$patch")" >/dev/null || return 1
	ok2xx "$(apiv POST "/v1/environments/$env/changeset/apply" '{"message":"dr demo","deploy":false}')" >/dev/null || return 1
	api GET "/v1/resources/$svc/files" | json '[f["id"] for f in (d.get("files") if isinstance(d, dict) else d) if f["path"]=="/run/secrets/token"][0]' >"$WORK/file.id" || return 1
	echo "service $svc: PLAIN_VAR, sealed SECRET_VAR, sealed file /run/secrets/token ($(cat "$WORK/file.id"))"
}
do_component() { # c/fake: its apiToken is an x-secret; the value "bad" makes Test connection fail
	use a "$PORT"
	out=$(apiv POST /v1/components '{"component":"c/fake","name":"dr-fake","config":{"apiToken":"bad","tickMillis":5000,"logLinesPerMinute":0}}')
	ok2xx "$out" >/dev/null || return 1
	printf '%s' "$out" | sed '$d' | json 'd["id"]' >"$WORK/comp.id"
	comp=$(cat "$WORK/comp.id")
	stored=$(api GET "/v1/components/$comp" | python3 -c 'import re,sys; print(bool(re.search(r"\"apiToken\": *\"bad\"", sys.stdin.read())))')
	[ "$stored" = False ] || { echo "GET /v1/components/$comp shows the secret value"; return 1; }
	api POST "/v1/components/$comp/test" '{"config":{"apiToken":"good"}}' | json '"control: " + d["message"]' || return 1
	component_test a
}
component_test() { # the stored secret (left out of the request) must open and still be "bad"
	msg=$(api POST "/v1/components/$(cat "$WORK/comp.id")/test" '{"config":{}}' | json 'd["message"]') || return 1
	[ "$msg" = "The node rejected the API token." ] || { echo "$1: test with the stored secret said: $msg"; return 1; }
	echo "$1: component $(cat "$WORK/comp.id") stored secret opens (test: $msg)"
}
do_webhook() {
	use a "$PORT"
	# .invalid never resolves (RFC 2606) and nothing is deployed, so no event fires: nothing leaves the host.
	out=$(apiv POST "/v1/projects/$(cat "$WORK/project.id")/webhooks" '{"name":"dr-hook","url":"https://hooks.dr-demo.invalid/kild","events":["deployment.*"]}')
	ok2xx "$out" >/dev/null || return 1
	printf '%s' "$out" | sed '$d' >"$WORK/hook.json"
	json 'd["webhook"]["id"]' <"$WORK/hook.json" >"$WORK/hook.id"
	json 'd["secret"]' <"$WORK/hook.json" >"$WORK/hook.secret"
	echo "webhook $(cat "$WORK/hook.id") with a sealed signing secret"
}

# ---- step 2: exports ----

do_export_api() {
	use a "$PORT"
	api POST /v1/instance/exports '{}' >"$WORK/exp.json" || return 1
	id=$(json 'd["id"]' <"$WORK/exp.json")
	deadline=$(($(date +%s) + TIMEOUT))
	while :; do
		api GET "/v1/instance/exports/$id" >"$WORK/exp.json" || return 1
		state=$(json 'd["state"]' <"$WORK/exp.json")
		case $state in succeeded) break ;; failed) json 'json.dumps(d.get("error"))' <"$WORK/exp.json"; return 1 ;; esac
		[ "$(date +%s)" -ge "$deadline" ] && { echo "export $id still $state after ${TIMEOUT}s"; return 1; }
		sleep 0.5
	done
	api GET "/v1/instance/exports/$id/download" >"$WORK/a-api.kildx" || return 1
	want=$(json 'd["sha256"]' <"$WORK/exp.json")
	got=$(sha256sum "$WORK/a-api.kildx" | cut -d' ' -f1)
	[ "$want" = "$got" ] || { echo "downloaded sha256 $got, server says $want"; return 1; }
	json '"import with: " + d.get("importCommand", "")' <"$WORK/exp.json"
	json 'd["fileName"] + ": " + str(d["sizeBytes"]) + " bytes, " + str(d["sizes"]["tables"]) + " tables, " + str(d["sizes"]["rows"]) + " rows, schema " + str(d["schemaVersion"]) + ", key " + d["keyId"] + ", sha256 ok"' <"$WORK/exp.json"
}
do_export_offline() { # while A runs: one consistent read snapshot
	"$KBIN" export --data-dir "$DIR_A" --out "$WORK/a-offline.kildx" >"$WORK/export.out" 2>&1 || { cat "$WORK/export.out"; return 1; }
	sed -n '/Exported/,$p' "$WORK/export.out" | sed 's/^[[:space:]│╭╰─]*//; s/[[:space:]│╮╯─]*$//' | sed '/^$/d' | head -n 8
	echo "offline export: $(stat -c %s "$WORK/a-offline.kildx") bytes"
}
do_check() {
	out=$("$KBIN" import "$WORK/a-offline.kildx" --check --recovery-key-file "$WORK/recovery.txt" 2>&1) || { printf '%s\n' "$out"; return 1; }
	printf '%s\n' "$out" | tail -n 1
}

# ---- step 3: import refusals, interruption and resume ----

expect_refusal() { # code-or-phrase, then the command; passes when it fails and says so
	want=$1
	shift
	if out=$("$@" 2>&1); then printf '%s\n' "$out"; echo "expected a refusal ($want), but it succeeded"; return 1; fi
	printf '%s\n' "$out" | grep -qi -- "$want" || { printf '%s\n' "$out"; echo "refused, but not with \"$want\""; return 1; }
	printf '%s\n' "$out" | sed '/^$/d' | head -n 8
	echo "refused: $(printf '%s\n' "$out" | grep -m1 '✖' | sed 's/^[^A-Za-z/]*//')"
}
do_wrong_key() {
	other=$(python3 -c 'import os,base64; print(base64.b64encode(os.urandom(32)).decode())')
	expect_refusal "key" env KILD_MASTER_KEY="$other" "$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_B" || return 1
	[ ! -e "$DIR_B/import.journal.json" ] || { echo "a refused import wrote $DIR_B/import.journal.json"; return 1; }
}
do_bad_code() {
	expect_refusal "not valid" "$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_B" --recovery-code "AAAA-BBBB-CCCC"
}
do_running() {
	expect_refusal "server_running\|is using" "$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_A" --recovery-key-file "$WORK/recovery.txt"
}
do_interrupt() { # feed the export through a FIFO that stalls half-way, then SIGKILL the import
	mkfifo "$WORK/slow.kildx" || return 1
	half=$(($(stat -c %s "$WORK/a-api.kildx") / 2))
	sh -c 'head -c "$1" "$2"; exec sleep 120' sh "$half" "$WORK/a-api.kildx" >"$WORK/slow.kildx" &
	feeder=$!
	"$KBIN" import "$WORK/slow.kildx" --data-dir "$DIR_B" --recovery-key-file "$WORK/recovery.txt" >"$WORK/interrupted.out" 2>&1 &
	importer=$!
	deadline=$(($(date +%s) + 20))
	until [ -d "$DIR_B/import.staging" ] && grep -q '"started": "extract"' "$DIR_B/import.journal.json" 2>/dev/null; do
		kill -0 "$importer" 2>/dev/null || { cat "$WORK/interrupted.out"; echo "the import ended before it could be interrupted"; return 1; }
		[ "$(date +%s)" -ge "$deadline" ] && { echo "the import never started extracting"; return 1; }
		sleep 0.1
	done
	sleep 1 # mid-extract, blocked on the stalled input
	kill -9 "$importer" && wait "$importer" 2>/dev/null
	importer=
	kill "$feeder" 2>/dev/null
	wait "$feeder" 2>/dev/null
	feeder=
	python3 -c 'import json,sys; j=json.load(open(sys.argv[1])); print("killed -9 mid-import: journal done=%s, stopped during %r" % (j["done"], j.get("started")))' "$DIR_B/import.journal.json"
}
do_incomplete() {
	expect_refusal "stopped half-way" "$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_B" --recovery-key-file "$WORK/recovery.txt"
}
do_resume() {
	"$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_B" --recovery-key-file "$WORK/recovery.txt" --resume >"$WORK/import-b.out" 2>&1 || { cat "$WORK/import-b.out"; return 1; }
	[ ! -e "$DIR_B/import.staging" ] || { echo "staging copy left in $DIR_B"; return 1; }
	[ "$(stat -c %a "$DIR_B/keys/master.key")" = 600 ] || { echo "master.key mode $(stat -c %a "$DIR_B/keys/master.key")"; return 1; }
	grep -E '✔|restored' "$WORK/import-b.out" | sed 's/^[[:space:]]*//' | head -n 10
	echo "resumed: $(python3 -c 'import json,sys; j=json.load(open(sys.argv[1])); print("steps " + ",".join(j["done"]) + "; finished " + j["finishedAt"])' "$DIR_B/import.journal.json")"
}
do_rerun() {
	out=$("$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_B" --recovery-key-file "$WORK/recovery.txt" 2>&1) || { printf '%s\n' "$out"; return 1; }
	printf '%s\n' "$out" | grep -q "nothing to do" || { printf '%s\n' "$out"; echo "a rerun did not say it had nothing to do"; return 1; }
	echo "rerun: $(printf '%s\n' "$out" | grep "nothing to do" | sed 's/^[^A-Za-z]*//')"
}
do_stop_a() { stop_server a; }
do_not_empty() {
	expect_refusal "already holds a Kild instance" "$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_A" --recovery-key-file "$WORK/recovery.txt"
}

# ---- step 4: host B ----

# verify LABEL PORT ENGINE: sign in with A's owner and check everything came back.
verify() {
	use "$1" "$2"
	rm -f "$JAR" # a fresh browser: no cookie from A
	api POST /v1/session "{\"email\":\"$EMAIL\",\"password\":\"$PASSWORD\"}" | json '"signed in as " + d["user"]["email"]' || return 1
	pid=$(cat "$WORK/project.id") env=$(cat "$WORK/env.id") svc=$(cat "$WORK/svc.id")
	api GET /v1/projects | python3 -c 'import sys; s=sys.stdin.read(); sys.exit(0 if sys.argv[1] in s else 1)' "$pid" || { echo "project $pid missing"; return 1; }
	api GET "/v1/environments/$env/view" | python3 -c 'import sys; s=sys.stdin.read(); sys.exit(0 if sys.argv[1] in s else 1)' "$svc" || { echo "service $svc missing from environment $env"; return 1; }
	echo "project $pid, environment $env and service $svc are there"
	api GET "/v1/resources/$svc/variables" >"$WORK/$1.vars.json" || return 1
	python3 - "$WORK/$1.vars.json" <<'PY' || return 1
import json, sys
v = {x["name"]: x for x in json.load(open(sys.argv[1]))}
assert v.get("PLAIN_VAR", {}).get("value") == "plain-value", v.get("PLAIN_VAR")
assert v.get("SECRET_VAR", {}).get("sealed") and "value" not in v["SECRET_VAR"], v.get("SECRET_VAR")
print("variables: PLAIN_VAR=plain-value, SECRET_VAR sealed")
PY
	got=$(api GET "/v1/resources/$svc/files/$(cat "$WORK/file.id")/content") || return 1
	[ "$got" = "$SECRET_FILE" ] || { echo "sealed file decrypted to '$got', want '$SECRET_FILE'"; return 1; }
	echo "sealed file decrypts to the original ($SECRET_FILE)"
	got=$(api POST "/v1/webhooks/$(cat "$WORK/hook.id")/reveal-secret?confirm=true" | json 'd["secret"]') || return 1
	[ "$got" = "$(cat "$WORK/hook.secret")" ] || { echo "webhook secret decrypted to '$got'"; return 1; }
	echo "webhook signing secret decrypts to the original"
	component_test "$1" || return 1
	api GET /v1/instance/store >"$WORK/$1.store.json" || return 1
	eng=$(json 'd.get("engine")' <"$WORK/$1.store.json")
	[ "$eng" = "$3" ] || { echo "store engine $eng, want $3: $(cat "$WORK/$1.store.json")"; return 1; }
	echo "$1: /v1/instance/store: $(json '", ".join(k + "=" + str(v) for k, v in d.items() if k in ("engine", "version", "schemaVersion", "sizeBytes"))' <"$WORK/$1.store.json")"
}
do_start_b() {
	[ ! -e "$DIR_B/setup-link" ] || { echo "B has a setup link before it ever started"; return 1; }
	start_server b "$DIR_B" "$((PORT + 1))" "$((PORT + 11))" || return 1
	[ ! -e "$DIR_B/setup-link" ] || { echo "B wants setup again: the owner did not come back"; return 1; }
	echo "B started from the import (no setup asked)"
}
do_verify_b() { verify b "$((PORT + 1))" sqlite; }

# ---- step 5: other engines ----

do_import_pg() {
	pg -c "DROP DATABASE IF EXISTS ${DBP}_pg WITH (FORCE)" -c "CREATE DATABASE ${DBP}_pg" || return 1
	"$KBIN" import "$WORK/a-offline.kildx" --data-dir "$DIR_PG" --recovery-code "$(cat "$WORK/recovery.code")" \
		--engine postgres --store-url "$PG_BASE/${DBP}_pg?sslmode=disable" >"$WORK/import-pg.out" 2>&1 || { cat "$WORK/import-pg.out"; return 1; }
	grep -q "engine: postgres" "$DIR_PG/instance.yaml" || { echo "instance.yaml does not select postgres"; return 1; }
	echo "imported the offline export into postgres database ${DBP}_pg (+ $DIR_PG/instance.yaml, mode $(stat -c %a "$DIR_PG/instance.yaml"))"
}
do_start_pg() { start_server pg "$DIR_PG" "$((PORT + 2))" "$((PORT + 12))"; }
do_verify_pg() { verify pg "$((PORT + 2))" postgres; }
do_import_maria() {
	maria "DROP DATABASE IF EXISTS ${DBP}_maria; CREATE DATABASE ${DBP}_maria CHARACTER SET utf8mb4 COLLATE utf8mb4_bin" || return 1
	KILD_MASTER_KEY=$(cat "$WORK/recovery.code") "$KBIN" import "$WORK/a-api.kildx" --data-dir "$DIR_MARIA" \
		--engine mariadb --store-url "$MARIA_BASE/${DBP}_maria" >"$WORK/import-maria.out" 2>&1 || { cat "$WORK/import-maria.out"; return 1; }
	echo "imported the API export into mariadb database ${DBP}_maria (key from KILD_MASTER_KEY)"
}
do_start_maria() { start_server maria "$DIR_MARIA" "$((PORT + 3))" "$((PORT + 13))"; }
do_verify_maria() { verify maria "$((PORT + 3))" mariadb; }
do_store_copy() { # A is stopped: kild store copy refuses a running SQLite source
	pg -c "DROP DATABASE IF EXISTS ${DBP}_copy WITH (FORCE)" -c "CREATE DATABASE ${DBP}_copy" || return 1
	"$KBIN" store copy --data "$DIR_A" --to postgres --url "$PG_BASE/${DBP}_copy?sslmode=disable" >"$WORK/copy.out" 2>&1 || { cat "$WORK/copy.out"; return 1; }
	n=$(pg -d "${DBP}_copy" -c "SELECT count(*) FROM users" 2>&1)
	[ "$n" -ge 1 ] 2>/dev/null || { cat "$WORK/copy.out"; echo "users in the copy: $n"; return 1; }
	echo "$(grep -m1 '^Copied' "$WORK/copy.out") $(grep -c ' rows$' "$WORK/copy.out") tables; users in the copy: $n"
}

say "Kild DR demo · $NAME · ports $PORT-$((PORT + 13)) · binary $(basename "$SRC_BIN") $("$KBIN" version 2>/dev/null | head -n 1)"
say "1. instance A (SQLite)"
step "A: server up" do_start_a
step "A: setup (owner)" do_setup
step "A: recovery key saved" do_recovery
step "A: project + environment" do_project
step "A: service with secrets" do_service
step "A: component with a secret" do_component
step "A: webhook (sealed secret)" do_webhook
say "2. export"
step "export through the API" do_export_api
step "export offline (A running)" do_export_offline
step "import --check (restore drill)" do_check
say "3. import onto fresh host B: refusals, interruption, resume"
step "refuse: wrong master key" do_wrong_key
step "refuse: malformed recovery code" do_bad_code
step "refuse: A's server is running" do_running
step "import killed half-way" do_interrupt
step "refuse: rerun without --resume" do_incomplete
step "import --resume" do_resume
step "rerun after success: no-op" do_rerun
step "A: stopped" do_stop_a
step "refuse: non-empty target" do_not_empty
say "4. host B"
step "B: server up from the import" do_start_b
step "B: sign in + every secret" do_verify_b
if has_engine postgres || has_engine mariadb; then say "5. engine switch"; fi
if has_engine postgres; then
	step "import into Postgres" do_import_pg
	step "Postgres: server up" do_start_pg
	step "Postgres: sign in + secrets" do_verify_pg
fi
if has_engine mariadb; then
	step "import into MariaDB" do_import_maria
	step "MariaDB: server up" do_start_maria
	step "MariaDB: sign in + secrets" do_verify_maria
fi
if has_engine postgres; then step "kild store copy SQLite→Postgres" do_store_copy; fi
say "6. cleanup"
if [ "$failed" = 0 ]; then say "dr demo: every step passed in $(($(date +%s) - start))s"; exit 0; fi
say "dr demo: failed after $(($(date +%s) - start))s (server logs: DR_KEEP=1 keeps $WORK)"
exit 1
