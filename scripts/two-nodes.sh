#!/bin/sh
# shellcheck shell=sh disable=SC2329
# (SC2329: the functions given to wait_until are called by name)
#
# One Kild on two machines, for real: a server and a node, each a container that boots systemd and runs its
# own containerd (the way kind makes Kubernetes nodes, see test/twonodes/Dockerfile). install.sh sets up both,
# then a gVisor sandbox on the node lives through a crashed server and a link where packets just vanish.
# CI (job two-nodes) and a developer run the same, on Linux with Docker:
#
#   just two-nodes            everything
#   just two-nodes --mesh     and the network between the two (D353): WireGuard, the router's way to a sandbox on
#                             the node, an image from the server's own registry, and that all of it goes again
#   just two-nodes --placement  services on both (D356), instead of the sandbox: a service with a replica on each, a
#                             volume that moves with its data, the node's own router while the server is stopped, and
#                             the node powered off under load, which may cost only the requests it was answering
#   just two-nodes --http     the node reaches the server only through a reverse proxy on 443 (D425 to D429), which does
#                             what Cloudflare Tunnel does: joining over HTTP, services that call each other, an image
#                             from the server's registry and the proxy restarted in the middle; then over TCP and back,
#                             and how long a big image takes each way
#   just two-nodes --builds   the node builds images, from a repository too, and the server runs them (D412 to D414); then
#                             the other way round, a cut connection, a killed server and a node without power in the middle
#                             of a build, of which nothing may stay on the node, nor a secret; with --http over the proxy
#   just two-nodes --ports    public ports through the node (D436 to D438): a service on the server, whose firewall drops
#                             its TCP and its UDP port. Kild finds that out and finds the node, both open there, and
#                             visitors get through: hundreds at once over UDP, with datagrams too big for the network
#                             between the two, while Kild is stopped, and after the service moved. One of them wakes
#                             the sleeping service, one over UDP wakes it when it is paused (D466), and with UDP shut
#                             between the two all goes on over TCP
#   just two-nodes --run=CMD  no node: only the server, for the test CMD, which gets KILD_URL, KILD_TOKEN and in
#                             KILD_MACHINE the name of its container (just test-workflows)
#   just two-nodes --keep     leave the machines running afterwards, to look around
#   just two-nodes --clean    only remove what an earlier run left
#
# It touches nothing but its own containers and network, found by their label, and removes them on exit and
# at the start of the next run. The image kild-two-nodes stays, so the next run starts sooner.
#
#   KILD_TWO_NODES_BINARY       a Linux kild binary to test instead of building one
#   KILD_TWO_NODES_TIME_FACTOR  give every step this many times longer (default 1; for a slow machine)
#   KILD_TWO_NODES_IMAGE        the sandbox's image (default docker.io/library/alpine:3.20)
#   KILD_TWO_NODES_WEB_IMAGE    the services' image for --placement, --http and --builds, and the proxy's (default
#                               docker.io/library/nginx:1.27-alpine)
#   KILD_TWO_NODES_BIG_MIB      how big the image is that --http times (default 300)
#   KILD_TWO_NODES_REPO         a public repository for --builds, with an index.html on its branch main (default
#                               github.com/mdn/beginner-html-site-styled)
#   KILD_TWO_NODES_LOG_LINES    how many lines of each log to show after a failure (default 200)
#
# Exit status: 0 all steps passed, 1 one failed, 2 it could not start.
# shortcut: one run at a time per Docker, as the next one removes this one's machines; put the process id in
# the label and the names when two have to run together.
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
BINARY=${KILD_TWO_NODES_BINARY:-}
FACTOR=${KILD_TWO_NODES_TIME_FACTOR:-1}
BOX_IMAGE=${KILD_TWO_NODES_IMAGE:-docker.io/library/alpine:3.20}
WEB_IMAGE=${KILD_TWO_NODES_WEB_IMAGE:-docker.io/library/nginx:1.27-alpine}
BIG_MIB=${KILD_TWO_NODES_BIG_MIB:-300}
REPO=${KILD_TWO_NODES_REPO:-github.com/mdn/beginner-html-site-styled}
LOG_LINES=${KILD_TWO_NODES_LOG_LINES:-200}
HEARTBEAT=30 # seconds; what cluster.heartbeat.timeout is set to, and its default
NAME=kild-two-nodes
LABEL=com.lu2000luk.kild.two-nodes
A=$NAME-a # the server, known to the node as kild-a
B=$NAME-b # the node
P=$NAME-p # the proxy between them, for --http
WEB_NAME=kild.test # and the name the server has there

die() {
	printf 'two-nodes: %s\n' "$@" >&2
	exit 2
}

keep=0 clean=0 mesh=0 placement=0 http=0 builds=0 ports=0 run=
for arg in "$@"; do
	case $arg in
	--mesh) mesh=1 ;;
	--placement) placement=1 ;;
	--http) http=1 ;;
	--builds) builds=1 ;;
	--ports) ports=1 ;;
	--run=*) run=${arg#--run=} ;;
	--keep) keep=1 ;;
	--clean) clean=1 ;;
	-h | --help)
		sed -n '5,48s/^# \{0,1\}//p' "$0"
		exit 0
		;;
	*) die "there is no option '$arg'. Options: --mesh, --placement, --http, --builds, --ports, --run=COMMAND, --keep, --clean, --help" ;;
	esac
done
case $FACTOR in
'' | *[!0-9]* | 0*) die "KILD_TWO_NODES_TIME_FACTOR is '$FACTOR', and it multiplies the time of each step: give it a whole number from 1 up." ;;
esac
case $BIG_MIB in
'' | *[!0-9]* | 0*) die "KILD_TWO_NODES_BIG_MIB is '$BIG_MIB', and it is the size of an image in MiB: give it a whole number from 1 up." ;;
esac
[ "$(uname -s)" = Linux ] || die "this test needs Linux, and this is $(uname -s): its machines are containers that boot systemd and start containers of their own." \
	"Run 'just two-nodes' on a Linux machine with Docker, or push and read CI's two-nodes job."
command -v docker >/dev/null || die "docker is not installed, and the two machines are Docker containers." "Install it: https://docs.docker.com/engine/install/"
cgroups=$(docker info --format '{{.CgroupVersion}}' 2>&1) || die "Docker does not answer: $cgroups" \
	"Start it: sudo systemctl start docker" "If it says permission denied, join its group and sign in again: sudo usermod -aG docker \"\$USER\""
[ "$cgroups" = 2 ] || die "Docker runs on cgroup v$cgroups here, and Kild's workloads need v2." "Boot the machine with systemd.unified_cgroup_hierarchy=1 on its kernel command line."
[ "$builds" = 0 ] || [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null)" != 1 ] ||
	die "AppArmor blocks user namespaces here, and the server needs them for its own builds." "Allow them until the next boot: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0"

cleanup() {
	ids=$(docker ps -aq --filter "label=$LABEL")
	# shellcheck disable=SC2086 # a list of ids
	[ -z "$ids" ] || docker rm -fv $ids >/dev/null
	ids=$(docker network ls -q --filter "label=$LABEL")
	# shellcheck disable=SC2086 # a list of ids
	[ -z "$ids" ] || docker network rm $ids >/dev/null
}
cleanup || die "could not remove what an earlier run left (see above). Look at it with: docker ps -a --filter label=$LABEL"
[ "$clean" = 0 ] || exit 0

if [ -n "$BINARY" ]; then
	[ -x "$BINARY" ] || die "KILD_TWO_NODES_BINARY is '$BINARY', and that is not a program." "Name a kild built for this Linux, or unset it to build one from this source."
fi
if [ -n "$BINARY" ] && [ "$ports" = 1 ]; then
	command -v go >/dev/null || die "go is not on PATH, and it builds the visitors for --ports (test/twonodes/knock)." "Install it with 'mise install'."
elif [ -z "$BINARY" ]; then
	command -v go >/dev/null || die "go is not on PATH, and it builds the kild to test." "Install it with 'mise install', or name a built one in KILD_TWO_NODES_BINARY."
fi
WORK=$(mktemp -d "${TMPDIR:-/tmp}/$NAME.XXXXXX") || die "could not make a temporary directory in ${TMPDIR:-/tmp}. Set TMPDIR to one you can write to."
finish() {
	rm -rf "$WORK"
	if [ "$keep" = 0 ]; then
		cleanup
	elif [ -n "$(docker ps -q --filter "label=$LABEL")" ]; then
		echo "The machines still run. Look around:  docker exec -it $A bash   (or $B)"
		echo "On $A, for the kild command:           . /run/two-nodes/env"
		echo "Remove them:                           just two-nodes --clean"
	fi
}
trap 'rc=$?; finish; exit $rc' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

# ---- helpers ----

N=0 STEP='' BEGAN=$(date +%s) END=0

# step SECONDS NAME: everything up to the next step has to be done in that time.
step() {
	N=$((N + 1)) STEP=$2
	END=$(($(date +%s) + $1 * FACTOR))
	echo
	echo "== $N. $STEP (at most $(($1 * FACTOR)) s)"
}
left() {
	left=$((END - $(date +%s)))
	[ "$left" -gt 0 ] || left=1
	echo "$left"
}

# a, b: run a command on a machine. a_sh, b_sh: run the script on standard input there, so that nothing in it
# shows in the list of processes.
a() { timeout "$(left)" docker exec "$A" "$@" </dev/null; }
b() { timeout "$(left)" docker exec "$B" "$@" </dev/null; }
a_sh() { timeout "$(left)" docker exec -i "$A" sh -s -- "$@"; }
b_sh() { timeout "$(left)" docker exec -i "$B" sh -s -- "$@"; }
pick() { timeout "$(left)" docker exec -i "$A" jq -er "$1"; }

# Join tokens, API tokens and the setup link: useless once the machines are gone, and still never shown.
redact() { sed -E 's/(kjn1|kild_[a-z]+)_[A-Za-z0-9_-]+/\1_.../g; s/(token=)[^[:space:]"&]+/\1.../g'; }

# quietly COMMAND...: its output only when it fails.
quietly() {
	"$@" >"$WORK/out" 2>&1 && return
	rc=$?
	redact <"$WORK/out" | tail -n 80
	return "$rc"
}

dump() {
	END=$(($(date +%s) + 60))
	echo "-- kild nodes show node-b"
	kild_a nodes show node-b
	echo "-- kild nodes mesh"
	kild_a nodes mesh
	for m in "$A" "$B"; do
		echo "-- $m: failed units, sandboxes, agent"
		docker exec "$m" sh -c 'systemctl --no-pager --failed; ctr -n kild-gvisor tasks ls; timeout 10 kild agent status' </dev/null ||
			{ echo "-- $m: the end of its console" && docker logs --tail 50 "$m"; }
		[ "$mesh$placement$http$builds$ports" = 00000 ] || docker exec "$m" sh -c 'echo "-- network between nodes"; wg show; ip -br addr; ip route; nft list ruleset; ls /etc/containerd/certs.d' </dev/null
		for unit in kild kild-agent containerd; do
			echo "-- $m: journal of $unit"
			docker exec "$m" journalctl -u "$unit" -n "$LOG_LINES" --no-pager -o short-iso-precise </dev/null
		done
	done
	[ "$placement" = 0 ] || a sh -c 'cat /run/two-nodes/load.* 2>/dev/null | sort | uniq -c | sort -rn | head -n 20'
	[ "$http" = 0 ] || { echo "-- the proxy" && docker logs --tail 50 "$P"; }
	if [ "$ports" = 1 ]; then
		echo "-- the ports, the servers for them, and what the router on $B has"
		kild_a ports -p two-nodes -e production
		kild_a ports servers game "$TCP/tcp" -p two-nodes -e production --check
		docker exec "$B" sh -c 'find /var/lib/kild-agent -name routes.json -exec cat {} +; ss -Hlntup' </dev/null
	fi
	if [ -n "${DEPLOYMENT:-}" ]; then
		echo "-- the last build, and the processes and folders of builds on $B"
		api GET "/v1/deployments/$DEPLOYMENT"
		api GET "/v1/resources/$ID/logs?deploymentId=$DEPLOYMENT&limit=$LOG_LINES" | pick '.[].text'
		docker exec "$B" sh -c 'ps -eo uid,pid,ppid,etimes,args; ls -la /var/lib/kild-agent-builds/*/ /var/lib/kild-agent-builds/*/work' </dev/null
	fi
	[ -z "${ENVIRONMENT:-}" ] || api GET "/v1/environments/$ENVIRONMENT/placement"
}
# fail WHAT [DETAIL...]
fail() {
	echo
	echo "FAIL  step $N, $STEP: $1"
	shift
	for line in "$@"; do printf '      %s\n' "$line"; done | redact
	echo
	dump 2>&1 | redact
	echo
	echo "two-nodes: failed at step $N, $STEP (the reason is above the logs)"
	exit 1
}
# wait_until WHAT-IS-WRONG-OTHERWISE COMMAND...
wait_until() {
	wrong=$1
	shift
	until "$@"; do
		[ "$(date +%s)" -lt "$END" ] || fail "$wrong, and the time of this step is up" "Last seen: ${seen:-nothing}"
		sleep 1
	done
}

kild_a() {
	# shellcheck disable=SC2016 # expanded on the machine
	a sh -c '. /run/two-nodes/env && exec kild "$@"' kild "$@"
}
# api METHOD PATH [JSON]: the answer; that of a refused request goes to standard error.
api() {
	a_sh "$@" <<'SH'
method=$1 path=$2
shift 2
[ $# = 0 ] || set -- -H 'Content-Type: application/json' --data-binary "$1"
if curl -sS --fail-with-body -X "$method" -H @/run/two-nodes/auth "$@" "http://127.0.0.1:7680$path" >/run/two-nodes/answer; then
	cat /run/two-nodes/answer
else
	cat /run/two-nodes/answer >&2
	exit 1
fi
SH
}
# must_api WHAT METHOD PATH [JSON]: the same into $answer, and the test fails when it is refused.
must_api() {
	doing=$1
	shift
	answer=$(api "$@" 2>"$WORK/err") || fail "could not $doing" "$(cat "$WORK/err")"
}

node_is() {
	seen=$(kild_a nodes show node-b --json 2>/dev/null | pick .state 2>/dev/null)
	[ "$seen" = "$1" ]
}
nodes_are() { # nodes_are COUNT, the server's own machine included
	seen=$(kild_a nodes list --json 2>/dev/null | pick '.nodes | length' 2>/dev/null)
	[ "$seen" = "$1" ]
}
server_is_back() { # after the end of its process $OLD
	seen=$(a systemctl show --property MainPID --value kild)
	[ "${seen:-0}" != 0 ] && [ "$seen" != "$OLD" ] && a curl -fsS http://127.0.0.1:7680/v1/health >/dev/null 2>&1
}
in_box() { # in_box COMMAND: $said is what it prints inside the sandbox
	must_api "run a command in the sandbox" POST "/v1/sandboxes/$BOX/exec" "{\"command\":\"$1\"}"
	said=$(printf '%s' "$answer" | pick 'if .exitCode == 0 then .stdout else error end' 2>/dev/null) || fail "'$1' failed in the sandbox" "$answer"
}
# box_process: the sandbox's process on the node and when it started, empty when none runs.
box_process() {
	b_sh "k-$BOX" <<'SH'
pid=$(ctr -n kild-gvisor tasks ls | awk -v task="$1" '$1 == task && $3 == "RUNNING" {print $2}')
[ -z "$pid" ] || echo "$pid $(sed 's/.*) //' "/proc/$pid/stat" | cut -d' ' -f20)"
SH
}
same_box() { # same_box SINCE
	now=$(box_process)
	[ "$now" = "$PROCESS" ] || fail "the sandbox did not keep running $1" "Its process and start time were '$PROCESS' and are '${now:-gone}'."
}
proof_is_there() {
	in_box 'cat /root/proof'
	[ "$said" = two-nodes ] || fail "the file written in the sandbox is not what it was" "/root/proof holds '$said' instead of 'two-nodes'."
}

# ---- the two machines ----

step 600 "Build kild"
if [ -n "$BINARY" ]; then
	cp "$BINARY" "$WORK/kild" || fail "could not copy $BINARY"
else
	(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux timeout "$(left)" go build -trimpath -buildvcs=false -o "$WORK/kild" ./cmd/kild) ||
		{ echo "two-nodes: kild does not build (see above)" >&2; exit 1; }
fi
"$WORK/kild" version || { echo "two-nodes: this kild does not run here (see above)" >&2; exit 1; }

step 240 "Start two machines"
quietly timeout "$(left)" docker build --tag "$NAME" "$ROOT/test/twonodes" || { echo "two-nodes: the machines' image does not build (see above)" >&2; exit 1; }
# For --ports the two have addresses that count as public (TEST-NET-3), or Kild would not say that nobody gets to one.
subnet=
[ "$ports" = 0 ] || subnet=203.0.113.0/24
docker network create --label "$LABEL" ${subnet:+--subnet "$subnet"} "$NAME" >/dev/null || { echo "two-nodes: Docker made no network (see above)" >&2; exit 1; }
far=$NAME # the network B is in
if [ "$http" = 1 ]; then
	far=$NAME-far
	docker network create --label "$LABEL" "$far" >/dev/null || { echo "two-nodes: Docker made no second network (see above)" >&2; exit 1; }
fi
# kind's flags (pkg/cluster/internal/providers/docker/provision.go). /var is a volume, as overlayfs does not
# work on overlayfs; /tmp may hold programs, as the installer tries the binary there.
for m in a b; do
	net=$NAME
	[ "$m" = a ] || net=$far
	docker run --detach --tty --label "$LABEL" --name "$NAME-$m" --hostname "kild-$m" --network "$net" --network-alias "kild-$m" \
		--privileged --security-opt seccomp=unconfined --security-opt apparmor=unconfined --cgroupns=private \
		--tmpfs /tmp:exec --tmpfs /run --volume /var --volume /lib/modules:/lib/modules:ro "$NAME" >/dev/null ||
		{ echo "two-nodes: Docker did not start machine $m (see above)" >&2; exit 1; }
done
booted() { docker exec "$m" ctr version >/dev/null 2>&1; }
for m in "$A" "$B"; do
	wait_until "$m did not start systemd and containerd" booted
	docker exec "$m" mkdir -p /root/kild && docker cp -q "$WORK/kild" "$m:/root/kild/kild" && docker cp -q "$ROOT/scripts/install.sh" "$m:/root/kild/install.sh" ||
		fail "could not copy kild to $m"
done
ip_of() { docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }
B_IP=$(ip_of "$B")

# The node reaches A by its name in Docker's network, not by the 127.0.0.1 this script uses. Behind a proxy
# there is nothing to set.
ADVERTISE=kild-a
if [ "$http" = 1 ]; then
	ADVERTISE=
	step 90 "Put a proxy between them, and nothing else: no UDP, no port 7443"
	# It is in both networks, and Docker keeps those apart. nginx, because without settings of its own it passes
	# no WebSocket on, and the installer has to say so.
	quietly docker run --detach --label "$LABEL" --name "$P" --network "$NAME" --network-alias "$WEB_NAME" "$WEB_IMAGE" || fail "Docker did not start the proxy (see above)"
	quietly docker network connect --alias "$WEB_NAME" "$far" "$P" || fail "the proxy did not get into B's network (see above)"
	a openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=$WEB_NAME" -addext "subjectAltName=DNS:$WEB_NAME" \
		-keyout - -out - >"$WORK/pair.pem" 2>"$WORK/err" && docker cp -q "$WORK/pair.pem" "$P:/etc/nginx/pair.pem" || fail "could not make a certificate for the proxy" "$(cat "$WORK/err")"
	# proxy WEBSOCKETS: nginx in front of A, with the lines that pass WebSockets on or without them. It says
	# what cloudflared says of a request.
	proxy() {
		quietly docker exec -i "$P" sh -c 'cat >/etc/nginx/conf.d/default.conf && nginx -t -q && nginx -s reload' <<CONF || fail "the proxy does not take its settings (see above)"
server {
	listen 443 ssl;
	server_name $WEB_NAME;
	ssl_certificate /etc/nginx/pair.pem;
	ssl_certificate_key /etc/nginx/pair.pem;
	location / {
		proxy_pass http://kild-a:7680;
		proxy_set_header Host \$host;
		proxy_set_header X-Forwarded-Proto https;
		proxy_set_header X-Forwarded-For \$remote_addr;
		proxy_set_header CF-Ray 8c1f2d3e4f5a6b7c-TST;
		$1
	}
}
CONF
	}
	proxy_up() { seen=$(docker exec "$P" sh -c '[ -s /var/run/nginx.pid ]' 2>&1); }
	wait_until "the proxy did not start" proxy_up
	proxy ''
	# trust MACHINE: what the message about an unknown certificate says to do
	trust() {
		sed -n '/BEGIN CERT/,/END CERT/p' "$WORK/pair.pem" |
			docker exec -i "$1" sh -c 'cat >"/usr/local/share/ca-certificates/$1.crt" && update-ca-certificates' trust "$WEB_NAME" >"$WORK/out" 2>&1 || fail "$1 does not take the proxy's certificate" "$(cat "$WORK/out")"
	}
	trust "$A"
	for m in "$A" "$B"; do
		quietly docker exec -i "$m" nft -f - <<'NFT' || fail "could not close $m (see above)"
table inet two_nodes {
	chain in {
		type filter hook input priority -300
		iifname != "lo" udp sport != 53 udp dport != 53 drop
		iifname != "lo" tcp dport 7443 drop
	}
	chain out {
		type filter hook output priority -300
		oifname != "lo" udp sport != 53 udp dport != 53 drop
		oifname != "lo" tcp dport 7443 drop
	}
}
NFT
	done
fi

step 180 "Install the server on A, make an owner and an API token"
quietly a sh /root/kild/install.sh --binary /root/kild/kild --yes || fail "install.sh failed on A (its output is above)"
quietly a_sh "$HEARTBEAT" "$ADVERTISE" <<'SH' || fail "could not set up the server (the reason is above)"
set -eu
umask 077
mkdir -p /run/two-nodes
cd /run/two-nodes
url=http://127.0.0.1:7680
until curl -fsS "$url/v1/health" >/dev/null 2>&1; do sleep 1; done
send() { # send METHOD PATH: the JSON on standard input
	curl -sS --fail-with-body -b cookies -c cookies -X "$1" -H 'Content-Type: application/json' --data-binary @- "$url$2" >answer || { cat answer; exit 1; }
}
printf '{"token":"%s","name":"Two Nodes","email":"two-nodes@example.com","password":"correct horse battery staple"}' "$(sed 's/.*token=//' /var/lib/kild/setup-link)" >setup
send POST /v1/setup <setup
printf '{"type":"pat","name":"two-nodes","expiresAt":"%s"}' "$(date -u -d '+1 day' +%Y-%m-%dT%H:%M:%SZ)" >token
send POST /v1/me/tokens <token
secret=$(jq -er .secret answer)
printf 'Authorization: Bearer %s\n' "$secret" >auth
printf 'export KILD_URL=%s KILD_TOKEN=%s\n' "$url" "$secret" >env
rm -f setup token answer
[ -z "$2" ] || echo "{\"value\":\"$2\"}" | send PUT /v1/config/instance/cluster.advertise
echo "{\"value\":$(($1 * 1000))}" | send PUT /v1/config/instance/cluster.heartbeat.timeout
# A sandbox counts as in use for this long after its last command, and a drain waits for it.
echo '{"value":0}' | send PUT /v1/config/instance/cluster.drain.idle
# How long at most until UDP is tried again where it did not get through.
echo '{"value":10000}' | send PUT /v1/config/instance/mesh.carry.retry_max
SH

# tunnels MACHINE: its WireGuard interfaces, empty for none.
tunnels() { timeout "$(left)" docker exec "$1" ip -o link show type wireguard </dev/null; }
no_tunnel() {
	seen=$(tunnels "$1") && [ -z "$seen" ]
}
if [ "$mesh" = 1 ]; then
	no_tunnel "$A" || fail "a server alone has a network between nodes" "$seen"
fi
path_is() {
	seen=$(kild_a nodes mesh --json 2>/dev/null | pick '.paths[0].state' 2>/dev/null)
	[ "$seen" = "$1" ]
}
# push IMAGE [there]: puts it in the server's own registry, as 127.0.0.1:5100/kild/two-nodes:1. there: A has it.
push() {
	quietly a_sh "$@" <<'SH' || fail "could not put an image in the registry on A (see above)"
set -eu
image=127.0.0.1:5100/kild/two-nodes:1
[ -n "${2:-}" ] || ctr -n two-nodes images pull "$1" >/dev/null
ctr -n two-nodes images tag --force "$1" "$image"
# Only this machine's platform was pulled, so only that one can be pushed.
ctr -n two-nodes images push --plain-http --platform "linux/$(dpkg --print-architecture)" "$image" >/dev/null
SH
}

# ---- a test of its own, on the server alone ----

if [ -n "$run" ]; then
	step 1200 "$run"
	token=$(a sed -n 's/.*KILD_TOKEN=//p' /run/two-nodes/env) && [ -n "$token" ] || fail "the server has no API token"
	KILD_URL="http://$(ip_of "$A"):7680" KILD_TOKEN=$token KILD_MACHINE=$A timeout "$(left)" sh -c "$run" || fail "it failed, or its time is up (see above)"
	echo
	echo "two-nodes: all $N steps passed in $(($(date +%s) - BEGAN)) s"
	exit 0
fi

# ---- the node ----

step 120 "Add B with the command from kild nodes add"
# add ARGS...: the command that kild nodes add gives, what follows the installer in it as $flags, and its token.
add() {
	if [ "$http" = 1 ]; then
		# As from any other computer: the CLI at the address the dashboard opens with. No setting says what that is.
		# shellcheck disable=SC2016 # expanded on the machine
		command=$(a sh -c '. /run/two-nodes/env && export KILD_URL=https://$1 && shift && exec kild nodes add "$@" --no-wait --json' add "$WEB_NAME" "$@" 2>"$WORK/err" | pick .command)
	else
		command=$(kild_a nodes add "$@" --no-wait --json 2>"$WORK/err" | pick .command)
	fi
	[ -n "$command" ] || fail "kild nodes add did not give a command" "$(cat "$WORK/err")"
	flags=${command#*sh -s -- }
	JOIN_TOKEN=$(printf '%s\n' "$command" | sed -n 's/.*KILD_JOIN_TOKEN=\([^ ]*\).*/\1/p')
	[ -n "$JOIN_TOKEN" ] || fail "the command of kild nodes add has no KILD_JOIN_TOKEN" "$command"
}
# ends FLAGS: how the command has to end, whole.
ends() {
	case $flags in
	"--node --"*"--via"*"--via"*) ;;
	"--node $1" | "--node --version "*" $1") return ;;
	esac
	fail "kild nodes add gave another command than expected: it should end with $1" "$command"
}
# The same command, with this source's installer and binary instead of the released ones.
join() {
	b_sh <<SH
KILD_JOIN_TOKEN=$JOIN_TOKEN sh /root/kild/install.sh $flags --binary /root/kild/kild --yes
SH
}
if [ "$http" = 0 ]; then
	add node-b
	ends "--via tcp --server 'kild-a:7443'"
else
	add node-b # nobody says how, and Kild knows that it is behind a tunnel
	ends "--via http --server 'https://$WEB_NAME'"
	# not_yet WHY WORDS: the installer says so in these words, before anything is on the machine.
	not_yet() {
		join >"$WORK/out" 2>&1 && fail "B joined although $1" "$(cat "$WORK/out")"
		tr -s ' \n' ' ' <"$WORK/out" | grep -F "$2" | grep -qF 'nothing was installed' || fail "install.sh does not say what is wrong while $1" "$(cat "$WORK/out")"
		left_there=$(b sh -c 'command -v kild; ls -d /etc/kild /var/lib/kild* 2>/dev/null')
		[ -z "$left_there" ] || fail "install.sh left something on B while $1" "$left_there"
	}
	b timeout 5 bash -c 'exec 3<>/dev/tcp/$1/7680' port "$(ip_of "$A")" >/dev/null 2>&1 && fail "B reaches A past the proxy, so nothing after this would prove anything"
	not_yet "it does not know the proxy's certificate" 'does not trust the certificate'
	trust "$B"
	not_yet "the proxy passes no WebSocket on" 'does not pass WebSockets on'
	# The lines of the message, word for word.
	# shellcheck disable=SC2016 # nginx's variables
	proxy 'proxy_http_version 1.1; proxy_set_header Upgrade $http_upgrade; proxy_set_header Connection "upgrade";'
	# Somebody picks TCP, whose port is shut here: B does not go on some other way without a word, and the server knows.
	OVER_HTTP=$flags TOKEN=$JOIN_TOKEN
	add node-b --via tcp --at "$(ip_of "$A")"
	ends "--via tcp --server '$(ip_of "$A"):7443' --server 'https://$WEB_NAME'"
	not_yet "TCP does not get through" 'the same command with --via http'
	kild_a nodes list >"$WORK/out" && grep -q 'TCP does not get through to kild-b' "$WORK/out" || fail "kild nodes list does not say that B cannot connect" "$(cat "$WORK/out")"
	must_api "make that command useless" DELETE "/v1/nodes/join-tokens/$(kild_a nodes list --json | pick '.joining[] | select(.blocked) | .id')" # it keeps port 7443 open
	flags=$OVER_HTTP JOIN_TOKEN=$TOKEN
fi
quietly join || fail "install.sh --node failed on B (its output is above)"

step 180 "node-b is ready"
wait_until "node-b is not ready" node_is ready

# ---- services on both (D356) ----

if [ "$placement$http$builds$ports" != 0000 ]; then
	way=direct
	[ "$http" = 0 ] || way=carried
	wait_until "the path between A and B is not $way" path_is "$way"
	# The setup wizard adds the router and the builders; this script has not been through it.
	add='"n/caddy"'
	[ "$builds" = 0 ] || add='"n/caddy","b/railpack","b/dockerfile"'
	must_api "add the router" POST /v1/setup/components "{\"components\":[$add]}"
	[ "$(printf '%s' "$answer" | pick '[.[] | select(.status == "failed")] | length')" = 0 ] || fail "the router did not start on A" "$answer"

	# deploy NAME IMAGE CONFIG: stages a service, its id in $ID.
	deploy() {
		must_api "add the service $1" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"create\",\"input\":{\"name\":\"$1\",\"kind\":\"service\",\"source\":{\"image\":\"$2\"},\"config\":$3}}"
		ID=$(printf '%s' "$answer" | pick "[.changes[] | select(.op == \"create\")] | last | .resourceId") || fail "the new service $1 has no id" "$answer"
	}
	apply() { must_api "deploy the services" POST "/v1/environments/$ENVIRONMENT/changeset/apply" '{"deploy":true,"message":"two-nodes"}'; }
	# runs_on SERVICE NODES...: the names of the nodes its running replicas are on, sorted.
	runs_on() {
		service=$1
		shift
		seen=$(api GET "/v1/environments/$ENVIRONMENT/placement" 2>/dev/null |
			pick "[.services[] | select(.resourceId == \"$service\") | .replicas[] | select(.state == \"placed\") | .nodeName] | sort | join(\" \")" 2>/dev/null)
		[ "$seen" = "$*" ] || return 1
		seen=$(api GET "/v1/environments/$ENVIRONMENT/view" 2>/dev/null | pick ".resources[] | select(.id == \"$service\") | .status.state" 2>/dev/null)
		[ "$seen" = active ]
	}
	answers() { # answers URL: 200, twenty times in a row, so from both replicas. https goes to B.
		seen=$(a curl -s -k -o /dev/null -w '%{http_code} ' --max-time 5 --resolve "web.localhost:443:$B_IP" "$1?[1-20]")
		[ -n "$seen" ] && [ -z "$(printf '%s' "$seen" | sed 's/200 //g')" ]
	}
fi

if [ "$placement" = 1 ]; then
	LOST=15    # seconds; placement.lost_after, 5 minutes by default
	WORKERS=10 # each sends its next request when the last one is answered, so no more than this many are ever in flight
	must_api "set placement.lost_after" PUT /v1/config/instance/placement.lost_after "{\"value\":$((LOST * 1000))}"
	proof_on() { # proof_on MACHINE: the file the service wrote into its volume, on that machine's disk
		timeout "$(left)" docker exec "$1" sh -c 'find /var/lib/kild-agent/volumes -name two-nodes-proof -exec cat {} + 2>/dev/null' </dev/null
	}

	step 300 "Two replicas of a service, one on each machine"
	must_api "make a project" POST /v1/projects '{"name":"two-nodes"}'
	ENVIRONMENT=$(printf '%s' "$answer" | pick .environment.id) || fail "the new project has no environment" "$answer"
	deploy web "$WEB_IMAGE" '{"replicas":2,"healthcheckPath":"/","domains":[{"host":"web.localhost","port":80}]}'
	WEB=$ID
	apply
	wait_until "the service does not run on both machines" runs_on "$WEB" node-b server
	wait_until "the service does not answer on A" answers http://web.localhost/

	step 240 "A volume moves from node-b to the server with its data"
	# Its proof is written once, by the first start on an empty volume, and says which start that was.
	must_api "add a volume" POST "/v1/environments/$ENVIRONMENT/changeset/changes" '{"op":"create","input":{"name":"store","kind":"volume"}}'
	VOLUME=$(printf '%s' "$answer" | pick '[.changes[] | select(.op == "create")] | last | .resourceId') || fail "the new volume has no id" "$answer"
	deploy store-app "$BOX_IMAGE" '{"placement":{"nodes":["node-b"]},"startCommand":"[ -s /data/two-nodes-proof ] || cat /proc/sys/kernel/random/uuid >/data/two-nodes-proof; sleep infinity"}'
	APP=$ID
	must_api "attach the volume" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$APP\",\"patch\":{\"volumes\":[{\"volume\":\"$VOLUME\",\"mountPath\":\"/data\"}]}}"
	apply
	wait_until "the service with the volume does not run on node-b" runs_on "$APP" node-b
	PROOF=
	wrote() { PROOF=$(proof_on "$B") && [ -n "$PROOF" ]; }
	wait_until "the service wrote nothing into its volume on B" wrote
	must_api "let the service run anywhere" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$APP\",\"patch\":{\"config\":{\"placement\":null}}}"
	apply
	wait_until "the service with the volume left node-b by itself" runs_on "$APP" node-b
	must_api "move the volume" POST "/v1/environments/$ENVIRONMENT/volumes/$VOLUME/move?confirm=true" '{"to":"server"}'
	wait_until "the service with the volume does not run on the server" runs_on "$APP" server
	now=$(proof_on "$A")
	[ "$now" = "$PROOF" ] || fail "the volume on the server does not hold what it held on node-b" "On node-b: $PROOF. On the server: ${now:-nothing}."

	step 180 "node-b's own router serves while the server is stopped"
	quietly kild_a nodes set node-b --public --address "$B_IP" || fail "kild nodes set failed (see above)"
	wait_until "node-b's router does not serve the service" answers https://web.localhost/
	quietly a systemctl stop kild || fail "the server does not stop (see above)"
	answers https://web.localhost/ || fail "node-b stopped serving when the server did" "It answered: $seen"
	quietly a systemctl start kild || fail "the server does not start again (see above)"
	wait_until "node-b did not come back after the server's stop" node_is ready
	wait_until "the service does not run on both machines after the server's stop" runs_on "$WEB" node-b server
	wait_until "the service does not answer on A after the server's stop" answers http://web.localhost/

	step $((HEARTBEAT + LOST + 120)) "node-b is powered off under load: only what it was answering may fail"
	a_sh "$WORKERS" 20 <<'SH' || fail "could not start the load"
cd /run/two-nodes && rm -f load.*
end=$(($(date +%s) + $2)) w=0
while [ "$w" -lt "$1" ]; do
	w=$((w + 1))
	(while [ "$(date +%s)" -lt "$end" ]; do curl -s -o /dev/null -w '%{http_code}\n' --max-time 15 http://web.localhost/; done >"load.$w" 2>/dev/null) </dev/null >/dev/null 2>&1 &
done
SH
	sleep 5
	docker kill "$B" >/dev/null || fail "could not power B off (see above)"
	load_done() { seen=$(a sh -c 'pgrep -c curl') || [ "$seen" = 0 ]; }
	sleep 16
	wait_until "the load does not end" load_done
	total=$(a sh -c 'cat /run/two-nodes/load.* | wc -l')
	failed=$(a sh -c 'cat /run/two-nodes/load.* | grep -cvx 200')
	echo "$total requests, $failed failed, at most $WORKERS in flight"
	[ "$total" -ge 200 ] || fail "the load was only $total requests, which proves nothing"
	[ "$failed" -le "$WORKERS" ] || fail "$failed of $total requests failed when node-b was powered off, and at most $WORKERS were in flight"
	wait_until "node-b's replica was not started on the server" runs_on "$WEB" server server
	answers http://web.localhost/ || fail "the service does not answer with both replicas on the server" "It answered: $seen"

	step 240 "node-b is powered on again: it is ready, and none of its old copies runs"
	docker start "$B" >/dev/null || fail "could not power B on (see above)"
	wait_until "node-b is not ready again" node_is ready
	old_copies() {
		seen=$(b sh -c 'for ns in $(ctr namespaces ls -q); do ctr -n "$ns" tasks ls | grep RUNNING; done' 2>&1)
		[ -z "$seen" ]
	}
	wait_until "an old copy runs on node-b" old_copies
	runs_on "$WEB" server server || fail "the service moved again when node-b came back" "$seen"

	echo
	echo "two-nodes: all $N steps passed in $(($(date +%s) - BEGAN)) s"
	exit 0
fi

# ---- images built on the other machine (D412 to D414) ----

if [ "$builds" = 1 ]; then
	SECRET=only-in-memory-$(od -An -N8 -tx1 /dev/urandom | tr -d ' ')
	# It fails without the secret, whose value is not in the Dockerfile.
	CHECK="RUN --mount=type=secret,id=API_KEY test \"\$(md5sum </run/secrets/API_KEY | cut -d' ' -f1)\" = $(printf '%s' "$SECRET" | md5sum | cut -d' ' -f1)
"
	# built NAME CONFIG CHECK SECONDS: stages a service whose image takes that long to build, its id in $ID.
	built() {
		change=$(printf 'FROM %s\n%sRUN sleep %s\n' "$WEB_IMAGE" "$3" "$4" | timeout "$(left)" docker exec -i "$A" jq -cRs --arg name "$1" --argjson config "$2" \
			'{op: "create", input: {name: $name, kind: "service", config: ($config + {builder: "dockerfile", dockerfileInline: .})}}') || fail "could not write the change (see above)"
		must_api "add the service $1" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "$change"
		ID=$(printf '%s' "$answer" | pick '[.changes[] | select(.op == "create")] | last | .resourceId') || fail "the new service $1 has no id" "$answer"
	}
	build() { # what is staged; the deployment's id in $DEPLOYMENT
		apply
		DEPLOYMENT=$(printf '%s' "$answer" | pick '.deployments[0].id') || fail "nothing is deployed" "$answer"
	}
	# again SECONDS: the service web anew. No number may come twice: BuildKit would have that step already.
	again() {
		change=$(printf 'FROM %s\n%sRUN sleep %s\n' "$WEB_IMAGE" "$CHECK" "$1" | timeout "$(left)" docker exec -i "$A" jq -cRs --arg id "$WEB" '{op: "update", resourceId: $id, patch: {config: {dockerfileInline: .}}}') || fail "could not write the change (see above)"
		must_api "change the Dockerfile" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "$change"
		ID=$WEB
		build
	}
	it_is() { # it_is FILTER: what jq's FILTER says of the deployment is true
		now=$(api GET "/v1/deployments/$DEPLOYMENT" 2>/dev/null | pick .deployment 2>/dev/null) || return 1
		seen=$(printf '%s' "$now" | pick '"\(.state), built on \(.builtOn.name // "-"). \(.message // .builtOn.wait // "")"' 2>/dev/null)
		printf '%s' "$now" | pick "$1" >/dev/null 2>&1 && return
		case $seen in failed* | crashed*) fail "the deployment failed" "$seen" ;; esac
		return 1
	}
	runs_from() { it_is ".state == \"active\" and .builtOn.name == \"$1\""; }
	logged() { # logged WORDS: they are in the build's log
		seen=$(api GET "/v1/resources/$ID/logs?deploymentId=$DEPLOYMENT&limit=1000" 2>/dev/null | pick '.[].text')
		printf '%s\n' "$seen" | grep -qF "$1" || fail "the build's log does not say \"$1\"" "$seen"
	}
	step_on_b() { # step_on_b SECONDS: the process of the step that takes so long, in $seen
		seen=$(b pgrep -fx "sleep $1")
		[ -n "$seen" ]
	}
	step_ended() { # step_ended SECONDS PROCESS
		seen=$(b pgrep -fx "sleep $1" | grep -x "$2")
		[ -z "$seen" ]
	}
	# Of builds only: no process of their users, and no source. The cache stays.
	no_processes() {
		seen=$(b sh -c 'for p in /proc/[0-9]*; do u=$(stat -c %u "$p" 2>/dev/null) && [ "$u" -ge 4000000000 ] && tr "\\0" " " <"$p/cmdline" && echo; done; true')
		[ -z "$seen" ]
	}
	no_source() {
		seen=$(b sh -c 'find /var/lib/kild-agent-builds -mindepth 4 -maxdepth 4 -path "*/work/builds/*"; find /var/lib/kild-agent-builds -mindepth 3 -maxdepth 3 -path "*/tmp/*"')
		[ -z "$seen" ]
	}
	# no_secret WHEN: in no file, log or command line of B, and in the environment of no program but buildctl, which hands it to
	# BuildKit and ends with the build. What looks for it gets it from a file in memory, or it would find itself.
	no_secret() {
		printf '%s\n' "$SECRET" | timeout "$(left)" docker exec -i "$B" sh -c 'cat >/run/two-nodes-secret'
		seen=$(b_sh <<'SH'
of=/run/two-nodes-secret
grep -rlsF -D skip -f $of /var/lib/kild-agent /var/lib/kild-agent-builds /var/lib/containerd /var/log /var/tmp /etc /root /tmp
journalctl --no-pager | grep -cF -f $of | sed '/^0$/d; s/$/ lines of the journal/'
for p in /proc/[0-9]*; do
	grep -lsF -f $of "$p/cmdline"
	[ "$(cat "$p/comm" 2>/dev/null)" = buildctl ] || grep -lsF -f $of "$p/environ"
done
rm $of
SH
		)
		[ -z "$seen" ] || fail "the build's secret is on node-b $1" "$seen"
	}
	# the connections of node-b's agent, by their ports there. The builder and BuildKit have some to other places, on 443 too.
	lines() { b ss -Htnp state established '( dport = :7443 or dport = :443 )' | grep -F "pid=$(b systemctl show --property MainPID --value kild-agent)," | awk '{print $3}'; }
	is_cut() {
		seen=$(lines | grep -Fxf "$WORK/lines")
		[ -z "$seen" ]
	}
	cut_line() { # it breaks, and can be made anew right after
		lines >"$WORK/lines"
		[ -s "$WORK/lines" ] || fail "node-b has no connection to cut"
		if [ "$http" = 1 ]; then
			quietly docker restart --time 0 "$P" || fail "the proxy does not restart (see above)"
			wait_until "the connection of node-b did not break" is_cut
			return
		fi
		echo 'table inet two_nodes { chain in { type filter hook input priority -300; iifname != "lo" tcp dport 7443 reject with tcp reset; }; }' |
			quietly docker exec -i "$A" nft -f - || fail "could not cut the connection (see above)"
		wait_until "the connection of node-b did not break" is_cut
		quietly a nft delete table inet two_nodes || fail "could not restore the connection (see above)"
	}
	can_build() {
		seen=$(kild_a nodes show node-b --json 2>/dev/null | pick '"\(.state), for \(.role): \(.builds | tojson)"' 2>/dev/null)
		case $seen in 'ready, for '*'"ok":true'*) ;; *) return 1 ;; esac
	}

	step 480 "node-b builds an image and the server runs it: nobody set up anything on node-b"
	kild_a nodes role node-b builds >"$WORK/out" 2>&1 && fail "node-b builds for every project now, and nobody was asked" "$(cat "$WORK/out")"
	tr -s ' \n' ' ' <"$WORK/out" | grep -q 'sees the source code, the build secrets' || fail "kild nodes role does not say what node-b will see" "$(cat "$WORK/out")"
	quietly kild_a nodes role node-b builds --yes || fail "kild nodes role failed (see above)"
	wait_until "node-b does not say that it can build" can_build
	must_api "make a project" POST /v1/projects '{"name":"two-nodes"}'
	ENVIRONMENT=$(printf '%s' "$answer" | pick .environment.id) || fail "the new project has no environment" "$answer"
	# It always runs on the server: containerd keeps the variables of what runs on its machine, and no_secret looks for what builds leave.
	built web '{"placement":{"nodes":["server"]},"healthcheckPath":"/","domains":[{"host":"web.localhost","port":80}]}' "$CHECK" 20
	WEB=$ID
	must_api "give it a secret" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$WEB\",\"patch\":{\"sealedVariables\":{\"API_KEY\":\"$SECRET\"}}}"
	build
	building() { step_on_b 20 || { it_is '.state == "active"' && fail "it was built somewhere else" "$seen"; }; }
	wait_until "node-b does not build it" building
	user=$(b stat -c %u "/proc/$seen")
	[ "$user" -ge 4000000000 ] || fail "a build on node-b runs as user $user, who may have rights there"
	no_secret "during the build"
	wait_until "the server does not run what node-b built" runs_from node-b
	wait_until "the service does not answer on A" answers http://web.localhost/
	logged "Building on node-b"
	no_source || fail "the source stayed on node-b after the build" "$seen"
	no_secret "after the build"
	seen=$(b sh -c 'for ns in $(ctr namespaces ls -q); do ctr -n "$ns" containers ls -q; done')
	[ -z "$seen" ] || fail "a machine that only builds has containers" "$seen"

	step 300 "The same from a repository: the server sends the source, and Railpack builds it on node-b"
	must_api "add the service site" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"create\",\"input\":{\"name\":\"site\",\"kind\":\"service\",\"source\":{\"repo\":\"$REPO\",\"branch\":\"main\"},\"config\":{\"builder\":\"auto\",\"healthcheckPath\":\"/\",\"domains\":[{\"host\":\"site.localhost\",\"port\":80}]}}}"
	ID=$(printf '%s' "$answer" | pick '[.changes[] | select(.op == "create")] | last | .resourceId') || fail "the new service site has no id" "$answer"
	build
	wait_until "the server does not run what node-b built" runs_from node-b
	wait_until "the service does not answer on A" answers http://site.localhost/
	logged " came from ghcr.io" # Railpack's own base image
	echo "   $(printf '%s\n' "$seen" | grep '^Sent ')"
	no_source || fail "the source stayed on node-b after the build" "$seen"

	step 480 "Smart layer transfer (D506): node-b sends less of the same service with it than without, in the first build and in the second"
	tx() { b sh -c 'cat /sys/class/net/eth0/statistics/tx_bytes'; } # all that leaves node-b: nobody's own count
	for smart in false true; do
		must_api "change the setting" PUT /v1/config/instance/build.smart_layer_transfer "{\"value\":$smart}"
		for n in 1 2; do
			own="RUN echo $smart $n >/which && head -c 3000000 /dev/urandom >/own
"
			if [ "$n" = 1 ]; then
				built "smart-$smart" '{"placement":{"nodes":["server"]}}' "$own" 0
			else
				change=$(printf 'FROM %s\n%s' "$WEB_IMAGE" "$own" | timeout "$(left)" docker exec -i "$A" jq -cRs --arg id "$ID" '{op: "update", resourceId: $id, patch: {config: {dockerfileInline: .}}}') || fail "could not write the change (see above)"
				must_api "change the Dockerfile" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "$change"
			fi
			was=$(tx)
			build
			wait_until "the server does not run what node-b built" runs_from node-b
			sent=$(($(tx) - was))
			logged "to the server"
			echo "   smart layer transfer $smart, build $n: $((sent / 1000)) kB left node-b. The log: $(printf '%s\n' "$seen" | grep '^Sent ')"
			[ "$n" = 2 ] || [ "$smart" = true ] || without=$sent
			[ "$n" = 2 ] || [ "$smart" = false ] || with=$sent
		done
	done
	logged "Sent "
	[ "$((with + 10000000))" -lt "$without" ] || fail "the base image was sent all the same" "node-b sent $with bytes with it and $without without."

	step 420 "The other way round: the server builds, and node-b runs it"
	quietly kild_a nodes role node-b services || fail "kild nodes role failed (see above)"
	no_caches() {
		seen=$(b ls /var/lib/kild-agent-builds)
		[ -z "$seen" ] && no_processes
	}
	wait_until "node-b builds nothing any more and keeps the caches of its builds" no_caches
	built far '{"placement":{"nodes":["node-b"]},"healthcheckPath":"/","domains":[{"host":"far.localhost","port":80}]}' '' 1
	FAR=$ID
	build
	wait_until "the server does not build it" it_is '.state == "active"' # a failed build ends the test at once
	wait_until "node-b does not run what the server built" runs_on "$FAR" node-b
	wait_until "the service on node-b does not answer on A" answers http://far.localhost/
	it_is '.builtOn == null' || fail "only the server may build, and the deployment names a machine" "$seen"
	logged "to node-b"
	echo "   $(printf '%s\n' "$seen" | grep '^Sent ')"

	step 240 "The connection breaks in the middle of a build: it goes on, and what runs beside it on node-b answers"
	quietly kild_a nodes role node-b both --yes || fail "kild nodes role failed (see above)"
	wait_until "node-b does not say that it can build" can_build
	again 45
	wait_until "node-b does not build it" step_on_b 45
	FIRST=$seen
	answers http://far.localhost/ || fail "the service on node-b does not answer during a build" "It answered: $seen"
	cut_line
	wait_until "the service on node-b does not answer after the connection broke" answers http://far.localhost/
	step_on_b 45 && [ "$seen" = "$FIRST" ] || fail "the build did not go on while the connection was cut" "Its step was process $FIRST, and is ${seen:-gone}."
	wait_until "the server does not run what node-b built" runs_from node-b
	logged "node-b is back, and the build goes on"

	step 300 "The server is killed (kill -9) in the middle of a build: the old build ends on node-b, and a new one is made"
	again 60
	wait_until "node-b does not build it" step_on_b 60
	FIRST=$seen
	OLD=$(a systemctl show --property MainPID --value kild)
	a kill -9 "$OLD" || fail "could not kill the server, process '$OLD'"
	wait_until "the server did not start again" server_is_back
	wait_until "the old build goes on on node-b" step_ended 60 "$FIRST"
	it_is '.state == "active"' && fail "the old build was over before it was ended, so this proves nothing"
	wait_until "the server does not run what node-b built" runs_from node-b

	step 120 "A build is cancelled: its processes and its source are gone on node-b"
	again 300
	wait_until "node-b does not build it" step_on_b 300
	must_api "cancel the deployment" POST "/v1/deployments/$DEPLOYMENT/abort"
	wait_until "processes of the cancelled build stay on node-b" no_processes
	no_source || fail "the source of the cancelled build stayed on node-b" "$seen"

	step 360 "node-b is powered off in the middle of a build: the server builds it instead"
	# So long the server waits for a machine that is away.
	must_api "set build.nodes.reconnect_timeout" PUT /v1/config/instance/build.nodes.reconnect_timeout '{"value":5000}'
	again 30
	wait_until "node-b does not build it" step_on_b 30
	docker kill "$B" >/dev/null || fail "could not power B off (see above)"
	wait_until "the server did not take the build over" runs_from server
	logged "node-b did not build it."

	step 240 "node-b is powered on again: nothing of the build is left, and it builds the next one"
	docker start "$B" >/dev/null || fail "could not power B on (see above)"
	wait_until "node-b does not say that it can build" can_build
	no_processes || fail "processes of a build run on node-b after its start" "$seen"
	no_source || fail "the source of the build stayed on node-b" "$seen"
	must_api "set build.nodes.idle_timeout" PUT /v1/config/instance/build.nodes.idle_timeout '{"value":3000}'
	again 2
	wait_until "the server does not run what node-b built" runs_from node-b
	wait_until "what builds on node-b does not stop after build.nodes.idle_timeout" no_processes
	no_source || fail "the source stayed on node-b after the build" "$seen"
	no_secret "after all these builds"

	step 120 "node-b leaves: its builds and their caches are gone"
	must_api "remove node-b" DELETE '/v1/nodes/node-b?confirm=node-b&work=leave'
	quietly b kild agent leave --yes || fail "kild agent leave failed (see above)"
	seen=$(b sh -c 'ls -d /var/lib/kild-agent-builds* 2>/dev/null')
	[ -z "$seen" ] || fail "node-b keeps the folder of its builds" "$seen"
	answers http://web.localhost/ || fail "the service does not answer any more" "It answered: $seen"

	echo
	echo "two-nodes: all $N steps passed in $(($(date +%s) - BEGAN)) s"
	exit 0
fi

# ---- public ports through the other machine (D436, D437) ----

if [ "$ports" = 1 ]; then
	TCP=25565 UDP=25566
	knock() { # knock ARGS...: a visitor, from this computer; what became of it in $seen
		seen=$(timeout "$(left)" "$WORK/knock" "$@" 2>&1)
	}
	port_is() { # port_is KIND STATE ADDRESS
		seen=$(kild_a ports game -p two-nodes -e production --json 2>/dev/null | pick ".[] | select(.kind == \"$1\") | .state + \" at \" + (.address // \"no address\")" 2>/dev/null)
		[ "$seen" = "$2 at $3" ]
	}
	server_is() { # server_is PORT/KIND NAME STATE: what the choice of servers says of one, after new tries
		seen=$(kild_a ports servers game "$1" -p two-nodes -e production --check --json 2>/dev/null | pick ".items[] | select(.name == \"$2\") | .state" 2>/dev/null)
		[ "$seen" = "$3" ]
	}
	settle() { # settle KEY VALUE
		must_api "set $1" PUT "/v1/config/instance/$1" "{\"value\":$2}"
	}
	runs_at() { # runs_at MACHINE NODE: the service moves there
		must_api "let the service run on $2" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$GAME\",\"patch\":{\"config\":{\"placement\":{\"nodes\":[\"$2\"]}}}}"
		apply
		wait_until "the service does not run on $1" runs_on "$GAME" "$2"
	}
	visitors() { # visitors ADDRESS WHEN: over TCP, and five and three hundred at once over UDP. Their datagrams are what fits
		# into the network between the two, games' usual ones, a whole Ethernet frame, and one no network takes whole
		wait_until "visitors do not get to the TCP port of $1 $2" knock tcp "$1:$TCP"
		for n in 5 300; do
			wait_until "$n visitors do not get to the UDP port of $1 $2" knock udp "$1:$UDP" "$n" 1200 1400 1472 4000
			echo "MEASURED  $2: $seen"
		done
	}
	game_is() { # game_is STATE
		seen=$(api GET "/v1/environments/$ENVIRONMENT/view" 2>/dev/null | pick ".resources[] | select(.id == \"$GAME\") | .status.state" 2>/dev/null)
		[ "$seen" = "$1" ]
	}
	passes_on() { # node-b sends the TCP port's visitors to the server, and not to the container that is about to stop
		seen=$(b sh -c 'find /var/lib/kild-agent -name routes.json -exec cat {} +' | pick ".l4Routes[] | select(.port == $TCP) | [.endpoints[].address] | join(\" \")")
		[ "$seen" = "$A_MESH:5100" ]
	}
	wakes() { # wakes tcp|told WHEN: the first visitor to node-b after the service fell asleep gets through, at the first try
		must_api "put the service to sleep" POST "/v1/resources/$GAME/sleep"
		wait_until "the service does not sleep" game_is sleeping
		wait_until "node-b does not send visitors of the sleeping service to A" passes_on
		port_is tcp listening "$B_IP:$TCP" || fail "the TCP port of the sleeping service is not said to be open" "$seen"
		began=$(date +%s)
		knock "$1" "$B_IP:$TCP" 60 || fail "the first visitor to node-b does not get through to the sleeping service $2" "$seen"
		echo "MEASURED  $2: the visitor who woke it had an answer after $(($(date +%s) - began)) s"
		wait_until "the service is not awake $2" game_is active
	}
	header() { # header true|false: whether the app is told who the visitor is; off is without the field, as the dashboard has it
		how=told also=',"proxyProtocol":true'
		[ "$1" = true ] || how=tcp also=
		must_api "change what the app is told of its visitors" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$GAME\",\"patch\":{\"config\":{\"domains\":[{\"host\":\"web.localhost\",\"port\":7000},{\"kind\":\"tcp\",\"host\":\"tcp.localhost\",\"port\":7000,\"publicPort\":$TCP,\"via\":\"node-b\"$also},{\"kind\":\"udp\",\"host\":\"udp.localhost\",\"port\":7001,\"publicPort\":$UDP,\"via\":\"node-b\"}]}}}"
		apply
		wait_until "a visitor to node-b does not get through with the PROXY header $1" knock "$how" "$B_IP:$TCP" 5
	}
	A_IP=$(ip_of "$A")

	step 300 "A service on A with a public TCP and a public UDP port: visitors get through"
	(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux timeout "$(left)" go build -trimpath -buildvcs=false -o "$WORK/knock" ./test/twonodes/knock) || fail "the visitors do not build (see above)"
	mkdir "$WORK/image" && cp "$WORK/knock" "$WORK/image/" && printf 'FROM scratch\nCOPY knock /knock\nCMD ["/knock", "serve", ":7000", ":7001"]\n' >"$WORK/image/Dockerfile"
	quietly docker build --tag "$NAME-knock" "$WORK/image" || fail "the service's image does not build (see above)"
	docker save "$NAME-knock" | quietly docker exec -i "$A" ctr -n two-nodes images import - || fail "the service's image did not get to A (see above)"
	docker image rm "$NAME-knock" >/dev/null
	push "docker.io/library/$NAME-knock:latest" there
	settle ui.forms.domains.tcp_host "\"$A_IP\""
	settle net.ports.via.check_interval 2000 # a port that nobody gets to says so soon
	settle net.ports.via.check_age 1000
	settle net.ports.via.retry 1000
	must_api "make a project" POST /v1/projects '{"name":"two-nodes"}'
	ENVIRONMENT=$(printf '%s' "$answer" | pick .environment.id) || fail "the new project has no environment" "$answer"
	# The website is there so that the server's own table has a route that node-b must not get.
	deploy game 127.0.0.1:5100/kild/two-nodes:1 "{\"placement\":{\"nodes\":[\"server\"]},\"domains\":[{\"host\":\"web.localhost\",\"port\":7000},{\"kind\":\"tcp\",\"host\":\"tcp.localhost\",\"port\":7000,\"publicPort\":$TCP},{\"kind\":\"udp\",\"host\":\"udp.localhost\",\"port\":7001,\"publicPort\":$UDP}]}"
	GAME=$ID
	apply
	wait_until "the service does not run on A" runs_on "$GAME" server
	visitors "$A_IP" "straight to A"
	wait_until "the TCP port is not said to be open" port_is tcp listening "$A_IP:$TCP"
	wait_until "Kild does not see that people get to the TCP port of A" server_is "$TCP/tcp" server reached
	server_is "$UDP/udp" server reached || fail "Kild does not see that people get to the UDP port of A" "$seen"

	step 120 "A firewall on A drops both ports: they say so, and Kild knows that node-b is reached"
	quietly docker exec -i "$A" nft -f - <<NFT || fail "could not close the ports of A (see above)"
table inet two_nodes {
	chain in {
		type filter hook input priority -300
		iifname "eth0" tcp dport $TCP drop
		iifname "eth0" udp dport $UDP drop
	}
}
NFT
	wait_until "the TCP port does not say that nobody gets to it" port_is tcp unreachable "$A_IP:$TCP"
	wait_until "the UDP port does not say that nobody gets to it" port_is udp unreachable "$A_IP:$UDP"
	for p in "$TCP/tcp" "$UDP/udp"; do
		server_is "$p" server not_reached || fail "Kild does not see that nobody gets to port $p of A" "$seen"
		server_is "$p" node-b reached || fail "Kild does not find out that people get to port $p of node-b" "$seen"
	done
	kild_a ports servers game "$TCP/tcp" -p two-nodes -e production --json | pick ".items[0] | .name == \"node-b\" and .address == \"$B_IP:$TCP\"" >/dev/null || fail "node-b is not the first choice" "$(kild_a ports servers game "$TCP/tcp" -p two-nodes -e production)"

	step 180 "Both ports open on node-b, beside its own web server: visitors get through there, and node-b gets nothing else"
	seen=$(b sh -c 'find /var/lib/kild-agent -name routes.json')
	[ -z "$seen" ] || fail "node-b has a router before it carries anything" "$seen"
	quietly docker cp "$WORK/knock" "$B:/usr/local/bin/knock" || fail "could not copy the program to B (see above)"
	docker exec -d "$B" sh -c 'knock serve :80 :10080 & exec knock serve :443 :10443'
	own_web() { # the ports of websites are the web server's and nobody else's
		seen=$(b ss -Hltnp '( sport = :80 or sport = :443 )')
		[ "$(printf '%s\n' "$seen" | grep -c '"knock"')" = 2 ] && [ "$(printf '%s\n' "$seen" | wc -l)" = 2 ]
	}
	wait_until "B's web server does not start" own_web
	quietly kild_a ports via game "$TCP/tcp" node-b -p two-nodes -e production --yes || fail "kild ports via failed (see above)"
	quietly kild_a ports via game "$UDP/udp" node-b -p two-nodes -e production --yes || fail "kild ports via failed (see above)"
	visitors "$B_IP" "through node-b"
	port_is tcp listening "$B_IP:$TCP" || fail "the TCP port is not said to be open on node-b" "$seen"
	port_is udp listening "$B_IP:$UDP" || fail "the UDP port is not said to be open on node-b" "$seen"
	quietly a nft delete table inet two_nodes || fail "could not open the ports of A again (see above)"
	knock tcp "$A_IP:$TCP" && fail "the TCP port is still open on A"
	knock udp "$A_IP:$UDP" 1 100 && fail "the UDP port is still open on A"
	seen=$(b sh -c 'find /var/lib/kild-agent -name routes.json -exec cat {} +' | pick '"\(.l4Routes | length) ports, websites: \(.httpRoutes // [] | length), certificates: \(.certificates // [] | length)"')
	[ "$seen" = "2 ports, websites: 0, certificates: 0" ] || fail "node-b has something else than the two ports it carries" "$seen"
	own_web || fail "node-b's own web server does not have ports 80 and 443 to itself" "$seen"
	A_MESH=$(kild_a nodes mesh --json | pick '.members[] | select(.id == "server") | .address')
	for header in 'X-Kild-Front: any' 'X-None: any'; do # what a router with websites asks the server for, and a certificate's challenge
		seen=$(b curl -s -o /dev/null -w '%{http_code}' --max-time 10 -H "$header" "http://$A_MESH:5100/.well-known/acme-challenge/any")
		[ "$seen" = 403 ] || fail "the server lets node-b ask for more than its ports ($header)" "It answered: $seen"
	done

	step 240 "The service moves to node-b and back: the address stays"
	runs_at B node-b
	visitors "$B_IP" "with the service on node-b itself"
	runs_at A server
	visitors "$B_IP" "with the service back on A"

	step 300 "The service sleeps: a visitor to node-b wakes it, and from then on node-b sends straight to it"
	wakes tcp "through node-b"
	visitors "$B_IP" "after it woke up"
	seen=$(b bash -c 'exec 3<>/dev/tcp/$1/5100; printf "PROXY TCP4 192.0.2.1 192.0.2.2 1 %s\r\n\r\n" "$2" >&3; timeout 5 head -c 100 <&3' port "$A_MESH" "$TCP")
	case $seen in *"400 Bad Request"*) ;; *) fail "the server takes another header than the one its routers send" "$seen" ;; esac
	header true
	wakes told "and the app is told who it was"
	header false

	step 300 "Paused while it sleeps (D466), it keeps its UDP port on node-b, and a visitor there wakes it"
	pauses() { # pauses true|false: whether it keeps its containers while it sleeps; applies as it is staged
		must_api "set whether the service is paused when it sleeps" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$GAME\",\"patch\":{\"config\":{\"pauseWhenSleeping\":$1}}}"
	}
	is_paused() {
		seen=$(api GET "/v1/environments/$ENVIRONMENT/view" 2>/dev/null | pick ".resources[] | select(.id == \"$GAME\") | .status | .state + \": \" + .message" 2>/dev/null)
		case $seen in "sleeping: Asleep, paused"*) ;; *) return 1 ;; esac
	}
	pauses true
	must_api "put the service to sleep" POST "/v1/resources/$GAME/sleep"
	wait_until "the service does not sleep" game_is sleeping
	is_paused || fail "the service was stopped and not paused" "$seen"
	sleep 6 # node-b tries the port from outside in that time (net.ports.via.check_interval)
	is_paused || fail "something else than a visitor woke the paused service" "$seen"
	port_is udp listening "$B_IP:$UDP" || fail "the UDP port of the paused service is not said to be open" "$seen"
	knock udp "$B_IP:$UDP" 1 100 || fail "a UDP visitor to node-b does not get through to the paused service" "$seen"
	echo "MEASURED  while it was paused: $seen"
	wait_until "the service is not awake" game_is active
	pauses false

	step 600 "No UDP gets through between A and B any more: the ports go on over the connection node-b has (D427)"
	for m in "$A $B_IP" "$B $A_IP"; do
		quietly docker exec -i "${m% *}" nft -f - <<NFT || fail "could not shut UDP between the machines (see above)"
table inet two_nodes {
	chain in { type filter hook input priority -300; ip saddr ${m#* } meta l4proto udp drop; }
	chain out { type filter hook output priority -300; ip daddr ${m#* } meta l4proto udp drop; }
}
NFT
	done
	began=$(date +%s)
	wait_until "the packets between A and B do not go another way" path_is carried
	echo "MEASURED  the packets go over TCP $(($(date +%s) - began)) s after UDP was shut"
	visitors "$B_IP" "with UDP shut between the two"
	wakes tcp "with UDP shut between the two"
	for m in "$A" "$B"; do quietly docker exec "$m" nft delete table inet two_nodes || fail "could not open $m again (see above)"; done
	wait_until "the path between A and B does not become direct again" path_is direct

	step 120 "Kild is stopped on A: the ports on node-b go on"
	quietly a systemctl stop kild || fail "the server does not stop (see above)"
	visitors "$B_IP" "while Kild is stopped"
	quietly a systemctl start kild || fail "the server does not start again (see above)"
	wait_until "node-b did not come back after the server's stop" node_is ready
	wait_until "the TCP port is not said to be open after the server's stop" port_is tcp listening "$B_IP:$TCP"

	step $((HEARTBEAT + 180)) "node-b is powered off and on: its ports say so, and work again by themselves"
	docker kill "$B" >/dev/null || fail "could not power B off (see above)"
	wait_until "the TCP port does not say that node-b is away" port_is tcp unreachable "$B_IP:$TCP"
	docker start "$B" >/dev/null || fail "could not power B on (see above)"
	[ "$(ip_of "$B")" = "$B_IP" ] || fail "Docker gave B another address, so nothing after this would prove anything" "$(ip_of "$B")"
	wait_until "node-b is not ready again" node_is ready
	visitors "$B_IP" "after node-b was off"
	wait_until "the TCP port is not said to be open after node-b was off" port_is tcp listening "$B_IP:$TCP"

	step 90 "Both open on A again, and node-b listens no more"
	quietly kild_a ports via game "$TCP/tcp" --here -p two-nodes -e production --yes || fail "kild ports via --here failed (see above)"
	quietly kild_a ports via game "$UDP/udp" --here -p two-nodes -e production --yes || fail "kild ports via --here failed (see above)"
	visitors "$A_IP" "straight to A again"
	closed() { ! knock tcp "$B_IP:$TCP" && ! knock udp "$B_IP:$UDP" 1 100; }
	wait_until "node-b still listens on the ports" closed

	step 150 "Another program on node-b has the port: Kild says so, and opens it there by itself once that one is gone"
	docker exec -d "$B" sh -c 'echo $$ >/run/knock.pid; exec knock serve "$1" "$2"' sh ":$TCP" ":$UDP"
	wait_until "Kild does not see that another program on node-b has the port" server_is "$TCP/tcp" node-b taken
	kild_a ports via game "$TCP/tcp" node-b -p two-nodes -e production --yes >/dev/null 2>&1 && fail "kild ports via takes a server where the port is taken"
	# As somebody does who will stop that program next.
	must_api "open the TCP port on node-b all the same" POST "/v1/environments/$ENVIRONMENT/changeset/changes" "{\"op\":\"update\",\"resourceId\":\"$GAME\",\"patch\":{\"config\":{\"domains\":[{\"host\":\"web.localhost\",\"port\":7000},{\"kind\":\"tcp\",\"host\":\"tcp.localhost\",\"port\":7000,\"publicPort\":$TCP,\"via\":\"node-b\"},{\"kind\":\"udp\",\"host\":\"udp.localhost\",\"port\":7001,\"publicPort\":$UDP}]}}}"
	wait_until "the TCP port does not say that node-b cannot open it" port_is tcp error "$B_IP:$TCP"
	b sh -c 'kill "$(cat /run/knock.pid)"' || fail "could not stop the program on B (see above)"
	wait_until "node-b does not open the port that is free again" port_is tcp listening "$B_IP:$TCP"
	knock tcp "$B_IP:$TCP" || fail "a visitor does not get through node-b" "$seen"

	echo
	echo "two-nodes: all $N steps passed in $(($(date +%s) - BEGAN)) s"
	exit 0
fi

# ---- over HTTP, and over TCP (D425 to D429) ----

if [ "$http" = 1 ]; then
	uses() { # uses tcp|http: how node-b is connected
		seen=$(kild_a nodes show node-b --json 2>/dev/null | pick 'if .state == "ready" then .via else .state end' 2>/dev/null)
		[ "$seen" = "$1" ]
	}
	uses http || fail "node-b is not connected over HTTP" "$seen"
	kild_a nodes list | grep -q 'node-b .* HTTP ' || fail "kild nodes list does not say that node-b uses HTTP" "$(kild_a nodes list)"
	b timeout 5 bash -c 'exec 3<>/dev/tcp/$1/7443' port "$(ip_of "$A")" >/dev/null 2>&1 && fail "B reaches port 7443 of A, so nothing here proves anything"

	step 300 "A service on node-b from an image in the server's own registry answers through the server's router"
	# Random data, so that nothing makes it smaller on the way.
	printf 'FROM %s\nRUN head -c %s /dev/urandom >/big\n' "$WEB_IMAGE" "$((BIG_MIB * 1024 * 1024))" | quietly docker build --tag "$NAME-big" - || fail "the big image does not build (see above)"
	docker save "$NAME-big" | quietly docker exec -i "$A" ctr -n two-nodes images import - || fail "the big image did not get to A (see above)"
	docker image rm "$NAME-big" >/dev/null
	push "docker.io/library/$NAME-big:latest" there
	must_api "make a project" POST /v1/projects '{"name":"two-nodes"}'
	ENVIRONMENT=$(printf '%s' "$answer" | pick .environment.id) || fail "the new project has no environment" "$answer"
	deploy far 127.0.0.1:5100/kild/two-nodes:1 '{"placement":{"nodes":["node-b"]},"healthcheckPath":"/","domains":[{"host":"web.localhost","port":80}]}'
	FAR=$ID
	# Without a check, which would ask the port of its domain, and it has none.
	deploy near "$WEB_IMAGE" '{"placement":{"nodes":["server"]}}'
	NEAR=$ID
	apply
	wait_until "the service far does not run on node-b" runs_on "$FAR" node-b
	wait_until "the service near does not run on the server" runs_on "$NEAR" server
	wait_until "the service on node-b does not answer on A" answers http://web.localhost/
	b grep -rqF 'http://127.0.0.1:' /etc/containerd/certs.d || fail "node-b does not pull images over its connection to the server" "$(b sh -c 'grep -r "^.host" /etc/containerd/certs.d')"
	LAYER=$(a curl -fsS -H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' http://127.0.0.1:5100/v2/kild/two-nodes/manifests/1 | pick '.layers | max_by(.size) | .digest') ||
		fail "the registry has no manifest of the big image"
	# takes WAY: how long the image's big layer takes, three times, from where containerd on node-b gets it now.
	takes() {
		seen=$(b_sh "$LAYER" <<'SH'
set -eu
login=$(grep -rl 'Written by Kild' /etc/containerd/certs.d)
at=$(sed -n 's/^server = "\(.*\)"$/\1/p' "$login")
auth=$(sed -n 's/^ *Authorization = "\(.*\)"$/\1/p' "$login")
for _ in 1 2 3; do curl -fsS -H "Authorization: $auth" -o /dev/null -w '%{size_download} %{time_total}\n' "$at/v2/kild/two-nodes/blobs/$1"; done
SH
		) || fail "node-b does not get the image" "$seen"
		printf '%s\n' "$seen" | awk -v way="$1" '{printf "MEASURED  %s: %d MiB in %.2f s, %d MiB/s\n", way, $1/1048576, $2, $1/1048576/$2}'
	}
	takes HTTP

	step 90 "Services on the two machines call each other by name"
	# inside SERVICE COMMAND: $seen is what it prints in the service's container
	inside() { seen=$(api POST "/v1/resources/$1/exec" "{\"command\":\"$2\"}" 2>/dev/null | pick 'if .exitCode == 0 then .stdout else error end' 2>/dev/null); }
	calls() { inside "$1" "curl -sS --max-time 5 http://$2.internal/" && case $seen in *nginx*) ;; *) return 1 ;; esac }
	wait_until "the service on the server does not reach the one on node-b" calls "$NEAR" far
	wait_until "the service on node-b does not reach the one on the server" calls "$FAR" near

	step 180 "The proxy restarts in the middle of a download between them: it goes on"
	inside "$NEAR" 'cd /usr/share/nginx/html && head -c 60000000 /dev/urandom >big && md5sum <big' || fail "could not write a file to download"
	SUM=$seen
	# On its own, as the call that starts it goes over the connection that is about to be cut.
	inside "$FAR" 'rm -f /tmp/sum; (curl -sS --limit-rate 4M http://near.internal/big | md5sum >/tmp/part; mv /tmp/part /tmp/sum) >/dev/null 2>&1 &' || fail "could not start the download"
	sleep 4
	inside "$FAR" 'ls /tmp/sum' && fail "the download was over before the proxy restarted, so it proves nothing"
	quietly docker restart --time 0 "$P" || fail "the proxy does not restart (see above)"
	since=$(date +%s)
	wait_until "the service on node-b does not answer after the proxy's restart" answers http://web.localhost/
	echo "answers again $(($(date +%s) - since)) s after the restart"
	arrived() { inside "$FAR" 'cat /tmp/sum' && [ "$seen" = "$SUM" ]; }
	wait_until "the download did not arrive whole" arrived
	node_is ready || fail "node-b is not ready after the proxy's restart" "$seen"

	step 120 "The server restarts: node-b comes back the same way"
	quietly a systemctl restart kild || fail "the server does not restart (see above)"
	wait_until "node-b did not come back after the server's restart" node_is ready
	wait_until "the service on node-b does not answer after the server's restart" answers http://web.localhost/
	uses http || fail "node-b is connected another way after the server's restart" "$seen"

	# shut MACHINE RULE: drops UDP and does RULE with what comes to port 7443
	shut() {
		quietly docker exec -i "$1" nft -f - <<NFT || fail "could not change the firewall of $1 (see above)"
table inet two_nodes
delete table inet two_nodes
table inet two_nodes {
	chain in {
		type filter hook input priority -300
		iifname != "lo" udp sport != 53 udp dport != 53 drop
		$2
	}
	chain out {
		type filter hook output priority -300
		oifname != "lo" udp sport != 53 udp dport != 53 drop
	}
}
NFT
	}
	step 180 "TCP gets through now: node-b stays on HTTP, and goes over when somebody says so"
	quietly docker network connect "$NAME" "$B" || fail "B did not get into A's network (see above)"
	for m in "$A" "$B"; do shut "$m" ''; done
	b timeout 5 bash -c 'exec 3<>/dev/tcp/kild-a/7680' >/dev/null 2>&1 || fail "B does not reach A directly, so nothing after this would prove anything"
	b timeout 5 bash -c 'exec 3<>/dev/tcp/kild-a/7443' >/dev/null 2>&1 && fail "port 7443 is open on A although no machine uses TCP"
	sleep 15
	uses http || fail "node-b does not use HTTP any more, and nobody said so" "$seen"
	kild_a nodes set node-b --via tcp --at 192.0.2.1 >"$WORK/out" 2>&1 && fail "node-b went over to an address where nothing is" "$(cat "$WORK/out")"
	tr -s ' \n' ' ' <"$WORK/out" | grep -q 'It stays on HTTP' || fail "kild does not say that node-b stays on HTTP" "$(cat "$WORK/out")"
	uses http || fail "a change that failed did not leave node-b as it was" "$seen"
	quietly kild_a nodes set node-b --via tcp --at kild-a || fail "kild nodes set --via tcp failed (see above)"
	wait_until "node-b does not use TCP" uses tcp
	wait_until "the service on node-b does not answer over TCP" answers http://web.localhost/
	path_is carried || fail "the packets go another way although UDP is shut" "$seen"
	takes TCP

	step 240 "TCP is shut again: node-b says so and waits, and goes on over HTTP when somebody says so"
	shut "$A" 'iifname != "lo" tcp dport 7443 reject with tcp reset'
	says_blocked() {
		seen=$(kild_a nodes show node-b --json 2>/dev/null | pick '.via + " " + .blocked.reason' 2>/dev/null)
		case $seen in "tcp kild-a:7443 refused the connection"*) ;; *) return 1 ;; esac
	}
	wait_until "node-b does not say that TCP is shut" says_blocked
	sleep 15
	says_blocked || fail "node-b went over by itself" "$seen"
	quietly kild_a nodes set node-b --via http || fail "kild nodes set --via http failed (see above)"
	wait_until "node-b does not go on over HTTP" uses http
	wait_until "the service on node-b does not answer over HTTP" answers http://web.localhost/

	step 240 "UDP gets through: packets and images go directly, whichever way node-b is connected"
	for m in "$A" "$B"; do quietly docker exec "$m" nft delete table inet two_nodes || fail "could not open $m (see above)"; done
	wait_until "the path between A and B does not become direct" path_is direct
	uses http || fail "node-b does not use HTTP any more, and nobody said so" "$seen"
	pulls_directly() { seen=$(b sh -c 'grep -rh "^server = " /etc/containerd/certs.d') && case $seen in *127.0.0.1*) return 1 ;; esac }
	wait_until "node-b still pulls images over its connection" pulls_directly
	takes "directly, by UDP"
	quietly docker stop --time 0 "$P" || fail "the proxy does not stop (see above)"
	wait_until "the service on node-b does not answer without the proxy" answers http://web.localhost/
	sleep 5 # longer than deploy.supervise.interval: the server knows by then that node-b is silent
	wait_until "the service on the server does not reach the one on node-b without the proxy" calls "$NEAR" far
	quietly docker start "$P" || fail "the proxy does not start again (see above)"
	wait_until "node-b did not come back with the proxy" uses http

	echo
	echo "two-nodes: all $N steps passed in $(($(date +%s) - BEGAN)) s"
	exit 0
fi

step 180 "A sandbox on node-b runs there and not on A"
must_api "make a project" POST /v1/projects '{"name":"two-nodes"}'
ENVIRONMENT=$(printf '%s' "$answer" | pick .environment.id) || fail "the new project has no environment" "$answer"
must_api "start a sandbox on node-b" POST "/v1/environments/$ENVIRONMENT/sandboxes" "{\"name\":\"box\",\"image\":\"$BOX_IMAGE\",\"node\":\"node-b\"}"
BOX=$(printf '%s' "$answer" | pick .id) || fail "the new sandbox has no id" "$answer"
box_runs() {
	seen=$(api GET "/v1/sandboxes/$BOX" 2>/dev/null | pick '.state + " on " + .nodeName' 2>/dev/null)
	[ "$seen" = "running on node-b" ]
}
wait_until "the sandbox does not run on node-b" box_runs
in_box 'echo two-nodes >/root/proof'
proof_is_there
PROCESS=$(box_process)
[ -n "$PROCESS" ] || fail "the sandbox has no process on B"
b grep -q "/k-$BOX\$" "/proc/${PROCESS% *}/cgroup" || fail "the sandbox's process is not in a cgroup with its container's name, so nobody could tell when a GPU it has is free (core/gpu)"
a ctr -n kild-gvisor containers ls -q | grep -qF "$BOX" && fail "the sandbox is on A too, and it was asked for on node-b"
echo "sandbox $BOX is process ${PROCESS% *} on B"

# ---- the network between the two ----

if [ "$mesh" = 1 ]; then
	step 120 "A and B share a network"
	wait_until "A and B have no direct path" path_is direct
	quietly kild_a nodes mesh || fail "kild nodes mesh failed (see above)"

	step 180 "node-b runs an image from the registry on A"
	push "$BOX_IMAGE"
	must_api "start a sandbox from that image" POST "/v1/environments/$ENVIRONMENT/sandboxes" '{"name":"own","image":"127.0.0.1:5100/kild/two-nodes:1","node":"node-b"}'
	FIRST=$BOX
	BOX=$(printf '%s' "$answer" | pick .id) || fail "the new sandbox has no id" "$answer"
	wait_until "the sandbox from the server's own image does not run on node-b" box_runs

	step 60 "A, where the router is, reaches a port in a sandbox on B"
	in_box 'ip -4 -o addr show eth0'
	BOX_IP=$(printf '%s' "$said" | sed -n 's/.* inet \([0-9.]*\).*/\1/p')
	[ -n "$BOX_IP" ] || fail "the sandbox has no address" "$said"
	in_box '(while true; do echo two-nodes | nc -l -p 8080; done) >/dev/null 2>&1 &'
	port_answers() {
		seen=$(a bash -c 'exec 3<>"/dev/tcp/$1/8080" && timeout 5 head -n 1 <&3' port "$BOX_IP" 2>&1)
		[ "$seen" = two-nodes ]
	}
	wait_until "A does not reach $BOX_IP:8080 on B" port_answers
	# From anywhere else on B's side of the tunnel nothing of A is open but the registry, and that asks for a login.
	# What is refused gets no answer, and waiting for one takes minutes.
	A_MESH=$(kild_a nodes mesh --json | pick '.members[] | select(.id == "server") | .address')
	[ -n "$A_MESH" ] || fail "the server has no address in the network between nodes"
	a bash -c 'exec 3<>/dev/tcp/$1/7680' port "$A_MESH" >/dev/null 2>&1 || fail "A itself does not answer on $A_MESH:7680, so trying it from B would prove nothing"
	b timeout 5 bash -c 'exec 3<>/dev/tcp/$1/7680' port "$A_MESH" >/dev/null 2>&1 && fail "B reaches the server's own port 7680 through the tunnel"
	b bash -c 'exec 3<>/dev/tcp/$1/5100' port "$A_MESH" >/dev/null 2>&1 || fail "B does not reach the registry on $A_MESH:5100, so the refusal before it proves nothing"
	must_api "delete the second sandbox" DELETE "/v1/sandboxes/$BOX"
	BOX=$FIRST
fi

# ---- what must not hurt it ----

step 120 "The server is killed (kill -9): the sandbox keeps running"
OLD=$(a systemctl show --property MainPID --value kild)
a kill -9 "$OLD" || fail "could not kill the server, process '$OLD'"
wait_until "the server did not start again" server_is_back
wait_until "node-b did not come back after the server's crash" node_is ready
same_box "through the server's crash"
proof_is_there

step $((HEARTBEAT + 30)) "Packets between A and B vanish: node-b is unreachable, the sandbox keeps running"
# Dropped on A in both directions: neither side gets an error, so only the missing heartbeats can tell.
quietly a_sh "$B_IP" <<'SH' || fail "could not cut the link (see above)"
nft -f - <<NFT
table inet two_nodes {
	chain from_b { type filter hook input priority -300; ip saddr $1 drop; }
	chain to_b { type filter hook output priority -300; ip daddr $1 drop; }
}
NFT
SH
wait_until "node-b does not count as unreachable, $HEARTBEAT seconds after its last heartbeat" node_is unreachable
same_box "while its node was unreachable"

step 120 "The link is back: node-b is ready again"
quietly a nft delete table inet two_nodes || fail "could not restore the link (see above)"
wait_until "node-b did not come back after the link did" node_is ready
same_box "through the cut link"
proof_is_there

step 60 "The join token works only once"
if b_sh >"$WORK/out" 2>&1 <<SH; then
KILD_AGENT_STATE_DIR=/run/two-nodes-again kild agent join - --server kild-a --wait 0 <<'TOKEN'
$JOIN_TOKEN
TOKEN
SH
	fail "a used join token was accepted a second time" "$(cat "$WORK/out")"
fi
# The CLI wraps its lines.
tr -s ' \n' ' ' <"$WORK/out" | grep -q 'already used' || fail "the used join token was refused for another reason" "$(cat "$WORK/out")"
nodes_are 2 || fail "there are $seen machines after the refused join, instead of the server and node-b"

# ---- and out again ----

step 120 "Drain node-b"
quietly kild_a nodes drain node-b --yes || fail "kild nodes drain failed (see above)"
wait_until "node-b is not drained" node_is drained
now=$(box_process)
[ -z "$now" ] || fail "node-b says it is drained, and the sandbox still runs there" "Process and start time: $now"

agent_is_refused() {
	seen=$(b kild agent status 2>&1 | grep -A 2 'node of another Kild')
	case $seen in *refused*) ;; *) return 1 ;; esac
}
step 120 "Remove node-b: its sandbox is gone, and its agent stays out"
quietly kild_a nodes remove node-b --yes || fail "kild nodes remove failed (see above)"
nodes_are 1 || fail "there are $seen machines after the removal, instead of only the server"
api GET "/v1/sandboxes/$BOX" >"$WORK/out" 2>"$WORK/err" && fail "the sandbox is still there after its node was removed" "$(cat "$WORK/out")"
grep -q '"status": *404' "$WORK/err" || fail "the removed sandbox answers something else than not found" "$(cat "$WORK/err")"
b ctr -n kild-gvisor containers ls -q | grep -qF "$BOX" && fail "the sandbox's container is still on B"
wait_until "the agent on B does not say that it was refused" agent_is_refused
quietly b systemctl restart kild-agent || fail "the agent on B does not start again (see above)"
wait_until "the agent on B was not refused after its restart" agent_is_refused
nodes_are 1 || fail "the removed node came back: there are $seen machines"

if [ "$mesh" = 1 ]; then
	step 90 "One machine again: no network between nodes is left"
	wait_until "A keeps its side of the network between nodes" no_tunnel "$A"
	quietly b kild agent leave --yes || fail "kild agent leave failed (see above)"
	wait_until "B keeps its side of the network between nodes" no_tunnel "$B"
	b sh -c 'grep -rl "Written by Kild" /etc/containerd/certs.d 2>/dev/null' && fail "B keeps the login of the registry on A"
fi

echo
echo "two-nodes: all $N steps passed in $(($(date +%s) - BEGAN)) s"
