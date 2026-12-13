#!/bin/sh
# shellcheck disable=SC2317 # the do_* step functions run through step()
# P2 access demo on the Linux test host (OXU-642): a web-terminal session
# (kild shell over the terminal socket), a file edit in a volume through the
# file API, ssh with a -L port forward into a running service, and scp/sftp
# into it, all against real containers (containerd) via the SSH gateway.
#
# It first runs the P1 golden path (scripts/e2e-golden.sh) under its own name
# and ports and keeps that install, then demos against it, then removes
# everything. Run as root, from Windows:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/linux/kild-access ./cmd/kild
#   MSYS_NO_PATHCONV=1 wsl -d Ubuntu -u root -- sh /mnt/c/<repo>/scripts/e2e-access.sh </dev/null
#
# Settings (env): AC_PORT (19700; components +1…+4, SSH gateway +22, local forward +30),
# AC_NAME (kild-access-e2e), AC_NET_PREFIX (kild-acc-), AC_TIMEOUT (seconds per wait, 240),
# AC_KEEP=1 to leave the install for a look.
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
PORT=${AC_PORT:-19700}
NAME=${AC_NAME:-kild-access-e2e}
NETP=${AC_NET_PREFIX:-kild-acc-}
TIMEOUT=${AC_TIMEOUT:-240}
SSHP=$((PORT + 22))
FWD=$((PORT + 30))
BASE=http://127.0.0.1:$PORT
BIN=${AC_BINARY:-$(dirname -- "$here")/bin/linux/kild-access}
WORK=$(mktemp -d "${TMPDIR:-/var/tmp}/$NAME.XXXXXX") || exit 1
JAR=$WORK/cookies
failed=0
blocked=0

say() { printf '%s\n' "$*"; }
step() {
	name=$1
	shift
	if [ "$blocked" = 1 ]; then
		printf '  BLOCKED %-30s\n' "$name"
		return 1
	fi
	t0=$(date +%s)
	if out=$("$@" 2>&1); then
		printf '  PASS    %-30s %3ss  %s\n' "$name" "$(($(date +%s) - t0))" "$(printf '%s' "$out" | tail -n 1)"
		return 0
	fi
	printf '  FAIL    %-30s %3ss\n' "$name" "$(($(date +%s) - t0))"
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
apiv() { curl -sS -b "$JAR" -c "$JAR" -X "$1" -H 'Content-Type: application/json' -d "$3" "$BASE$2"; }

golden_env() { E2E_BINARY=$BIN E2E_NAME=$NAME E2E_PORT=$PORT E2E_NET_PREFIX=$NETP E2E_DOMAIN=golden-acc.kild.localhost "$@"; }

cleanup() {
	[ -f "$WORK/fwd.pid" ] && kill "$(cat "$WORK/fwd.pid")" 2>/dev/null
	if [ "${AC_KEEP:-0}" = 1 ]; then
		say "kept: AC_KEEP=0 sh $0 cleanup"
	else
		golden_env sh "$here/e2e-golden.sh" cleanup | sed 's/^/  /'
		for m in $(grep "/var/lib/$NAME" /proc/mounts | awk '{print $2}' | sort -r); do umount "$m"; done
		case /var/lib/$NAME in /var/lib/kild-access-*) rm -rf "/var/lib/$NAME" ;; esac
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

[ "$(id -u)" = 0 ] || { say "Needs root: wsl -d Ubuntu -u root -- sh $0"; exit 2; }
[ "${1:-}" = cleanup ] && { AC_KEEP=0; exit 0; }
for t in ssh scp sftp ssh-keygen curl python3; do
	command -v $t >/dev/null || { say "missing $t: apt-get install -y openssh-client curl python3"; exit 2; }
done

say "== P1 golden path (kept for the access demo) =="
if [ "${AC_REUSE:-0}" = 1 ]; then
	say "  reusing the kept install (AC_REUSE=1)"
elif ! (export E2E_KEEP=1; golden_env sh "$here/e2e-golden.sh" </dev/null); then
	say "golden path failed; the access demo needs its install"
	exit 1
fi

wait_state() { # resource-id want-state
	end=$(($(date +%s) + TIMEOUT))
	while [ "$(date +%s)" -lt "$end" ]; do
		st=$(api GET "/v1/environments/$ENV/deployments" | json "next((x['state'] + '|' + (x.get('message') or '') for x in d['items'] if x['resourceId']=='$1'), '')")
		case ${st%%|*} in
		"$2") echo "$st"; return 0 ;;
		failed | crashed | aborted) echo "$st"; return 1 ;;
		esac
		sleep 2
	done
	echo "still ${st:-nothing} after ${TIMEOUT}s"
	return 1
}
stage() { # body → the resource id a create made
	api POST "/v1/environments/$ENV/changeset/changes" "$1" >"$WORK/cs.json" || { apiv POST "/v1/environments/$ENV/changeset/changes" "$1"; return 1; }
	touch "$WORK/seen"
	id=$(json "next((c['resourceId'] for c in d['changes'] if c['op']=='create' and c['resourceId'] not in open('$WORK/seen').read().split()), '')" <"$WORK/cs.json")
	[ -n "$id" ] && echo "$id" >>"$WORK/seen"
	echo "$id"
}
ids() { read -r BOX VOL <"$WORK/ids"; ENV=$(cat "$WORK/env"); }
sshc() { # user, then ssh arguments
	u=$1
	shift
	ssh -i "$WORK/key" -o UserKnownHostsFile="$WORK/known_hosts" -o StrictHostKeyChecking=yes -o BatchMode=yes -o ConnectTimeout=10 -p "$SSHP" "$u@127.0.0.1" "$@"
}

do_login() {
	api POST /v1/session '{"email":"e2e@example.com","password":"correct horse battery staple"}' | json 'd["user"]["email"]' || return 1
	api PUT /v1/config/instance/sshgw.listen "{\"value\":\"127.0.0.1:$SSHP\"}" >/dev/null || { apiv PUT /v1/config/instance/sshgw.listen "{\"value\":\"127.0.0.1:$SSHP\"}"; return 1; }
	systemctl restart "$NAME" || return 1 # our own unit: the gateway reads its listen address at start
	end=$(($(date +%s) + 60))
	until curl -fsS "$BASE/v1/health" >/dev/null 2>&1 || [ "$(date +%s)" -gt "$end" ]; do sleep 1; done
	api POST /v1/session '{"email":"e2e@example.com","password":"correct horse battery staple"}' >/dev/null || return 1
	api GET /v1/ssh | json '"gateway listening=" + str(d["listening"]) + " port=" + str(d["port"]) + " " + d["fingerprint"] + (" " + d.get("error", "") if not d["listening"] else "")' | tee "$WORK/gw"
	grep -q "listening=True" "$WORK/gw"
}

do_stage() {
	api POST /v1/projects "{\"name\":\"access-$(date +%s)\"}" | json 'd["environment"]["id"]' >"$WORK/env" || return 1
	ENV=$(cat "$WORK/env")
	vol=$(stage '{"op":"create","input":{"name":"data","kind":"volume","position":{"x":0,"y":300},"config":{"sizeBytes":268435456}}}') || return 1
	box=$(stage '{"op":"create","input":{"name":"box","kind":"service","source":{"image":"python:3-alpine"},"position":{"x":0,"y":0},"config":{"startCommand":"python3 -m http.server 8080 --directory /data"}}}') || return 1
	stage "{\"op\":\"update\",\"resourceId\":\"$box\",\"patch\":{\"volumes\":[{\"volume\":\"$vol\",\"mountPath\":\"/data\"}]}}" >/dev/null || return 1
	printf '%s %s\n' "$box" "$vol" >"$WORK/ids"
	api POST "/v1/environments/$ENV/changeset/apply" '{"message":"access demo","deploy":true}' | json 'str(len(d["deployments"])) + " deployment(s) queued"'
}
do_deployed() {
	ids
	wait_state "$BOX" active || { api GET "/v1/resources/$BOX/logs?limit=40" | json '"\\n".join(str(l.get("text")) for l in d)'; return 1; }
	api GET "/v1/resources/$BOX/replicas" | json '"replicas=%d shell=%s files=%s portForward=%s" % (len(d["replicas"]), d["shell"], d["files"], d["portForward"])'
}

do_shell() { # kild shell over the terminal socket, stdin piped (no TTY): runs two commands and exits 0
	ids
	tok=$(cat "$WORK/token")
	cp "$BIN" "$WORK/kild" && chmod 755 "$WORK/kild" # running it off /mnt/c (9p) can die with SIGBUS
	printf 'echo kild-access-$((6*7))\nhostname\nexit\n' | KILD_URL=$BASE KILD_TOKEN=$tok timeout 60 "$WORK/kild" shell "$BOX" >"$WORK/shell.out" 2>&1
	rc=$?
	grep -q "kild-access-42" "$WORK/shell.out" || { cat "$WORK/shell.out"; journalctl -u "$NAME" --since "-2min" --no-pager 2>/dev/null | grep -i "terminal\|shell\|exec" | tail -8; echo "exit $rc"; return 1; }
	echo "kild shell ran 'echo kild-access-\$((6*7))' → kild-access-42, exit $rc"
	[ "$rc" = 0 ]
}

do_volume_edit() { # write a file into the volume through the API, edit it with the stale-check, read it from inside the service
	ids
	SSHUSER=$(cat "$WORK/user")
	printf 'hello from the file browser\n' | curl -fsS -b "$JAR" -X PUT --data-binary @- "$BASE/v1/resources/$VOL/fs/upload?path=/notes/hello.txt" >/dev/null 2>&1 ||
		curl -fsS -b "$JAR" -X POST -H 'Content-Type: application/json' -d '{"path":"/notes","parents":true}' "$BASE/v1/resources/$VOL/fs/mkdir" >/dev/null
	printf 'hello from the file browser\n' | curl -fsS -b "$JAR" -X PUT --data-binary @- "$BASE/v1/resources/$VOL/fs/upload?path=/notes/hello.txt&overwrite=true" >/dev/null || return 1
	mod=$(curl -fsS -b "$JAR" -D - -o /dev/null "$BASE/v1/resources/$VOL/fs/download?path=/notes/hello.txt" | tr -d '\r' | awk -F': ' 'tolower($1)=="x-file-modified-ms"{print $2}')
	code=$(printf 'stale\n' | curl -sS -o /dev/null -w '%{http_code}' -b "$JAR" -X PUT --data-binary @- "$BASE/v1/resources/$VOL/fs/upload?path=/notes/hello.txt&expectModifiedMs=$((mod - 5000))")
	[ "$code" = 412 ] || { echo "stale save answered $code, want 412"; return 1; }
	printf 'edited in the volume\n' | curl -fsS -b "$JAR" -X PUT --data-binary @- "$BASE/v1/resources/$VOL/fs/upload?path=/notes/hello.txt&expectModifiedMs=$mod" >/dev/null || return 1
	inside=$(sshc "$SSHUSER" cat /data/notes/hello.txt) || return 1
	[ "$inside" = "edited in the volume" ] || { echo "inside the service: $inside"; return 1; }
	echo "volume file edited (stale save refused with 412); the service reads: $inside"
}

do_keys() {
	ids
	api POST /v1/me/tokens "{\"type\":\"pat\",\"name\":\"kild-access-e2e\",\"expiresAt\":\"$(date -u -d '+1 hour' +%Y-%m-%dT%H:%M:%SZ)\"}" | json 'd["secret"]' >"$WORK/token" || return 1
	ssh-keygen -q -t ed25519 -N '' -C kild-access-e2e -f "$WORK/key" || return 1
	python3 -c "import json,sys; print(json.dumps({'keys': open(sys.argv[1]).read()}))" "$WORK/key.pub" >"$WORK/keys.json"
	curl -fsS -b "$JAR" -X PUT -H 'Content-Type: application/json' --data @"$WORK/keys.json" "$BASE/v1/me/ssh-keys" | json 'd[0]["fingerprint"]' || return 1
	api GET "/v1/ssh?resourceId=$BOX" >"$WORK/ssh.json" || return 1
	json 'd["knownHosts"]' <"$WORK/ssh.json" >"$WORK/known_hosts"
	json 'd["user"]' <"$WORK/ssh.json" >"$WORK/user"
	echo "ssh user $(cat "$WORK/user"), command: $(json 'd["command"]' <"$WORK/ssh.json")"
}

do_ssh_exec() {
	SSHUSER=$(cat "$WORK/user")
	out=$(sshc "$SSHUSER" 'echo ssh-ok; cat /etc/os-release | head -n 1') || return 1
	case $out in ssh-ok*) echo "$out" | tr '\n' ' ' ;; *) echo "$out"; return 1 ;; esac
	# A Kild token works as the password too (no key).
	tok=$(cat "$WORK/token")
	printf '#!/bin/sh\necho %s\n' "$tok" >"$WORK/askpass" && chmod 700 "$WORK/askpass"
	out=$(SSH_ASKPASS=$WORK/askpass SSH_ASKPASS_REQUIRE=force DISPLAY=: setsid ssh -o PubkeyAuthentication=no -o UserKnownHostsFile="$WORK/known_hosts" \
		-o StrictHostKeyChecking=yes -o ConnectTimeout=10 -p "$SSHP" "$SSHUSER@127.0.0.1" echo token-ok </dev/null) || return 1
	echo "; password=token: $out"
}

do_forward() { # ssh -L into the service's own web server (localhost:8080 inside it)
	SSHUSER=$(cat "$WORK/user")
	sshc "$SSHUSER" -N -L "127.0.0.1:$FWD:localhost:8080" &
	echo $! >"$WORK/fwd.pid"
	end=$(($(date +%s) + 20))
	while [ "$(date +%s)" -lt "$end" ]; do
		if body=$(curl -fsS --max-time 3 "http://127.0.0.1:$FWD/" 2>/dev/null); then
			kill "$(cat "$WORK/fwd.pid")" 2>/dev/null
			rm -f "$WORK/fwd.pid"
			echo "$body" | grep -q "notes/" || { echo "unexpected: $body"; return 1; }
			echo "curl 127.0.0.1:$FWD through ssh -L reached box's web server (it lists the volume's notes/)"
			return 0
		fi
		sleep 1
	done
	echo "no answer on 127.0.0.1:$FWD"
	return 1
}

do_scp() { # scp (SFTP protocol) a file in, list it with sftp, read it back over ssh
	SSHUSER=$(cat "$WORK/user")
	head -c 300000 /dev/urandom >"$WORK/blob"
	scp -q -i "$WORK/key" -o UserKnownHostsFile="$WORK/known_hosts" -o BatchMode=yes -P "$SSHP" "$WORK/blob" "$SSHUSER@127.0.0.1:/tmp/blob" || return 1
	scp -q -i "$WORK/key" -o UserKnownHostsFile="$WORK/known_hosts" -o BatchMode=yes -P "$SSHP" "$SSHUSER@127.0.0.1:/tmp/blob" "$WORK/blob.back" || return 1
	cmp -s "$WORK/blob" "$WORK/blob.back" || { echo "round trip differs"; return 1; }
	printf 'ls -l /tmp/blob\n' | sftp -q -i "$WORK/key" -o UserKnownHostsFile="$WORK/known_hosts" -o BatchMode=yes -P "$SSHP" "$SSHUSER@127.0.0.1" >"$WORK/sftp.out" 2>&1 || { cat "$WORK/sftp.out"; return 1; }
	sum=$(sshc "$SSHUSER" md5sum /tmp/blob | cut -d' ' -f1)
	[ "$sum" = "$(md5sum "$WORK/blob" | cut -d' ' -f1)" ] || { echo "md5 inside $sum differs"; return 1; }
	echo "scp in and out of box (300000 B, md5 $sum), sftp ls ok"
}

do_audit() {
	api GET "/v1/audit?limit=200" 2>/dev/null | json '", ".join(sorted({e["action"] for e in (d.get("items") or d) if e["action"].startswith(("ssh.", "files.", "shell."))}))' || echo "(audit API not reachable)"
}

say "== access demo =="
step "login, gateway on :$SSHP" do_login
step "stage box + volume, deploy" do_stage
step "box running" do_deployed
step "register ssh key" do_keys
step "ssh exec (key, token)" do_ssh_exec
step "volume file edit" do_volume_edit
step "ssh -L port forward" do_forward
step "scp / sftp into box" do_scp
blocked=0 # the shell step runs whatever happened above
step "kild shell session" do_shell
step "audit trail" do_audit

say "== cleanup =="
cleanup
trap - EXIT
left=$( {
	systemctl list-unit-files --no-legend "$NAME*" 2>/dev/null | awk '{print "unit " $1}'
	[ -e "/var/lib/$NAME" ] && echo "dir /var/lib/$NAME"
	ip -o link show 2>/dev/null | awk -F': ' '{print $2}' | grep "^$NETP" | sed 's/^/link /'
	ctr namespaces ls -q 2>/dev/null | grep -x "$NAME" | sed 's/^/containerd namespace /'
	ss -ltn 2>/dev/null | grep -E ":($SSHP|$FWD) " | sed 's/^/port /'
} )
[ -n "$left" ] && { say "leftovers:"; say "$left"; failed=1; }
[ "$failed" = 0 ] && say "access demo: all passed" || say "access demo: FAILED"
exit "$failed"
