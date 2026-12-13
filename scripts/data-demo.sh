#!/bin/sh
# shellcheck disable=SC2317 # the do_* step functions run through step(); shellcheck cannot see the calls
# Data demo on a Linux test host (P2 data exit, docs/23):
#   install → setup → new project → an app service → the Postgres template
#   wired to it by one edge (connectTo) → apply → the app connects with
#   DATABASE_URL → explorer (read, confirmed write) → an extension → PgBouncer
#   pooling → the app reconnects through the pooler.
#
# Runs against a throwaway prefix, unit name, bridge prefix and ports (docs/21
# "Linux test host"; data's range is 19200-19299). Run as root, from Windows:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild ./cmd/kild
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/scripts/data-demo.sh </dev/null
# Remove a kept run: … data-demo.sh cleanup
#
# Settings (env):
#   DEMO_BINARY          kild binary to install (default <repo>/bin/linux/kild)
#   DEMO_PORT            server port (default 19200; the components take +1…+4)
#   DEMO_NAME            unit name and prefix (default kild-data-demo)
#   DEMO_NET_PREFIX      the agent's bridge/netns/nft prefix (default kild-dat-)
#   DEMO_DEPLOY_TIMEOUT  seconds to wait for each deployment (default 300)
#   DEMO_POOLING=0       skip the PgBouncer step
#   DEMO_QUOTA=0         skip the MySQL + ClickHouse templates and the storage-quota steps
#   DEMO_KEEP=1          leave the install in place afterwards
#   DEMO_ISOLATE=0       keep the components' default names and ports
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(dirname -- "$here")
BIN=${DEMO_BINARY:-$repo_root/bin/linux/kild}
PORT=${DEMO_PORT:-19200}
NAME=${DEMO_NAME:-kild-data-demo}
NETP=${DEMO_NET_PREFIX:-kild-dat-}
DEPLOY_TIMEOUT=${DEMO_DEPLOY_TIMEOUT:-300}
PREFIX=/var/lib/$NAME
BASE=http://127.0.0.1:$PORT
WORK=$(mktemp -d "${TMPDIR:-/var/tmp}/$NAME.XXXXXX") || exit 1
JAR=$WORK/cookies
start=$(date +%s)
failed=0
blocked=0

say() { printf '%s\n' "$*"; }
elapsed() { echo $(( $(date +%s) - start )); }
step() { # name, then the command; marks BLOCKED after the first failure
	name=$1
	shift
	if [ "$blocked" = 1 ]; then
		printf '  BLOCKED %-26s (an earlier step failed)\n' "$name"
		return 1
	fi
	t0=$(date +%s)
	if out=$("$@" 2>&1); then
		printf '  PASS    %-26s %3ss  %s\n' "$name" "$(( $(date +%s) - t0 ))" "$(printf '%s' "$out" | tail -n 1)"
		return 0
	fi
	printf '  FAIL    %-26s %3ss\n' "$name" "$(( $(date +%s) - t0 ))"
	printf '%s\n' "$out" | tail -n 25 | sed 's/^/            /'
	failed=1
	blocked=1
	return 1
}

# json EXPR: reads JSON on stdin, prints the Python expression over `d`.
json() { python3 -c "import json,sys; d=json.load(sys.stdin); v=$1; print(v if v is not None else '')"; }

api() { # METHOD PATH [BODY]
	if [ $# -ge 3 ]; then
		curl -fsS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" "$BASE$2"
	else
		curl -fsS -b "$JAR" -c "$JAR" -X "$1" "$BASE$2"
	fi
}

# workloads_cleanup removes what the agent's components leave on purpose
# (workloads outlive the agent, KillMode=process): only our namespace, cgroup and prefix.
workloads_cleanup() {
	if command -v ctr >/dev/null 2>&1 && ctr namespaces ls -q 2>/dev/null | grep -qx "$NAME"; then
		for t in $(ctr -n "$NAME" tasks ls -q 2>/dev/null); do ctr -n "$NAME" tasks kill -s SIGKILL "$t" >/dev/null 2>&1; done
		sleep 1
		for t in $(ctr -n "$NAME" tasks ls -q 2>/dev/null); do ctr -n "$NAME" tasks delete -f "$t" >/dev/null 2>&1; done
		for c in $(ctr -n "$NAME" containers ls -q 2>/dev/null); do ctr -n "$NAME" containers delete "$c" >/dev/null 2>&1; done
		for i in $(ctr -n "$NAME" images ls -q 2>/dev/null); do ctr -n "$NAME" images rm "$i" >/dev/null 2>&1; done
		for x in $(ctr -n "$NAME" content ls -q 2>/dev/null); do ctr -n "$NAME" content rm "$x" >/dev/null 2>&1; done
		for x in $(ctr -n "$NAME" leases ls -q 2>/dev/null); do ctr -n "$NAME" leases rm "$x" >/dev/null 2>&1; done
		for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16; do # a parent goes only after its children: repeat
			snaps=$(ctr -n "$NAME" snapshots ls 2>/dev/null | awk 'NR>1{print $1}')
			[ -z "$snaps" ] && break
			for x in $snaps; do ctr -n "$NAME" snapshots rm "$x" >/dev/null 2>&1; done
		done
		ctr namespaces rm "$NAME" >/dev/null 2>&1 || say "cleanup: containerd namespace $NAME not removed (ctr namespaces rm $NAME)"
	fi
	if [ -d "/sys/fs/cgroup/$NAME" ]; then # depth first: rmdir only empty cgroups
		find "/sys/fs/cgroup/$NAME" -depth -type d -exec rmdir {} \; 2>/dev/null
	fi
	for l in $(ip -o link show 2>/dev/null | awk -F': ' '{print $2}' | sed 's/@.*//' | grep "^$NETP"); do ip link del "$l" 2>/dev/null; done
	for n in $(ip netns list 2>/dev/null | awk '{print $1}' | grep "^$NETP"); do ip netns del "$n" 2>/dev/null; done
	rm -rf "/etc/netns/$NETP"* 2>/dev/null
	nft list table inet "${NETP}bridge" >/dev/null 2>&1 && nft delete table inet "${NETP}bridge"
	return 0
}

# leftovers lists what this run created and cleanup missed (empty: clean).
leftovers() {
	systemctl list-unit-files --no-legend "$NAME*" 2>/dev/null | awk '{print "unit " $1}'
	[ -e "$PREFIX" ] && echo "dir $PREFIX"
	[ -e "/run/$NAME" ] && echo "dir /run/$NAME"
	getent passwd "$NAME" >/dev/null && echo "user $NAME"
	[ -d "/sys/fs/cgroup/$NAME" ] && echo "cgroup /$NAME"
	ip -o link show 2>/dev/null | awk -F': ' '{print $2}' | grep "^$NETP" | sed 's/^/link /'
	ip netns list 2>/dev/null | awk '{print $1}' | grep "^$NETP" | sed 's/^/netns /'
	nft list tables 2>/dev/null | grep -F "${NETP}" | sed 's/^/nft /'
	command -v ctr >/dev/null 2>&1 && ctr namespaces ls -q 2>/dev/null | grep -x "$NAME" | sed 's/^/containerd namespace /'
	return 0
}

cleanup() {
	if [ "${DEMO_KEEP:-0}" = 1 ]; then
		say "kept: sh $here/install.sh --uninstall --purge --yes --name $NAME --prefix $PREFIX"
	else
		sh "$here/install.sh" --uninstall --purge --yes --name "$NAME" --prefix "$PREFIX" >"$WORK/uninstall.log" 2>&1 ||
			say "cleanup failed: see $WORK/uninstall.log"
		# The service user carries the test prefix; the uninstaller keeps users on purpose.
		if getent passwd "$NAME" >/dev/null; then userdel "$NAME" 2>/dev/null; fi
		workloads_cleanup
		case $PREFIX in /var/lib/kild-data-*) rm -rf "$PREFIX" ;; esac # our throwaway prefix root
		rm -rf "/run/$NAME" 2>/dev/null
		left=$(leftovers)
		if [ -n "$left" ]; then say "cleanup left behind:"; printf '%s\n' "$left" | sed 's/^/  /'; else say "cleanup: host clean (no $NAME/$NETP leftovers)"; fi
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if [ "$(id -u)" != 0 ]; then
	say "data-demo.sh needs root (it installs systemd units). Run: wsl -d Ubuntu -u root -- sh $0"
	exit 2
fi
if [ "${1:-}" = cleanup ]; then # remove a kept run (DEMO_KEEP=1) and everything with our prefix
	DEMO_KEEP=0
	exit 0 # the EXIT trap runs cleanup
fi
if [ ! -x "$BIN" ]; then
	say "No kild binary at $BIN. Build it: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild ./cmd/kild"
	exit 2
fi

do_install() {
	agent=--no-agent
	if [ "${DEMO_AGENT:-1}" = 1 ]; then
		agent=
		# The agent's own settings (install.sh --name already prefixes socket, token, state, cgroup and
		# containerd namespace): the bridge prefix, so it never touches another kild-* interface.
		mkdir -p "$PREFIX/etc/$NAME" && printf 'agent:\n  network:\n    prefix: %s\n' "$NETP" >"$PREFIX/etc/$NAME/agent.yaml" || return 1
	fi
	# shellcheck disable=SC2086 # $agent is one optional flag
	NO_COLOR=1 sh "$here/install.sh" --binary "$BIN" --yes --prefix "$PREFIX" --name "$NAME" --user "$NAME" --port "$PORT" $agent >"$WORK/install.log" 2>&1 ||
		{ tail -n 30 "$WORK/install.log"; return 1; }
	echo "installed under $PREFIX"
}
do_health() { api GET /v1/health | json 'd["status"] + " " + d["version"]'; }
do_setup() {
	link=$(find "$PREFIX" -name setup-link -type f | head -n 1)
	[ -n "$link" ] || { echo "no setup-link file under $PREFIX"; return 1; }
	token=$(sed 's/.*token=//' "$link")
	api POST /v1/setup "{\"token\":\"$token\",\"name\":\"Data Demo\",\"email\":\"demo@example.com\",\"password\":\"correct horse battery staple\"}" | json 'd["user"]["email"]'
}
do_recovery() {
	api GET /v1/setup/recovery-key | json 'd["keyId"]' >/dev/null || return 1
	api POST /v1/setup/recovery-key/saved && echo saved
}
do_doctor() {
	api GET '/v1/admin/doctor?group=host,components' >"$WORK/doctor.json" || return 1
	json '", ".join(sorted({c["status"] for c in d["checks"]})) + " · " + str(len(d["checks"])) + " checks"' <"$WORK/doctor.json"
}
do_components() { # the wizard's Summary › Apply: every proposed component this host can run
	api GET /v1/setup/components >"$WORK/props.json" || return 1
	want=$(json 'json.dumps({"components": [p["component"] for p in d if p["available"] and not p.get("existing")]})' <"$WORK/props.json")
	json '"; ".join(p["component"] + ": " + p["reason"] for p in d if not p["available"])' <"$WORK/props.json"
	[ "$want" = '{"components": []}' ] && { echo "no component is available on this host"; return 1; }
	api POST /v1/setup/components "$want" >"$WORK/applied.json" || return 1
	json '"\n".join(r["status"] + " " + r["component"] + ((": " + r["error"]) if r.get("error") else "") for r in d)' <"$WORK/applied.json"
	json '" ".join(r["component"] for r in d if r["status"] == "failed") or None' <"$WORK/applied.json" | grep -q . && return 1
	json '", ".join(r["component"] for r in d)' <"$WORK/applied.json"
}
do_isolate() { # shared test host: prefixed names and our own ports (docs/21)
	api GET /v1/components >"$WORK/comps.json" || return 1
	for pair in \
		"n/caddy={\"httpPort\":$((PORT + 1)),\"httpsPort\":$((PORT + 2)),\"bindHost\":\"127.0.0.1\",\"installTrust\":false}" \
		"net/bridge={\"namePrefix\":\"$NETP\"}" \
		"o/victoria={\"logsPort\":$((PORT + 3)),\"metricsPort\":$((PORT + 4))}"; do
		comp=${pair%%=*}
		cfg=${pair#*=}
		id=$(json "([c['id'] for c in d if c['component']=='$comp'] or [None])[0]" <"$WORK/comps.json")
		[ -n "$id" ] || continue
		# A component that can't run here (needs root, no agent) rejects every config; the deploy step reports that.
		body=$(curl -sS -b "$JAR" -X PUT -H 'Content-Type: application/json' -d "{\"config\":$cfg}" -w '\n%{http_code}' "$BASE/v1/components/$id/config")
		case $(printf '%s' "$body" | tail -n 1) in
		2*) echo "$comp isolated" ;;
		*) printf '%s' "$body" | sed '$d' | json '"'"$comp"' not isolated: " + d.get("detail", "")[:160]' ;;
		esac
	done
}

do_project() {
	api POST /v1/projects '{"name":"data-demo"}' >"$WORK/project.json" || return 1
	json 'd["environment"]["id"]' <"$WORK/project.json" >"$WORK/env"
	echo "environment $(cat "$WORK/env")"
}
# The app: psql in a loop against $DATABASE_URL; each success logs the host it reached.
# shellcheck disable=SC2016 # expanded by the container's shell, not this one
APP_CMD='while :; do if psql "$DATABASE_URL" -tAc "select 1" >/dev/null; then echo "CONNECTED ${DATABASE_URL##*@}"; sleep 5; else sleep 2; fi; done'
do_app() {
	env=$(cat "$WORK/env")
	body=$(python3 -c 'import json,sys; print(json.dumps({"op":"create","input":{"name":"app","kind":"service","source":{"image":"postgres:17"},"position":{"x":0,"y":0},"config":{"startCommand":sys.argv[1]}}}))' "$APP_CMD")
	api POST "/v1/environments/$env/changeset/changes" "$body" >"$WORK/cs.json" || return 1
	json '[c["resourceId"] for c in d["changes"] if c["op"]=="create"][0]' <"$WORK/cs.json" >"$WORK/app"
	echo "app $(cat "$WORK/app") (postgres:17 running psql against DATABASE_URL)"
}
do_template() { # quick add Postgres, wired to the app by one edge
	env=$(cat "$WORK/env")
	api POST "/v1/environments/$env/templates/deploy" "{\"templateId\":\"postgres\",\"connectTo\":\"$(cat "$WORK/app")\",\"position\":{\"x\":400,\"y\":0}}" >"$WORK/tpl.json" || return 1
	json 'd["ids"]["postgres"]' <"$WORK/tpl.json" >"$WORK/db"
	json '"db " + d["ids"]["postgres"] + " · wired: " + ", ".join(c["name"] + "=" + c["value"] for c in d.get("connected") or [])' <"$WORK/tpl.json"
}
do_wire() { # the canvas draws the edge from the variable reference (D42)
	api GET "/v1/environments/$(cat "$WORK/env")/view" >"$WORK/view.json" || return 1
	python3 - "$(cat "$WORK/app")" "$(cat "$WORK/db")" "$WORK/view.json" <<'PY'
import json, sys
app, db, path = sys.argv[1:]
d = json.load(open(path))
ws = [w for w in d.get("wires") or [] if {app, db} <= set(str(v) for v in w.values())]
if not ws:
    print("no wire between app and db: " + json.dumps(d.get("wires"))[:300]); sys.exit(1)
print("wire " + json.dumps(ws[0])[:200])
PY
}
do_apply() {
	api POST "/v1/environments/$(cat "$WORK/env")/changeset/apply" "{\"message\":\"$1\",\"deploy\":true}" | json 'str(len(d["deployments"])) + " deployment(s) queued"'
}
latest() { json "(d.get('items', d) if isinstance(d, dict) else d)[0]$1"; }
wait_active() { # resource id file, label
	res=$(cat "$WORK/$1")
	deadline=$(( $(date +%s) + DEPLOY_TIMEOUT ))
	last=
	while [ "$(date +%s)" -lt "$deadline" ]; do
		state=$(api GET "/v1/resources/$res/deployments" | latest "['state']" 2>/dev/null)
		[ "$state" != "$last" ] && printf '%s %s at %ss\n' "$2" "$state" "$(elapsed)" && last=$state
		case $state in
		active) return 0 ;;
		failed | crashed | aborted)
			api GET "/v1/resources/$res/deployments" | latest ".get('message')"
			api GET "/v1/resources/$res/logs?limit=30" | json '"\n".join(x.get("text", "") for x in d)'
			return 1 ;;
		esac
		sleep 3
	done
	echo "$2 still $last after ${DEPLOY_TIMEOUT}s (DEMO_DEPLOY_TIMEOUT)"
	return 1
}
wait_log() { # resource id file, text
	res=$(cat "$WORK/$1")
	deadline=$(( $(date +%s) + 120 ))
	while [ "$(date +%s)" -lt "$deadline" ]; do
		line=$(api GET "/v1/resources/$res/logs?limit=200" | json "next((x['text'] for x in reversed(d) if '$2' in x.get('text', '')), '')")
		[ -n "$line" ] && { echo "log: $line"; return 0; }
		sleep 3
	done
	echo "no log line with '$2' in 120s; last lines:"
	api GET "/v1/resources/$res/logs?limit=15" | json '"\n".join(x.get("text", "") for x in d)'
	return 1
}
do_database() {
	api GET "/v1/resources/$(cat "$WORK/db")/database" | json 'd["engine"] + " " + str(d.get("image")) + " running=" + str(d.get("running")) + " explorer=" + str(d.get("explorer"))'
}
do_explorer() {
	db=$(cat "$WORK/db")
	q='{"query":"create table notes (id serial primary key, body text)","write":true}'
	# A write without confirmation is refused (428 confirmation_required); with it, it runs.
	code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X POST -H 'Content-Type: application/json' -d "$q" "$BASE/v1/resources/$db/database/query")
	[ "$code" = 428 ] || { echo "unconfirmed write gave HTTP $code (want 428)"; return 1; }
	api POST "/v1/resources/$db/database/query" '{"query":"create table notes (id serial primary key, body text)","write":true,"confirm":"yes"}' >/dev/null || return 1
	api POST "/v1/resources/$db/database/query" "{\"query\":\"insert into notes (body) values ('hello from kild')\",\"write\":true,\"confirm\":\"yes\"}" >/dev/null || return 1
	api GET "/v1/resources/$db/database/objects" | json '"objects: " + ", ".join(o["name"] for o in (d.get("objects") if isinstance(d, dict) else d))'
	api GET "/v1/resources/$db/database/browse?schema=public&name=notes" | json '"notes: " + json.dumps(d["rows"])'
}
do_extension() {
	db=$(cat "$WORK/db")
	api PUT "/v1/resources/$db/database/extensions/pg_trgm" '{"enabled":true}' >/dev/null || return 1
	api GET "/v1/resources/$db/database/extensions" | json '"pg_trgm installed " + next((e.get("installedVersion") or "no" for e in (d.get("extensions") if isinstance(d, dict) else d) if e["name"] == "pg_trgm"), "?")'
}
do_pooling() {
	api PUT "/v1/resources/$(cat "$WORK/db")/database/pooling" '{"enabled":true}' >"$WORK/pool.json" || return 1
	json '(d.get("pooling") or {}).get("resourceId")' <"$WORK/pool.json" >"$WORK/pooler"
	[ -s "$WORK/pooler" ] || { echo "no pooler id in: $(head -c 300 "$WORK/pool.json")"; return 1; }
	echo "pooler $(cat "$WORK/pooler")"
}
do_redeploy_app() {
	api POST "/v1/resources/$(cat "$WORK/app")/redeploy" '{}' >/dev/null && echo "app redeploy queued"
}

# ─── database storage quota (ops_dbsize.go) and more templates ───
do_project_id() { json 'd.get("id") or d["project"]["id"]' <"$WORK/project.json" >"$WORK/prj" && echo "project $(cat "$WORK/prj")"; }
do_more_templates() { # MySQL and ClickHouse from the gallery
	env=$(cat "$WORK/env")
	api POST "/v1/environments/$env/templates/deploy" '{"templateId":"mysql","position":{"x":400,"y":300}}' | json 'd["ids"]["mysql"]' >"$WORK/mysql" || return 1
	api POST "/v1/environments/$env/templates/deploy" '{"templateId":"clickhouse","position":{"x":800,"y":0}}' | json 'd["ids"]["clickhouse"]' >"$WORK/ch" || return 1
	echo "mysql $(cat "$WORK/mysql") · clickhouse $(cat "$WORK/ch")"
}
query() { # resource id file, SQL, write (true/false); prints HTTP code and body
	body=$(python3 -c 'import json,sys; print(json.dumps({"query":sys.argv[1],"write":sys.argv[2]=="true","confirm":"yes"}))' "$2" "$3")
	curl -sS -b "$JAR" -X POST -H 'Content-Type: application/json' -d "$body" -w '\n%{http_code}' "$BASE/v1/resources/$(cat "$WORK/$1")/database/query"
}
must() { # resource id file, SQL: a confirmed write that must succeed
	out=$(query "$1" "$2" true)
	case $(printf '%s' "$out" | tail -n 1) in 2*) return 0 ;; esac
	printf '%s\n' "$out"
	return 1
}
do_mysql_table() { # MySQL restarts once after its first init: wait until it takes the write
	until_ok 120 "mysql reachable" must mysql "create table items (id int primary key)" && must mysql "insert into items values (1)" && echo "mysql: items created"; }
setting() { # METHOD scope key [value] (project scope uses our project)
	q=; [ "$2" = project ] && q="?id=$(cat "$WORK/prj")"
	if [ $# -ge 4 ]; then api "$1" "/v1/config/$2/$3$q" "{\"value\":$4}" >/dev/null; else api "$1" "/v1/config/$2/$3$q" >/dev/null; fi
}
until_ok() { # seconds, label, command…: retries until the command succeeds
	secs=$1; label=$2; shift 2
	deadline=$(( $(date +%s) + secs ))
	while [ "$(date +%s)" -lt "$deadline" ]; do
		if out=$("$@" 2>&1); then echo "$out"; return 0; fi
		sleep 2
	done
	echo "$label not reached in ${secs}s; last: $(printf '%s' "$out" | tail -n 3)"
	return 1
}
sized() { # resource id file: prints the measured size, fails until there is one
	api GET "/v1/resources/$(cat "$WORK/$1")/database" | json 'd.get("sizeBytes")' | grep -E '^[0-9]+$' | sed "s/^/$1 size /"
}
do_sizes() {
	setting PUT instance db.size.interval '"5s"' || return 1
	until_ok 90 "postgres size" sized db && until_ok 90 "mysql size" sized mysql
}
refused() { # resource id file, SQL: a write refused with 403 quota_exceeded
	out=$(query "$1" "$2" true)
	[ "$(printf '%s' "$out" | tail -n 1)" = 403 ] && printf '%s' "$out" | sed '$d' | json 'd["code"] + ": " + d["detail"]' | grep '^quota_exceeded'
}
do_quota_full() {
	setting PUT project quota.project.database_bytes 1048576 || return 1
	until_ok 60 "postgres write refused" refused db "insert into notes (body) values ('over quota')" &&
		refused mysql "insert into items values (2)" | sed 's/^/mysql /' | cut -c1-140 &&
		{ out=$(query db "delete from notes where body = 'nothing'" true); [ "$(printf '%s' "$out" | tail -n 1)" = 200 ] || { echo "a DELETE at the quota gave: $out"; return 1; }; echo "DELETE still runs"; }
}
ro() { # resource id file, SQL, want: the read's first cell matches want
	out=$(query "$1" "$2" false)
	cell=$(printf '%s' "$out" | sed '$d' | json 'str(d["result"]["rows"][0][0])' 2>/dev/null)
	[ "$cell" = "$3" ] && { echo "$1: $2 = $cell"; return 0; }
	echo "$1: $2 gave ${cell:-$(printf '%s' "$out" | tr '\n' ' ' | cut -c1-200)}"
	return 1
}
do_read_only() { # after the DELETE check: a read-only database refuses that too
	setting PUT project db.quota.read_only true || return 1
	until_ok 60 "postgres read-only" ro db "show default_transaction_read_only" on &&
		until_ok 60 "mysql read-only" ro mysql "select @@global.super_read_only" 1
}
do_quota_clear() {
	setting DELETE project quota.project.database_bytes || return 1
	until_ok 60 "postgres writable" ro db "show default_transaction_read_only" off &&
		until_ok 60 "mysql writable" ro mysql "select @@global.super_read_only" 0 &&
		must db "insert into notes (body) values ('under quota again')" && must mysql "insert into items values (3)" && echo "writes run again"
}
do_clickhouse() { # no explorer engine: the view says so; the server answers on 8123 inside its network
	api GET "/v1/resources/$(cat "$WORK/ch")/database" | json '"clickhouse image=" + str(d.get("image")) + " running=" + str(d.get("running")) + " explorer=" + str(d.get("explorer"))'
}

say "Kild data demo · prefix $PREFIX · port $PORT"
step "install (install.sh)" do_install
step "server healthy" do_health
step "setup: owner account" do_setup
step "setup: recovery key saved" do_recovery
step "components (wizard apply)" do_components
if [ "${DEMO_ISOLATE:-1}" = 1 ]; then step "isolate components (test)" do_isolate; fi
step "new project" do_project
step "app service (staged)" do_app
step "Postgres template + edge" do_template
step "canvas wire" do_wire
step "apply and deploy" do_apply "data demo"
step "postgres active" wait_active db postgres
step "app active" wait_active app app
step "app connects (direct)" wait_log app "CONNECTED"
step "database view" do_database
step "explorer: confirmed write" do_explorer
step "extension pg_trgm" do_extension
if [ "${DEMO_QUOTA:-1}" = 1 ]; then
	step "project id" do_project_id
	step "MySQL + ClickHouse templates" do_more_templates
	step "apply templates" do_apply "mysql and clickhouse"
	step "mysql active" wait_active mysql mysql
	step "clickhouse active" wait_active ch clickhouse
	step "clickhouse view" do_clickhouse
	step "mysql: confirmed write" do_mysql_table
	step "sizes measured" do_sizes
	step "quota full: writes refused" do_quota_full
	step "quota full: read-only" do_read_only
	step "quota cleared: writable" do_quota_clear
fi
if [ "${DEMO_POOLING:-1}" = 1 ]; then
	step "pooling on (staged)" do_pooling
	step "apply pooling" do_apply "pooling"
	step "pooler active" wait_active pooler pgbouncer
	step "redeploy app" do_redeploy_app
	step "app connects (pooled)" wait_log app ":6432"
fi
if [ "$failed" = 0 ]; then say "data demo: every step passed in $(elapsed)s"; exit 0; fi
say "data demo: failed after $(elapsed)s"
exit 1
