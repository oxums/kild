#!/bin/sh
# Runs net/bridge's conformance suite on a Linux host as root, through the
# process-mode handshake, then cleans up. Build first, from the repo root:
#   GOOS=linux GOARCH=amd64 go build -o bin/linux/net/net-bridge ./plugins/network/bridge/cmd/net-bridge
#   GOOS=linux GOARCH=amd64 go build -o bin/linux/net/kild ./cmd/kild
#   wsl -d Ubuntu -u root -- sh plugins/network/bridge/hosttest/conformance.sh
# Its egress tables and marks are its own, so another Kild on the host keeps its paths.
set -u
HERE="$(cd "$(dirname "$0")" && pwd)"; BIN="$HERE/../../../../bin/linux/net"
D=/tmp/kild-net; mkdir -p $D; cp "$BIN/net-bridge" "$BIN/kild" $D/ && chmod +x $D/*
trap 'sh "$HERE/cleanup.sh" kild-net-' EXIT
cd $D && ./kild conformance --config '{"namePrefix":"kild-net-","ipv4Pool":"10.98.0.0/16","minIntervalMillis":50,"egressTableBase":7900,"egressMarkBase":20900}' ./net-bridge
