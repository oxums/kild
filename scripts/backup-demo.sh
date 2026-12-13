#!/bin/sh
# shellcheck disable=SC2317 # the do_* step functions run through step(); shellcheck cannot see the calls
# Backup demo on a Linux test host (P2 backup exit, docs/23):
#   install → setup → new project → an app service and the Postgres template
#   wired to it by one edge → deploy → known rows written (explorer, confirmed
#   write) → a second environment (duplicate, deployed; its Postgres starts
#   empty) → back up production's Postgres → a row written after the backup →
#   staged restore into the second environment → swap (typed confirmation) →
#   deploy the staged change → the second environment holds exactly the
#   backed-up rows, production is untouched → restore test (verify).
#
# Runs against a throwaway prefix, unit name, bridge prefix and ports (docs/21
# "Linux test host"; this demo uses 19410-19449). Run as root, from Windows:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild-backup ./cmd/kild
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/scripts/backup-demo.sh </dev/null
# Remove a kept run: … backup-demo.sh cleanup
#
# Settings (env):
#   DEMO_BINARY          kild binary to install (default <repo>/bin/linux/kild-backup)
#   DEMO_PORT            server port (default 19410; the components take +1…+4)
#   DEMO_NAME            unit name and prefix (default kild-backup-demo)
#   DEMO_NET_PREFIX      the agent's bridge/netns/nft prefix (default kild-bkd-)
#   DEMO_DEPLOY_TIMEOUT  seconds to wait for each deployment (default 1200: a resource's first
#                        start copies its image into its user-namespace ID range, minutes on WSL)
#   DEMO_BACKUP_TIMEOUT  seconds to wait for a backup, restore or restore test (default 900)
#   DEMO_ENV2            the second environment's name (default staging)
#   DEMO_VERIFY=0        skip the restore test
#   DEMO_KEEP=1          leave the install in place afterwards
#   DEMO_ISOLATE=0       keep the components' default names and ports
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(dirname -- "$here")
BIN=${DEMO_BINARY:-$repo_root/bin/linux/kild-backup}
PORT=${DEMO_PORT:-19410}
NAME=${DEMO_NAME:-kild-backup-demo}
NETP=${DEMO_NET_PREFIX:-kild-bkd-}
DEPLOY_TIMEOUT=${DEMO_DEPLOY_TIMEOUT:-1200}
BACKUP_TIMEOUT=${DEMO_BACKUP_TIMEOUT:-900}
ENV2=${DEMO_ENV2:-staging}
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
		printf '  BLOCKED %-30s (an earlier step failed)\n' "$name"
		return 1
	fi
	t0=$(date +%s)
	if out=$("$@" 2>&1); then
		printf '  PASS    %-30s %3ss  %s\n' "$name" "$(( $(date +%s) - t0 ))" "$(printf '%s' "$out" | tail -n 1)"
		return 0
	fi
	printf '  FAIL    %-30s %3ss\n' "$name" "$(( $(date +%s) - t0 ))"
	printf '%s\n' "$out" | tail -n 30 | sed 's/^/            /'
	failed=1
	blocked=1
	return 1
}

# json EXPR: reads JSON on stdin, prints the Python expression over `d`.
json() { python3 -c "import json,sys; d=json.load(sys.stdin); v=$1; print(v if v is not None else '')"; }

api() { # METHOD PATH [BODY]; on an HTTP error prints the problem body and fails
	if [ $# -ge 3 ]; then
		resp=$(curl -sS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" -w '\n%{http_code}' "$BASE$2") || return 1
	else
		resp=$(curl -sS -b "$JAR" -c "$JAR" -X "$1" -w '\n%{http_code}' "$BASE$2") || return 1
	fi
	code=$(printf '%s' "$resp" | tail -n 1)
	case $code in
	2*) printf '%s' "$resp" | sed '$d' ;;
	*) printf 'HTTP %s from %s %s: %s\n' "$code" "$1" "$2" "$(printf '%s' "$resp" | sed '$d' | head -c 800)" >&2; return 1 ;;
	esac
}
cli() { KILD_URL=$BASE KILD_TOKEN=$(cat "$WORK/token") NO_COLOR=1 "$BIN" "$@"; }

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
		say "kept: sh $here/backup-demo.sh cleanup"
	else
		sh "$here/install.sh" --uninstall --purge --yes --name "$NAME" --prefix "$PREFIX" >"$WORK/uninstall.log" 2>&1 ||
			say "cleanup failed: see $WORK/uninstall.log"
		# The service user carries the test prefix; the uninstaller keeps users on purpose.
		if getent passwd "$NAME" >/dev/null; then userdel "$NAME" 2>/dev/null; fi
		workloads_cleanup
		case $PREFIX in /var/lib/kild-backup-demo*) rm -rf "$PREFIX" ;; esac # our throwaway prefix root
		rm -rf "/run/$NAME" 2>/dev/null
		left=$(leftovers)
		if [ -n "$left" ]; then say "cleanup left behind:"; printf '%s\n' "$left" | sed 's/^/  /'; else say "cleanup: host clean (no $NAME/$NETP leftovers)"; fi
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if [ "$(id -u)" != 0 ]; then
	say "backup-demo.sh needs root (it installs systemd units). Run: wsl -d Ubuntu -u root -- sh $0"
	exit 2
fi
if [ "${1:-}" = cleanup ]; then # remove a kept run (DEMO_KEEP=1) and everything with our prefix
	DEMO_KEEP=0
	exit 0 # the EXIT trap runs cleanup
fi
if [ ! -x "$BIN" ]; then
	say "No kild binary at $BIN. Build it: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild-backup ./cmd/kild"
	exit 2
fi
for t in curl python3; do
	command -v "$t" >/dev/null 2>&1 || { say "backup-demo.sh needs $t: apt-get install -y $t"; exit 2; }
done
if ss -ltn 2>/dev/null | awk '{print $4}' | grep -Eq ":($PORT|$((PORT + 1))|$((PORT + 2))|$((PORT + 3))|$((PORT + 4)))\$"; then
	say "A port in $PORT-$((PORT + 4)) is in use (ss -ltnp | grep $PORT). A kept run? sh $0 cleanup. Or pick others: DEMO_PORT=<port>"
	trap - EXIT
	rm -rf "$WORK"
	exit 2
fi

# ---- install and setup (same as data-demo.sh) ----

do_install() {
	# The agent's own settings (install.sh --name already prefixes socket, token, state, cgroup and
	# containerd namespace): the bridge prefix, so it never touches another kild-* interface.
	mkdir -p "$PREFIX/etc/$NAME" && printf 'agent:\n  network:\n    prefix: %s\n' "$NETP" >"$PREFIX/etc/$NAME/agent.yaml" || return 1
	NO_COLOR=1 sh "$here/install.sh" --binary "$BIN" --yes --prefix "$PREFIX" --name "$NAME" --user "$NAME" --port "$PORT" >"$WORK/install.log" 2>&1 ||
		{ tail -n 30 "$WORK/install.log"; return 1; }
	echo "installed under $PREFIX"
}
do_health() { api GET /v1/health | json 'd["status"] + " " + d["version"]'; }
do_setup() {
	link=$(find "$PREFIX" -name setup-link -type f | head -n 1)
	[ -n "$link" ] || { echo "no setup-link file under $PREFIX"; return 1; }
	token=$(sed 's/.*token=//' "$link")
	api POST /v1/setup "{\"token\":\"$token\",\"name\":\"Backup Demo\",\"email\":\"demo@example.com\",\"password\":\"correct horse battery staple\"}" | json 'd["user"]["email"]'
}
do_recovery() {
	api GET /v1/setup/recovery-key | json 'd["keyId"]' >/dev/null || return 1
	api POST /v1/setup/recovery-key/saved >/dev/null && echo saved
}
do_components() { # the wizard's Summary › Apply: every proposed component this host can run
	api GET /v1/setup/components >"$WORK/props.json" || return 1
	want=$(json 'json.dumps({"components": [p["component"] for p in d if p["available"] and not p.get("existing")]})' <"$WORK/props.json")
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
		{ api PUT "/v1/components/$id/config" "{\"config\":$cfg}" >/dev/null && echo "$comp isolated"; } || echo "$comp not isolated"
	done
}
do_token() { # an API token for the CLI (kild backup list)
	exp=$(python3 -c 'import datetime; print((datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(hours=2)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
	api POST /v1/me/tokens "{\"type\":\"pat\",\"name\":\"backup-demo\",\"expiresAt\":\"$exp\"}" | json 'd["secret"]' >"$WORK/token" || return 1
	[ -s "$WORK/token" ] && echo "token for the CLI"
}

# ---- production: app + Postgres wired by one edge ----

do_project() {
	api POST /v1/projects '{"name":"backup-demo"}' >"$WORK/project.json" || return 1
	json 'd["environment"]["id"]' <"$WORK/project.json" >"$WORK/env"
	echo "production $(cat "$WORK/env")"
}
# shellcheck disable=SC2016 # expanded by the container's shell, not this one
APP_CMD='while :; do if psql "$DATABASE_URL" -tAc "select 1" >/dev/null; then echo "CONNECTED ${DATABASE_URL##*@}"; sleep 5; else sleep 2; fi; done'
do_app() {
	body=$(python3 -c 'import json,sys; print(json.dumps({"op":"create","input":{"name":"app","kind":"service","source":{"image":"postgres:17"},"position":{"x":0,"y":0},"config":{"startCommand":sys.argv[1]}}}))' "$APP_CMD")
	api POST "/v1/environments/$(cat "$WORK/env")/changeset/changes" "$body" >"$WORK/cs.json" || return 1
	json '[c["resourceId"] for c in d["changes"] if c["op"]=="create"][0]' <"$WORK/cs.json" >"$WORK/app"
	echo "app $(cat "$WORK/app")"
}
do_template() { # quick add Postgres, wired to the app by one edge
	api POST "/v1/environments/$(cat "$WORK/env")/templates/deploy" "{\"templateId\":\"postgres\",\"connectTo\":\"$(cat "$WORK/app")\",\"position\":{\"x\":400,\"y\":0}}" >"$WORK/tpl.json" || return 1
	json 'd["ids"]["postgres"]' <"$WORK/tpl.json" >"$WORK/db"
	json '"db " + d["ids"]["postgres"] + " · wired: " + ", ".join(c["name"] + "=" + c["value"] for c in d.get("connected") or [])' <"$WORK/tpl.json"
}
do_apply() { # env id file, message
	api POST "/v1/environments/$(cat "$WORK/$1")/changeset/apply" "{\"message\":\"$2\",\"deploy\":true}" | json 'str(len(d["deployments"])) + " deployment(s) queued"'
}
latest() { json "(d.get('items', d) if isinstance(d, dict) else d)[0]$1"; }
wait_active() { # resource id file, label [deployment id file to skip: wait for a newer one]
	res=$(cat "$WORK/$1")
	skip=
	[ $# -ge 3 ] && skip=$(cat "$WORK/$3")
	deadline=$(( $(date +%s) + DEPLOY_TIMEOUT ))
	last=
	while [ "$(date +%s)" -lt "$deadline" ]; do
		api GET "/v1/resources/$res/deployments" >"$WORK/deps.json" 2>/dev/null || { sleep 3; continue; }
		id=$(latest "['id']" <"$WORK/deps.json" 2>/dev/null)
		state=$(latest "['state']" <"$WORK/deps.json" 2>/dev/null)
		[ -n "$skip" ] && [ "$id" = "$skip" ] && state="(previous deployment)"
		[ "$state" != "$last" ] && printf '%s %s at %ss\n' "$2" "$state" "$(elapsed)" && last=$state
		case $state in
		active) echo "$id" >"$WORK/$1.dep"; return 0 ;;
		failed | crashed | aborted)
			latest ".get('message')" <"$WORK/deps.json"
			api GET "/v1/resources/$res/logs?limit=30" | json '"\n".join(x.get("text", "") for x in d)'
			return 1 ;;
		esac
		sleep 3
	done
	echo "$2 still $last after ${DEPLOY_TIMEOUT}s (DEMO_DEPLOY_TIMEOUT); the deployment and its last log lines:"
	json 'json.dumps((d.get("items", d) if isinstance(d, dict) else d)[0])[:1500]' <"$WORK/deps.json"
	api GET "/v1/resources/$res/logs?limit=20" | json '"\n".join(x.get("text", "") for x in d)'
	return 1
}

# sql DB_ID_FILE QUERY [write]: runs one statement through the explorer, prints the rows as JSON.
sql() {
	body=$(python3 -c 'import json,sys; q={"query":sys.argv[1]}; q.update({"write":True,"confirm":"yes"} if sys.argv[2]=="w" else {}); print(json.dumps(q))' "$2" "${3:-r}")
	api POST "/v1/resources/$(cat "$WORK/$1")/database/query" "$body" >"$WORK/q.json" || return 1
	json 'json.dumps(d["result"]["rows"])' <"$WORK/q.json"
}
wait_db() { # DB_ID_FILE: an active deployment may still be running initdb; wait until it answers
	deadline=$(( $(date +%s) + 180 ))
	until sql "$1" "select 1" >/dev/null 2>"$WORK/q.err"; do
		[ "$(date +%s)" -lt "$deadline" ] || { cat "$WORK/q.err"; echo "the database did not answer within 180s"; return 1; }
		sleep 3
	done
}
ROWS='[["alpha"], ["bravo"], ["charlie"]]'
do_write_rows() {
	wait_db db || return 1
	db=$(cat "$WORK/db")
	# A write without confirmation is refused (428 confirmation_required).
	code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X POST -H 'Content-Type: application/json' \
		-d '{"query":"create table notes (id serial primary key, body text)","write":true}' "$BASE/v1/resources/$db/database/query")
	[ "$code" = 428 ] || { echo "unconfirmed write gave HTTP $code (want 428)"; return 1; }
	sql db "create table notes (id serial primary key, body text)" w >/dev/null || return 1
	sql db "insert into notes (body) values ('alpha'), ('bravo'), ('charlie')" w >/dev/null || return 1
	got=$(sql db "select body from notes order by id") || return 1
	[ "$got" = "$ROWS" ] || { echo "production notes: $got (want $ROWS)"; return 1; }
	echo "production notes: $got"
}

# ---- the second environment ----

do_duplicate() { # a copy of production, applied and deployed; volumes and databases start empty
	api POST "/v1/environments/$(cat "$WORK/env")/duplicate" "{\"name\":\"$ENV2\",\"mode\":\"deploy\"}" >"$WORK/dup.json" || return 1
	json 'd["environment"]["id"]' <"$WORK/dup.json" >"$WORK/env2"
	api GET "/v1/environments/$(cat "$WORK/env")/document" >"$WORK/doc1.json" || return 1
	api GET "/v1/environments/$(cat "$WORK/env2")/document" >"$WORK/doc2.json" || return 1
	dbname=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d=d.get("document",d); print(d["resources"][sys.argv[2]]["name"])' "$WORK/doc1.json" "$(cat "$WORK/db")") || return 1
	echo "$dbname" >"$WORK/dbname"
	python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d=d.get("document",d); print(next(i for i,r in d["resources"].items() if r["name"]==sys.argv[2]))' "$WORK/doc2.json" "$dbname" >"$WORK/db2" || return 1
	json '"; ".join(n.get("text") or n.get("message") or json.dumps(n) for n in d["notes"])' <"$WORK/dup.json"
	echo "$ENV2 $(cat "$WORK/env2") · $dbname $(cat "$WORK/db2") · $(json 'str(len(d["deployments"]))' <"$WORK/dup.json") deployment(s)"
}
do_env2_empty() { # the copy's database is empty: whatever arrives later came from the backup
	wait_db db2 || return 1
	got=$(sql db2 "select count(*) from information_schema.tables where table_name = 'notes'") || return 1
	[ "$got" = '[[0]]' ] || { echo "$ENV2 already has a notes table ($got)"; return 1; }
	echo "$ENV2 has no notes table"
}

# ---- backup, restore, swap ----

do_backup() {
	api POST /v1/backups "{\"environmentId\":\"$(cat "$WORK/env")\",\"resourceId\":\"$(cat "$WORK/db")\",\"note\":\"backup demo\"}" >"$WORK/bk.json" || return 1
	json 'd["id"]' <"$WORK/bk.json" >"$WORK/backup"
	bk=$(cat "$WORK/backup")
	deadline=$(( $(date +%s) + BACKUP_TIMEOUT ))
	while [ "$(date +%s)" -lt "$deadline" ]; do
		api GET "/v1/backups/$bk" >"$WORK/bk.json" || return 1
		case $(json 'd["state"]' <"$WORK/bk.json") in
		succeeded)
			json '"backup " + d["id"] + ": " + d["method"] + " " + d["engine"] + " " + str(d.get("engineVersion")) + ", " + str(d["sizeBytes"]) + " B (" + str(d["storedBytes"]) + " B stored, key " + d["keyId"][:12] + ")"' <"$WORK/bk.json"
			return 0 ;;
		failed)
			json 'json.dumps(d["error"])' <"$WORK/bk.json"
			api GET "/v1/backups/$bk/logs" | tail -n 20
			return 1 ;;
		esac
		sleep 2
	done
	echo "backup $bk still $(json 'd["state"]' <"$WORK/bk.json") after ${BACKUP_TIMEOUT}s (DEMO_BACKUP_TIMEOUT)"
	api GET "/v1/backups/$bk/logs" | tail -n 20
	return 1
}
do_backup_list() { cli backup list --env "$(cat "$WORK/env")"; }
do_write_after() { # a row the backup must not have
	sql db "insert into notes (body) values ('after-backup')" w >/dev/null || return 1
	echo "production notes: $(sql db "select body from notes order by id")"
}
do_restore() {
	api POST /v1/restores "{\"backupId\":\"$(cat "$WORK/backup")\",\"targetEnvironmentId\":\"$(cat "$WORK/env2")\"}" >"$WORK/rst.json" || return 1
	json 'd["id"]' <"$WORK/rst.json" >"$WORK/restore"
	rst=$(cat "$WORK/restore")
	deadline=$(( $(date +%s) + BACKUP_TIMEOUT ))
	last=
	while [ "$(date +%s)" -lt "$deadline" ]; do
		api GET "/v1/restores/$rst" >"$WORK/rst.json" || return 1
		state=$(json 'd["state"]' <"$WORK/rst.json")
		[ "$state" != "$last" ] && printf 'restore %s at %ss\n' "$state" "$(elapsed)" && last=$state
		case $state in
		ready)
			json '" · ".join(s["name"] + "=" + s["state"] for s in d["steps"])' <"$WORK/rst.json"
			echo "restore $rst ready into $(json 'd["targetResourceName"]' <"$WORK/rst.json") in $ENV2"
			return 0 ;;
		failed | aborted)
			json 'json.dumps(d.get("error")) + "\n" + "\n".join(s["name"] + "=" + s["state"] + " " + (s.get("message") or "") for s in d["steps"])' <"$WORK/rst.json"
			api GET "/v1/restores/$rst/logs" | tail -n 20
			return 1 ;;
		esac
		sleep 2
	done
	echo "restore $rst still $last after ${BACKUP_TIMEOUT}s (DEMO_BACKUP_TIMEOUT)"
	api GET "/v1/restores/$rst/logs" | tail -n 20
	return 1
}
do_swap() {
	rst=$(cat "$WORK/restore")
	# Without the typed confirmation the swap is refused (428 confirmation_required).
	code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X POST -H 'Content-Type: application/json' -d '{"confirm":"nope"}' "$BASE/v1/restores/$rst/swap")
	[ "$code" = 428 ] || { echo "swap without the right confirmation gave HTTP $code (want 428)"; return 1; }
	api POST "/v1/restores/$rst/swap" "{\"confirm\":\"$(cat "$WORK/dbname")\"}" >"$WORK/swap.json" || return 1
	json '"swapped (" + d["restore"]["state"] + "); staged changeset " + d["changesetId"]' <"$WORK/swap.json"
}
do_staged() { # what the swap staged in the second environment
	api GET "/v1/environments/$(cat "$WORK/env2")/changeset" | json '"; ".join(c["op"] + " " + str(c.get("resourceId", "")) + " " + str(c.get("summary") or c.get("path") or "") for c in d["changes"])'
}

# ---- verify ----

do_verify_env2() {
	wait_db db2 || return 1
	got=$(sql db2 "select body from notes order by id") || return 1
	[ "$got" = "$ROWS" ] || { echo "$ENV2 notes: $got (want $ROWS: the rows at backup time)"; return 1; }
	echo "$ENV2 notes: $got"
}
do_verify_prod() {
	want='[["alpha"], ["bravo"], ["charlie"], ["after-backup"]]'
	got=$(sql db "select body from notes order by id") || return 1
	[ "$got" = "$want" ] || { echo "production notes: $got (want $want)"; return 1; }
	dep=$(api GET "/v1/resources/$(cat "$WORK/db")/deployments" | latest "['id']") || return 1
	[ "$dep" = "$(cat "$WORK/db.dep")" ] || { echo "production postgres was redeployed ($(cat "$WORK/db.dep") → $dep)"; return 1; }
	echo "production untouched: notes $got, deployment $dep"
}
do_restore_test() {
	bk=$(cat "$WORK/backup")
	api POST "/v1/backups/$bk/verify" '{}' >/dev/null || return 1
	deadline=$(( $(date +%s) + BACKUP_TIMEOUT ))
	while [ "$(date +%s)" -lt "$deadline" ]; do
		api GET "/v1/backups/$bk" >"$WORK/bk.json" || return 1
		case $(json '(d.get("restoreTest") or {}).get("state")' <"$WORK/bk.json") in
		passed) json '"restore test passed: " + json.dumps(d["restoreTest"])[:200]' <"$WORK/bk.json"; return 0 ;;
		failed)
			json 'json.dumps(d["restoreTest"])' <"$WORK/bk.json"
			return 1 ;;
		esac
		sleep 2
	done
	echo "restore test still $(json '(d.get("restoreTest") or {}).get("state")' <"$WORK/bk.json") after ${BACKUP_TIMEOUT}s"
	return 1
}

say "Kild backup demo · prefix $PREFIX · port $PORT"
step "install (install.sh)" do_install
step "server healthy" do_health
step "setup: owner account" do_setup
step "setup: recovery key saved" do_recovery
step "components (wizard apply)" do_components
if [ "${DEMO_ISOLATE:-1}" = 1 ]; then step "isolate components (test)" do_isolate; fi
step "API token (CLI)" do_token
step "new project" do_project
step "app service (staged)" do_app
step "Postgres template + edge" do_template
step "apply and deploy" do_apply env "backup demo"
step "postgres active" wait_active db postgres
step "app active" wait_active app app
step "known rows (explorer write)" do_write_rows
step "duplicate env ($ENV2)" do_duplicate
step "$ENV2 postgres active" wait_active db2 "$ENV2 postgres"
step "$ENV2 starts empty" do_env2_empty
step "back up production postgres" do_backup
step "kild backup list" do_backup_list
step "row written after backup" do_write_after
step "restore into $ENV2 (staged)" do_restore
step "swap (typed confirmation)" do_swap
step "staged change in $ENV2" do_staged
step "apply and deploy $ENV2" do_apply env2 "restore from backup"
step "$ENV2 postgres redeployed" wait_active db2 "$ENV2 postgres" db2.dep
step "$ENV2 has the backed-up rows" do_verify_env2
step "production untouched" do_verify_prod
if [ "${DEMO_VERIFY:-1}" = 1 ]; then step "restore test (verify)" do_restore_test; fi
if [ "$failed" = 0 ]; then say "backup demo: every step passed in $(elapsed)s"; exit 0; fi
say "backup demo: failed after $(elapsed)s"
exit 1
