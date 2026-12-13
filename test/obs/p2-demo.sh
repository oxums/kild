#!/bin/sh
# P2 observability demo on the WSL test host (root). Ports 20001-20020, data in
# /var/lib/kild-obs/p2demo (removed by the test), binaries cached in /var/lib/kild-obs/bin.
# Build first (from the repo, on Windows):
#   GOOS=linux GOARCH=amd64 go test -c -o bin/linux/kild-obs-api.test ./core/api/
#   GOOS=linux GOARCH=amd64 go build -o bin/linux/kild-obs-otel-demo ./test/obs/otel-demo
set -eu
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p /var/lib/kild-obs/bin /tmp/kild-obs-p2
cp "$repo/bin/linux/kild-obs-api.test" "$repo/bin/linux/kild-obs-otel-demo" /tmp/kild-obs-p2/
chmod +x /tmp/kild-obs-p2/*
trap 'rm -rf /tmp/kild-obs-p2 /var/lib/kild-obs/p2demo' EXIT
cd /tmp/kild-obs-p2
KILD_OBS_P2_DEMO=1 KILD_OBS_DEMO_BIN=/var/lib/kild-obs/bin KILD_OBS_DEMO_APP=/tmp/kild-obs-p2/kild-obs-otel-demo KILD_OBS_DEMO_MODE="${1:-light}" \
  ./kild-obs-api.test -test.run 'TestObservabilityP2Demo$' -test.v -test.timeout 10m 2>&1 | grep -v "^20[0-9][0-9]/" 
