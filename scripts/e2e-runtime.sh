#!/bin/sh
# shellcheck disable=SC2317 # the do_* step functions run through step()
# P2 runtime demo on the Linux test host (OXU-642): file mounts, 3 replicas
# behind the internal LB, public TCP and UDP ports, a cron run now, a service
# that sleeps and wakes on a request, and a failing pre-deploy command that
# stops a deploy while the old one keeps serving.
#
# It first runs the P1 golden path (scripts/e2e-golden.sh) under its own
# name and ports and keeps that install, then demos against it, then removes
# everything. Run as root, from Windows:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild-runtime ./cmd/kild
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/scripts/e2e-runtime.sh </dev/null
#
# Settings (env): RT_PORT (19500; components +1…+4, public L4 ports 19550–19599),
# RT_NAME (kild-runtime-e2e), RT_NET_PREFIX (kild-rtm-), RT_TIMEOUT (seconds per wait, 240),
# RT_KEEP=1 to leave the install for a look; `… e2e-runtime.sh demo` reruns only the demo against it.
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
PORT=${RT_PORT:-19500}
NAME=${RT_NAME:-kild-runtime-e2e}
NETP=${RT_NET_PREFIX:-kild-rtm-}
TIMEOUT=${RT_TIMEOUT:-240}
WAKE=${RT_WAKE:-180} # seconds a held request may wait (deploy.sleep.wake_timeout); slow container starts need more than the 1m default
RUN=$(date +%s | tail -c 6) # names and hosts per run, so `demo` can rerun against a kept install
BASE=http://127.0.0.1:$PORT
HTTPS=$((PORT + 2))
WORK=$(mktemp -d "${TMPDIR:-/var/tmp}/$NAME.XXXXXX") || exit 1
JAR=$WORK/cookies
failed=0
blocked=0

say() { printf '%s\n' "$*"; }
step() {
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
	printf '%s\n' "$out" | tail -n 25 | sed 's/^/            /'
	failed=1
	blocked=1
	return 1
}
json() { python3 -c "import json,sys; d=json.load(sys.stdin); v=$1; print(v if v is not None else '')"; }
api() {
	if [ $# -ge 3 ]; then
		curl -fsS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" "$BASE$2"
	else
		curl -fsS -b "$JAR" -c "$JAR" -X "$1" "$BASE$2"
	fi
}
# apiv prints the body of a failed call too (for its message).
apiv() { curl -sS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" "$BASE$2"; }

golden_env() { E2E_BINARY=${RT_BINARY:-$(dirname -- "$here")/bin/linux/kild-runtime} E2E_NAME=$NAME E2E_PORT=$PORT E2E_NET_PREFIX=$NETP E2E_DOMAIN=golden-rt.kild.localhost "$@"; }

cleanup() {
	if [ "${RT_KEEP:-0}" = 1 ]; then
		say "kept: RT_KEEP=0 sh $0 cleanup"
	else
		golden_env sh "$here/e2e-golden.sh" cleanup | sed 's/^/  /'
		case /var/lib/$NAME in /var/lib/kild-runtime-*) rm -rf "/var/lib/$NAME" ;; esac
		[ -e "/var/lib/$NAME" ] && say "cleanup left /var/lib/$NAME"
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

[ "$(id -u)" = 0 ] || { say "Needs root: wsl -d Ubuntu -u root -- sh $0"; exit 2; }
[ "${1:-}" = cleanup ] && { RT_KEEP=0; exit 0; }

say "== P1 golden path (kept for the runtime demo) =="
golden=0
if [ "${1:-}" = demo ]; then # reuse a kept install (RT_KEEP=1): skip the golden path
	RT_KEEP=1
	curl -fsS "$BASE/v1/health" >/dev/null 2>&1 || { say "No kept install answers on $BASE; run without demo first"; exit 1; }
elif ! (export E2E_KEEP=1; golden_env sh "$here/e2e-golden.sh" </dev/null); then
	golden=1
	curl -fsS "$BASE/v1/health" >/dev/null 2>&1 || { say "golden path failed before the server was up; the runtime demo needs its install"; exit 1; }
	say "golden path failed; the runtime demo goes on against its install"
fi

# ---- helpers over the API ----
wait_state() { # resource-id want-state [deployment-id]
	end=$(($(date +%s) + TIMEOUT))
	while [ "$(date +%s)" -lt "$end" ]; do
		st=$(api GET "/v1/environments/$ENV/deployments" | json "next((x['state'] + '|' + (x.get('message') or '') for x in d['items'] if x['resourceId']=='$1' and ('${3:-}'=='' or x['id']=='${3:-}')), '')")
		case ${st%%|*} in
		"$2") echo "$st"; return 0 ;;
		failed | crashed | aborted) [ "$2" != failed ] && { echo "$st"; return 1; } ;;
		esac
		sleep 2
	done
	echo "still ${st:-nothing} after ${TIMEOUT}s"
	return 1
}
stage() { # body → prints the resource id a create made (ids seen before are skipped)
	touch "$WORK/seen"
	api POST "/v1/environments/$ENV/changeset/changes" "$1" >"$WORK/cs.json" || { apiv POST "/v1/environments/$ENV/changeset/changes" "$1"; return 1; }
	id=$(json "next((c['resourceId'] for c in d['changes'] if c['op']=='create' and c['resourceId'] not in open('$WORK/seen').read().split()), '')" <"$WORK/cs.json")
	[ -n "$id" ] && echo "$id" >>"$WORK/seen"
	echo "$id"
}
apply() { api POST "/v1/environments/$ENV/changeset/apply" "{\"message\":\"$1\",\"deploy\":true}"; }
pubport() { # resource-id kind
	api GET "/v1/environments/$ENV/view" | json "next((m.get('publicPort') for r in d['resources'] if r['id']=='$1' for m in (r.get('config') or {}).get('domains', []) if m.get('kind')=='$2'), '')"
}
https_get() { curl -ksS --max-time "${2:-10}" --resolve "$1:$HTTPS:127.0.0.1" -D "$WORK/headers" "https://$1:$HTTPS/"; }

do_login() {
	api POST /v1/session '{"email":"e2e@example.com","password":"correct horse battery staple"}' | json 'd["user"]["email"]' || return 1
	for kv in ui.forms.domains.tcp_port_min=$((PORT + 50)) ui.forms.domains.tcp_port_max=$((PORT + 99)) deploy.sleep.check_interval=3000 deploy.sleep.wake_timeout=$((WAKE * 1000)); do
		api PUT "/v1/config/instance/${kv%%=*}" "{\"value\":${kv#*=}}" >/dev/null || { echo "config ${kv%%=*} refused"; return 1; }
	done
	api POST /v1/projects '{"name":"runtime-'"$RUN"'"}' | json 'd["environment"]["id"]' >"$WORK/env" || return 1
	echo "environment $(cat "$WORK/env")"
}

NGINX_CONF='server { listen 80; location / { default_type text/plain; return 200 \"replica $server_addr\\n\"; } }'
ECHO_PY='import socket, threading\ndef tcp():\n    s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind((\"0.0.0.0\", 7000)); s.listen()\n    while True:\n        c, _ = s.accept(); c.sendall(c.recv(1024)); c.close()\nthreading.Thread(target=tcp, daemon=True).start()\nu = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); u.bind((\"0.0.0.0\", 7001))\nprint(\"echo on tcp 7000 and udp 7001\", flush=True)\nwhile True:\n    b, a = u.recvfrom(1500); u.sendto(b\"udp:\" + b, a)\n'

do_stage() {
	ENV=$(cat "$WORK/env")
	web=$(stage '{"op":"create","input":{"name":"web","kind":"service","source":{"image":"nginx:alpine"},"position":{"x":0,"y":0},"config":{"replicas":3,"domains":[{"kind":"generated","host":"web-rt'"$RUN"'.kild.localhost","port":80}]}}}') || return 1
	stage "{\"op\":\"update\",\"resourceId\":\"$web\",\"patch\":{\"files\":[{\"path\":\"/etc/nginx/conf.d/default.conf\",\"content\":\"$NGINX_CONF\"}]}}" >/dev/null || return 1
	nap=$(stage '{"op":"create","input":{"name":"nap","kind":"service","source":{"image":"nginx:alpine"},"position":{"x":300,"y":0},"config":{"sleepWhenIdle":true,"sleepAfter":10,"domains":[{"kind":"generated","host":"nap-rt'"$RUN"'.kild.localhost","port":80}]}}}') || return 1
	tick=$(stage '{"op":"create","input":{"name":"tick","kind":"cron","source":{"image":"alpine:3"},"position":{"x":0,"y":300},"config":{"cronSchedule":"0 0 1 1 *","startCommand":"echo tick from cron; uname -m"}}}') || return 1
	echo_=$(stage '{"op":"create","input":{"name":"echo","kind":"service","source":{"image":"python:3-alpine"},"position":{"x":300,"y":300},"config":{"startCommand":"python3 /app/echo.py","domains":[{"kind":"tcp","port":7000},{"kind":"udp","port":7001}]}}}') || return 1
	stage "{\"op\":\"update\",\"resourceId\":\"$echo_\",\"patch\":{\"files\":[{\"path\":\"/app/echo.py\",\"content\":\"$ECHO_PY\"}]}}" >/dev/null || return 1
	printf '%s %s %s %s\n' "$web" "$nap" "$tick" "$echo_" >"$WORK/ids"
	apply "runtime demo" | json 'str(len(d["deployments"])) + " deployment(s) queued"'
}
ids() { read -r WEB NAP TICK ECHO <"$WORK/ids"; ENV=$(cat "$WORK/env"); }

do_deployed() {
	ids
	for r in "$WEB" "$NAP" "$TICK" "$ECHO"; do wait_state "$r" active || return 1; done
	echo "web, nap, tick and echo active"
}
do_files() {
	ids
	api GET "/v1/resources/$WEB/files" | json '", ".join(f["path"] + " (" + str(f["sizeBytes"]) + " B)" for f in d)'
	out=$(https_get web-rt$RUN.kild.localhost) || return 1
	case $out in "replica "*) echo "nginx serves the mounted config: $out" ;; *) echo "unexpected body: $out"; return 1 ;; esac
}
do_lb() {
	ids
	api GET "/v1/resources/$WEB/replicas" | json '"replicas: " + str(len(d["replicas"]))'
	i=0
	: >"$WORK/hits"
	while [ $i -lt 60 ]; do https_get web-rt$RUN.kild.localhost >>"$WORK/hits" || return 1; i=$((i + 1)); done
	n=$(sort -u "$WORK/hits" | wc -l)
	sort "$WORK/hits" | uniq -c | sed 's/^ */  /'
	[ "$n" = 3 ] || { echo "60 requests reached $n replicas (want 3)"; return 1; }
	echo "60 requests spread over 3 replicas"
}
do_tcp() {
	ids
	p=$(pubport "$ECHO" tcp)
	[ -n "$p" ] || { echo "no public TCP port"; return 1; }
	python3 - "$p" <<'EOF'
import socket, sys, time
p = int(sys.argv[1])
for i in range(30):
    try:
        s = socket.create_connection(("127.0.0.1", p), timeout=3); s.sendall(b"ping"); r = s.recv(64); s.close()
        if r == b"ping": print("tcp 127.0.0.1:%d echoed %r" % (p, r)); sys.exit(0)
    except OSError as e: err = e
    time.sleep(1)
print("tcp %d: %s" % (p, err)); sys.exit(1)
EOF
}
do_udp() {
	ids
	p=$(pubport "$ECHO" udp)
	[ -n "$p" ] || { echo "no public UDP port"; return 1; }
	python3 - "$p" <<'EOF'
import socket, sys
p = int(sys.argv[1])
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM); s.settimeout(2)
for i in range(15):
    try:
        s.sendto(b"ping", ("127.0.0.1", p)); r, _ = s.recvfrom(64)
        print("udp 127.0.0.1:%d answered %r" % (p, r)); sys.exit(0)
    except OSError as e: err = e
print("udp %d: %s" % (p, err)); sys.exit(1)
EOF
}
do_cron() {
	ids
	run=$(api POST "/v1/resources/$TICK/cron/run" | json 'd["id"]') || return 1
	end=$(($(date +%s) + TIMEOUT))
	while [ "$(date +%s)" -lt "$end" ]; do
		st=$(api GET "/v1/resources/$TICK/cron" | json "next((r['status'] + '|' + str(r.get('exitCode')) + '|' + ' / '.join(r.get('output') or []) for r in d['runs'] if r['id']=='$run'), '')")
		case ${st%%|*} in
		succeeded) echo "run $run: $st"; return 0 ;;
		failed | timed_out | skipped | missed) echo "run $run: $st"; return 1 ;;
		esac
		sleep 2
	done
	echo "run $run still ${st:-unknown}"
	return 1
}
do_sleep() {
	ids
	wait_state "$NAP" sleeping || return 1
}
do_wake() {
	ids
	t0=$(date +%s)
	out=$(https_get nap-rt$RUN.kild.localhost $((WAKE + 10))) || return 1
	wake=$(sed -n 's/^[Xx]-[Kk]ild-[Ww]ake: *//p' "$WORK/headers" | tr -d '\r')
	case $out in *nginx* | *html*) ;; *) echo "unexpected body: $(printf '%s' "$out" | head -c 200)"; return 1 ;; esac
	wait_state "$NAP" active >/dev/null || return 1
	echo "the first request was held and answered after $(($(date +%s) - t0))s (X-Kild-Wake: ${wake:-none}); nap is active again"
}
do_predeploy() {
	ids
	stage "{\"op\":\"update\",\"resourceId\":\"$WEB\",\"patch\":{\"config\":{\"preDeployCommand\":\"echo migrating; exit 3\"}}}" >/dev/null || return 1
	dep=$(apply "failing pre-deploy" | json "next(x['id'] for x in d['deployments'] if x['resourceId']=='$WEB')") || return 1
	st=$(wait_state "$WEB" failed "$dep") || { echo "$st"; return 1; }
	case $st in *"exited with code 3"*) ;; *) echo "failed without the pre-deploy reason: $st"; return 1 ;; esac
	out=$(https_get web-rt$RUN.kild.localhost) || return 1
	echo "deploy stopped (${st#failed|}); old deployment still serves: $out"
}

say "== P2 runtime demo · port $PORT · prefix $NAME =="
step "sign in, port pool, new project" do_login
step "stage web/nap/tick/echo + files" do_stage
step "all deployed" do_deployed
step "file mount (nginx config)" do_files
step "3 replicas behind the LB" do_lb
step "public TCP port" do_tcp
step "public UDP port" do_udp
step "cron run now" do_cron
step "sleeps after idle" do_sleep
step "wakes on a request" do_wake
step "failing pre-deploy stops deploy" do_predeploy

[ "$golden" = 1 ] && say "(the P1 golden path above failed)"
[ "$failed" = 0 ] && [ "$golden" = 0 ] && { say "PASS: golden path and runtime demo"; exit 0; }
[ "$failed" = 0 ] && { say "PASS: runtime demo"; exit 1; }
say "FAIL: runtime demo (RT_KEEP=1 keeps the install: journalctl -u $NAME)"
exit 1
