#!/bin/sh
# shellcheck disable=SC2317 # the do_* step functions run through step(); shellcheck cannot see the calls
# Golden path, end to end, on a Linux test host (OXU-639 exit):
#   fresh host → install.sh → setup (owner, recovery key) → doctor → new project
#   → paste a GitHub URL → build → deploy → reachable over HTTPS (*.localhost,
#   Caddy's internal CA), all inside the 5-minute budget.
#
# Runs against a throwaway prefix and unit name so it never touches a real
# install (docs/21 "Linux test host"). Run as root, from Windows:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild ./cmd/kild
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/scripts/e2e-golden.sh </dev/null
# Remove a kept run and anything left with the test prefix: … e2e-golden.sh cleanup
#
# Each step prints PASS, FAIL or BLOCKED (an earlier step failed) with its time.
# Exit 0 only when every step passed within the budget.
#
# Settings (env):
#   E2E_BINARY          kild binary to install (default <repo>/bin/linux/kild)
#   E2E_REPO            GitHub repository to deploy (default github.com/docker/welcome-to-docker)
#   E2E_PORT            server port (default 18800; the components take +1…+4)
#   E2E_NAME            unit name and prefix (default kild-golden-e2e)
#   E2E_NET_PREFIX      the agent's bridge/netns/nft prefix (default kild-gld-; 10 characters at most)
#   E2E_DOMAIN          the service's generated domain (default web-e2e.kild.localhost)
#   E2E_BUDGET          seconds for the whole path (default 300)
#   E2E_DEPLOY_TIMEOUT  seconds to wait for the deployment (default 300)
#   E2E_AGENT=0         skip the agent unit (containers, network and volumes then can't run). On by
#                       default: its socket, token, state dir, cgroup, containerd namespace and bridge
#                       prefix all carry the test prefix (agent.yaml under the prefix, install.sh --name)
#   E2E_KEEP=1          leave the install in place afterwards (uninstall with
#                       sh scripts/install.sh --uninstall --purge --yes --name … --prefix …)
#   E2E_ISOLATE=0       keep the components' default names and ports (by default they get the test
#                       prefix and ports E2E_PORT+1…+4, so a shared host keeps its 80/443, bridges, cgroups)
#   E2E_CA_FILE         CA to trust for the service URL (default: Caddy's local root
#                       under the data dir if found, else curl -k with a note)
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(dirname -- "$here")
BIN=${E2E_BINARY:-$repo_root/bin/linux/kild}
REPO=${E2E_REPO:-github.com/docker/welcome-to-docker}
PORT=${E2E_PORT:-18800}
NAME=${E2E_NAME:-kild-golden-e2e}
NETP=${E2E_NET_PREFIX:-kild-gld-}
DOMAIN=${E2E_DOMAIN:-web-e2e.kild.localhost} # what the dashboard's "Generate domain" gives (ui.forms.domains.base)
BUDGET=${E2E_BUDGET:-300}
DEPLOY_TIMEOUT=${E2E_DEPLOY_TIMEOUT:-300}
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
	if [ "${E2E_KEEP:-0}" = 1 ]; then
		say "kept: sh $here/install.sh --uninstall --purge --yes --name $NAME --prefix $PREFIX"
	else
		sh "$here/install.sh" --uninstall --purge --yes --name "$NAME" --prefix "$PREFIX" >"$WORK/uninstall.log" 2>&1 ||
			say "cleanup failed: see $WORK/uninstall.log"
		# The service user carries the test prefix; the uninstaller keeps users on purpose.
		if getent passwd "$NAME" >/dev/null; then userdel "$NAME" 2>/dev/null; fi
		workloads_cleanup
		case $PREFIX in /var/lib/kild-golden-*) rm -rf "$PREFIX" ;; esac # our throwaway prefix root
		rm -rf "/run/$NAME" 2>/dev/null
		left=$(leftovers)
		if [ -n "$left" ]; then say "cleanup left behind:"; printf '%s\n' "$left" | sed 's/^/  /'; else say "cleanup: host clean (no $NAME/$NETP leftovers)"; fi
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if [ "$(id -u)" != 0 ]; then
	say "e2e-golden.sh needs root (it installs systemd units). Run: wsl -d Ubuntu -u root -- sh $0"
	exit 2
fi
if [ "${1:-}" = cleanup ]; then # remove a kept run (E2E_KEEP=1) and everything with our prefix
	E2E_KEEP=0
	exit 0 # the EXIT trap runs cleanup
fi
if [ ! -x "$BIN" ]; then
	say "No kild binary at $BIN. Build it: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild ./cmd/kild"
	exit 2
fi

do_install() {
	agent=--no-agent
	if [ "${E2E_AGENT:-1}" = 1 ]; then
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
	api POST /v1/setup "{\"token\":\"$token\",\"name\":\"E2E Owner\",\"email\":\"e2e@example.com\",\"password\":\"correct horse battery staple\"}" | json 'd["user"]["email"]'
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
	api POST /v1/projects '{"name":"e2e"}' >"$WORK/project.json" || return 1
	ENV_ID=$(json 'd["environment"]["id"]' <"$WORK/project.json")
	echo "$ENV_ID" >"$WORK/env"
	echo "environment $ENV_ID"
}
do_stage() {
	env=$(cat "$WORK/env")
	api POST "/v1/environments/$env/changeset/changes" \
		"{\"op\":\"create\",\"input\":{\"name\":\"web\",\"kind\":\"service\",\"source\":{\"repo\":\"$REPO\"},\"position\":{\"x\":0,\"y\":0},\"config\":{\"domains\":[{\"kind\":\"generated\",\"host\":\"$DOMAIN\"}]}}}" >"$WORK/cs.json" || return 1
	json '[c["resourceId"] for c in d["changes"] if c["op"]=="create"][0]' <"$WORK/cs.json" >"$WORK/res"
	echo "service $(cat "$WORK/res") from $REPO at $DOMAIN"
}
do_apply() {
	env=$(cat "$WORK/env")
	api POST "/v1/environments/$env/changeset/apply" '{"message":"e2e","deploy":true}' | json 'str(len(d["deployments"])) + " deployment(s) queued"'
}
do_deploy() {
	res=$(cat "$WORK/res")
	deadline=$(( $(date +%s) + DEPLOY_TIMEOUT ))
	last=
	while [ "$(date +%s)" -lt "$deadline" ]; do
		state=$(api GET "/v1/environments/$(cat "$WORK/env")/deployments" | json "[x['state'] for x in d['items'] if x['resourceId']=='$res'][0]" 2>/dev/null)
		[ "$state" != "$last" ] && printf 'state %s at %ss\n' "$state" "$(elapsed)" && last=$state
		case $state in
		active) return 0 ;;
		failed | crashed | aborted)
			api GET "/v1/environments/$(cat "$WORK/env")/deployments" | json "[x.get('message') for x in d['items'] if x['resourceId']=='$res'][0]"
			api GET "/v1/resources/$res/logs?limit=30" 2>/dev/null | json '"\n".join(x.get("text", "") for x in (d.get("items", d) if isinstance(d, dict) else d))'
			return 1
			;;
		esac
		sleep 3
	done
	echo "still $last after ${DEPLOY_TIMEOUT}s (E2E_DEPLOY_TIMEOUT)"
	return 1
}
do_https() {
	env=$(cat "$WORK/env")
	res=$(cat "$WORK/res")
	url=$(api GET "/v1/environments/$env/view" | json "next(('https://' + m['host'] for r in d['resources'] if r['id']=='$res' for m in (r.get('config') or {}).get('domains', []) if m.get('kind') != 'tcp' and m.get('host')), '')")
	case $url in
	https://*) ;;
	'') echo "the service has no domain (config.domains)"; return 1 ;;
	*) echo "URL is not HTTPS: $url"; return 1 ;;
	esac
	ca=${E2E_CA_FILE:-$(find "$PREFIX" -path '*pki/authorities/local/root.crt' 2>/dev/null | head -n 1)}
	host=$(printf '%s' "$url" | sed 's#https://##; s#[/:].*##')
	port=$(printf '%s' "$url" | sed -n 's#^https://[^/:]*:\([0-9]*\).*#\1#p')
	if [ -z "$port" ]; then
		port=443
		if [ "${E2E_ISOLATE:-1}" = 1 ]; then port=$((PORT + 2)); url="https://$host:$port${url#https://"$host"}"; fi
	fi
	if [ -n "$ca" ]; then
		code=$(curl -sS -o /dev/null -w '%{http_code}' --cacert "$ca" --resolve "$host:$port:127.0.0.1" "$url") || return 1
	else
		code=$(curl -ksS -o /dev/null -w '%{http_code}' --resolve "$host:$port:127.0.0.1" "$url") || return 1
		ca="(no local CA found: certificate not verified)"
	fi
	case $code in 200) echo "$url → $code, CA $ca" ;; *) echo "$url → HTTP $code (want 200)"; return 1 ;; esac
}
do_observe() { # the dashboard's live data: runtime log lines and a metrics sample with real memory
	env=$(cat "$WORK/env")
	res=$(cat "$WORK/res")
	# Only real readings count: no simulated metrics for workloads that report none.
	api PUT /v1/config/instance/telemetry.fake.enabled '{"value":false}' >/dev/null || return 1
	deadline=$(( $(date +%s) + ${E2E_OBSERVE_TIMEOUT:-60} ))
	logs=0
	mem=0
	while [ "$(date +%s)" -lt "$deadline" ]; do
		[ "$logs" = 0 ] && logs=$(api GET "/v1/resources/$res/logs?limit=200" | json 'len([x for x in d if x.get("stream") in ("stdout", "stderr")])')
		if [ "$mem" = 0 ]; then
			curl -sS -N -b "$JAR" --max-time 6 -H 'Accept: text/event-stream' "$BASE/v1/live/stream?topic=env.$env.metrics" >"$WORK/metrics.sse" 2>/dev/null
			mem=$(sed -n 's/^data: //p' "$WORK/metrics.sse" | python3 -c "
import json, sys
best = 0
for line in sys.stdin:
    try: ev = json.loads(line)
    except ValueError: continue
    def walk(o):
        global best
        if isinstance(o, dict):
            if o.get('resourceId') == '$res': best = max(best, int(o.get('memoryBytes') or 0))
            for v in o.values(): walk(v)
        elif isinstance(o, list):
            for v in o: walk(v)
    walk(ev)
print(best)")
		fi
		if [ "${logs:-0}" -gt 0 ] && [ "${mem:-0}" -gt 0 ]; then
			echo "$logs runtime log lines, live memory $((mem / 1048576)) MiB"
			return 0
		fi
		sleep 3
	done
	echo "runtime log lines: ${logs:-0}, live memory bytes: ${mem:-0} after ${E2E_OBSERVE_TIMEOUT:-60}s (E2E_OBSERVE_TIMEOUT)"
	api GET "/v1/resources/$res/logs?limit=10" | json '"\n".join(x.get("stream", "") + " " + x.get("text", "") for x in d)'
	return 1
}

say "Kild golden path e2e · prefix $PREFIX · port $PORT · repo $REPO"
step "install (install.sh)" do_install
step "server healthy" do_health
step "setup: owner account" do_setup
step "setup: recovery key saved" do_recovery
step "doctor (host, components)" do_doctor
step "components (wizard apply)" do_components
if [ "${E2E_ISOLATE:-1}" = 1 ]; then step "isolate components (test)" do_isolate; fi
step "new project" do_project
step "paste GitHub URL" do_stage
step "apply and deploy" do_apply
step "build and deploy live" do_deploy
step "HTTPS reachable" do_https
step "logs and metrics live" do_observe

total=$(elapsed)
if [ "$failed" = 0 ] && [ "$total" -le "$BUDGET" ]; then
	say "PASS: golden path in ${total}s (budget ${BUDGET}s)"
	exit 0
fi
if [ "$failed" = 0 ]; then
	say "FAIL: every step passed but took ${total}s (budget ${BUDGET}s)"
else
	say "FAIL after ${total}s (E2E_KEEP=1 keeps the install for a look: journalctl -u $NAME)"
fi
exit 1
