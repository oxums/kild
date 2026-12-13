#!/bin/sh
# Agent demo on a Linux test host, as root:
#   pull nginx:alpine, run it with a v/dir volume, restart the agent,
#   check the container kept running and was re-adopted.
# usage: demo.sh <path to a linux kild binary>
# Everything lives under /var/lib/kild-runtime/demo, containerd namespace
# kild-runtime and cgroup /kild-runtime; cleanup.sh removes it all.
set -eu
KILD=$1
D=/var/lib/kild-runtime/demo
mkdir -p "$D"
export KILD_AGENT_SOCKET_PATH=$D/agent.sock KILD_AGENT_SOCKET_GROUP=root KILD_AGENT_STATE_DIR=$D/state \
	KILD_AGENT_CONTAINERD_NAMESPACE=kild-runtime KILD_AGENT_CGROUP_PARENT=/kild-runtime \
	KILD_AGENT_VOLUMES_DIR=$D/volumes KILD_IMAGE_PULL_MIN_FREE_GIB=0.5
CFG="--config $D/none.yaml"

start_agent() {
	"$KILD" agent $CFG >>"$D/agent.log" 2>&1 &
	echo $! >"$D/agent.pid"
	i=0
	until "$KILD" agent status $CFG >/dev/null 2>&1; do
		i=$((i + 1))
		[ $i -gt 50 ] && { echo "agent did not start:"; tail -20 "$D/agent.log"; exit 1; }
		sleep 0.2
	done
}
stop_agent() { kill "$(cat "$D/agent.pid")"; while kill -0 "$(cat "$D/agent.pid")" 2>/dev/null; do sleep 0.2; done; }
call() { # call <component> <service/method> <json>
	curl -sS --fail-with-body --unix-socket "$D/agent.sock" -H "Authorization: Bearer $(cat "$D/state/agent.token")" \
		-H 'Content-Type: application/json' -d "$3" "http://kild-agent/components/$1/$2"
}
field() { python3 -c "import json,sys; d=json.load(sys.stdin); print(eval('d'+sys.argv[1]))" "$1"; }

start_agent
"$KILD" agent status $CFG
"$KILD" agent images pull nginx:alpine $CFG

call dir kild.volume.v1.VolumeService/Create '{"spec":{"volumeId":"demo-site","sizeBytes":"104857600"}}' >/dev/null
GEN=$(call dir kild.volume.v1.VolumeService/Attach '{"volumeId":"demo-site","workloadId":"kild-runtime-demo"}' | field "['lease']['generation']")
echo "<h1>served from a v/dir volume</h1>" >"$D/volumes/demo-site/data/index.html"
APPLY='{"spec":{"workloadId":"kild-runtime-demo","image":{"ref":"nginx:alpine"},"resources":{"memoryBytes":"134217728"},
 "mounts":[{"volumeId":"demo-site","name":"site","path":"/usr/share/nginx/html","leaseGeneration":"'$GEN'"}]}}'
H=$(call container kild.container.v1.ContainerService/Apply "$APPLY" | field "['workload']['handle']")
i=0
while :; do
	W=$(call container kild.container.v1.ContainerService/List '{}')
	echo "$W" | grep -q WORKLOAD_STATE_RUNNING && break
	i=$((i + 1)); [ $i -gt 150 ] && { echo "not running: $W"; exit 1; }
	sleep 0.2
done
BEFORE=$(echo "$W" | field "['workloads'][0]['startedAtMs']")
PID=$(ctr -n kild-runtime tasks ls | awk -v h="$H" '$1==h{print $2}')
echo "running: handle=$H pid=$PID startedAtMs=$BEFORE"
ctr -n kild-runtime tasks exec --exec-id demo "$H" wget -qO- http://127.0.0.1/ | grep -q 'v/dir volume' && echo "nginx serves the volume"

echo "restarting the agent (and with it c/container and v/dir)..."
stop_agent
kill -0 "$PID" && echo "workload process $PID still alive while the agent is down"
start_agent
W=$(call container kild.container.v1.ContainerService/List '{}')
AFTER=$(echo "$W" | field "['workloads'][0]['startedAtMs']")
STATE=$(echo "$W" | field "['workloads'][0]['state']")
PID2=$(ctr -n kild-runtime tasks ls | awk -v h="$H" '$1==h{print $2}')
echo "after restart: state=$STATE pid=$PID2 startedAtMs=$AFTER"
[ "$STATE" = WORKLOAD_STATE_RUNNING ] && [ "$PID" = "$PID2" ] && [ "$BEFORE" = "$AFTER" ] || { echo "FAIL: not re-adopted"; exit 1; }
echo "DEMO OK"
