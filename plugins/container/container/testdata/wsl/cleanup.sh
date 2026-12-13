#!/bin/sh
# Removes everything the runtime agent's tests and demo create on a shared
# test host: containerd namespaces kild-runtime*, cgroups kild-runtime*,
# /var/lib/kild-runtime* and agent processes started by demo.sh.
# Run as root: wsl -d Ubuntu -u root -- sh testdata/wsl/cleanup.sh
set -u
[ -f /var/lib/kild-runtime/demo/agent.pid ] && kill "$(cat /var/lib/kild-runtime/demo/agent.pid)" 2>/dev/null
for ns in $(ctr namespaces ls -q 2>/dev/null | grep '^kild-runtime'); do
	for t in $(ctr -n "$ns" tasks ls -q 2>/dev/null); do ctr -n "$ns" tasks kill -s SIGKILL "$t" 2>/dev/null; done
	sleep 1
	for t in $(ctr -n "$ns" tasks ls -q 2>/dev/null); do ctr -n "$ns" tasks delete -f "$t" 2>/dev/null; done
	for c in $(ctr -n "$ns" containers ls -q 2>/dev/null); do ctr -n "$ns" containers delete "$c" 2>/dev/null; done
	for s in $(ctr -n "$ns" snapshots ls 2>/dev/null | awk 'NR>1{print $1}'); do ctr -n "$ns" snapshots rm "$s" 2>/dev/null; done
	for i in $(ctr -n "$ns" images ls -q 2>/dev/null); do ctr -n "$ns" images rm "$i" >/dev/null 2>&1; done
	ctr -n "$ns" content ls -q 2>/dev/null | xargs -r ctr -n "$ns" content rm >/dev/null 2>&1
	for l in $(ctr -n "$ns" leases ls -q 2>/dev/null); do ctr -n "$ns" leases rm "$l" 2>/dev/null; done
	# containerd garbage-collects content asynchronously; retry for a few seconds.
	n=0; until ctr namespaces rm "$ns" >/dev/null 2>&1; do n=$((n + 1)); [ $n -gt 10 ] && { echo "namespace $ns not empty: ctr -n $ns images ls; rerun after a minute"; break; }; sleep 1; done
done
# Deepest cgroups first; only empty ones can go.
find /sys/fs/cgroup -maxdepth 4 -depth -type d -path '*/kild-runtime*' -exec rmdir {} \; 2>/dev/null
for d in /var/lib/kild-runtime*; do [ -e "$d" ] && rm -rf "$d"; done
echo "left over:"
ctr namespaces ls -q | grep '^kild-runtime' || true
ls -d /sys/fs/cgroup/kild-runtime* /var/lib/kild-runtime* 2>/dev/null || true
