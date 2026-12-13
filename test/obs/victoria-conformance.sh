#!/bin/sh
# Runs o/victoria's telemetry conformance on the Linux test host (docs/23: obs
# owns ports 20000-20099 and the kild-obs- prefix). Binaries are cached in
# /var/lib/kild-obs/bin; the data directory is wiped before and after.
#   GOOS=linux GOARCH=amd64 go test -c -o bin/linux/kild-obs-victoria.test ./plugins/telemetry/victoria/
#   wsl -d Ubuntu -u root -- sh test/obs/victoria-conformance.sh
set -eu
here=$(cd "$(dirname "$0")/../.." && pwd)
data=/var/lib/kild-obs/victoria
cleanup() {
	for p in $(cat "$data"/*.pid 2>/dev/null); do kill "$p" 2>/dev/null || true; done
	sleep 1
	rm -rf "$data"
}
trap cleanup EXIT
cleanup
mkdir -p "$data" /var/lib/kild-obs/bin
export KILD_VICTORIA_CONFIG="{\"logsPort\":20001,\"metricsPort\":20002,\"tracesPort\":20003,\"dataDir\":\"$data\",\"binDir\":\"/var/lib/kild-obs/bin\",\"mode\":\"${MODE:-light}\"}"
"$here/bin/linux/kild-obs-victoria.test" -test.run TestConformance -test.v -test.timeout 20m "$@" 2>&1 | grep -E -- "^\s*--- |FAIL|ok|panic|conformance.go|telemetry" | head -80
