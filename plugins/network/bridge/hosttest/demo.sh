#!/bin/sh
# The net agent's end-to-end demo on a Linux host, as root. Build first:
#   GOOS=linux GOARCH=amd64 go build -o bin/linux/net/demo ./plugins/network/bridge/hosttest/demo
set -u
HERE="$(cd "$(dirname "$0")" && pwd)"; BIN="$HERE/../../../../bin/linux/net"
D=/tmp/kild-net; mkdir -p $D; cp "$BIN/demo" $D/ && chmod +x $D/demo
trap 'sh "$HERE/cleanup.sh" kild-net-' EXIT
$D/demo
