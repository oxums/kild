#!/usr/bin/env bash
# `just dev-real`: Kild with its real components, to try the product end to end
# (deploy a repo or an image, open its URL, read real logs and metrics). `just dev`
# stays the fast UI loop on fake components.
#
# On Windows it builds the dashboard and a Linux kild with it embedded, then
# installs that into WSL with the production installer, as its own systemd
# units (scripts/dev-real-wsl.sh). On Linux it installs on this machine. Reruns
# upgrade in place and keep the data.
#
# Usage: scripts/dev-real.sh [up|status|logs|stop|start|uninstall]   (default: up)
# Settings (env): KILD_DEV_DISTRO (WSL distro, default Ubuntu), KILD_DEV_NAME (kild-dev),
#   KILD_DEV_PORT (7780), KILD_DEV_NET_PREFIX (kild-dev-), KILD_DEV_SKIP_WEB=1 (reuse web/dist)
set -euo pipefail

action=${1:-up}
repo=$(cd "$(dirname "$0")/.." && pwd)
distro=${KILD_DEV_DISTRO:-Ubuntu}
windows=0
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) windows=1 ;; esac

fail() { printf '✗ %s\n' "$*" >&2; exit 1; }

# Runs dev-real-wsl.sh as root: in WSL from Windows, with sudo on Linux.
inner() {
	if [ "$windows" = 1 ]; then
		command -v wsl.exe >/dev/null || fail "wsl.exe not found.
  Why: on Windows the real components run in WSL. Fix: wsl --install -d Ubuntu (admin PowerShell), then rerun."
		wsl.exe -l -q 2>/dev/null | tr -d '\0\r' | grep -qx "$distro" || fail "WSL distro '$distro' not found.
  Fix: wsl --install -d $distro, or name yours: KILD_DEV_DISTRO=<name> just dev-real"
		local mnt
		mnt=$(wsl.exe -d "$distro" -- wslpath -a "$(cygpath -m "$repo")" | tr -d '\r')
		MSYS_NO_PATHCONV=1 wsl.exe -d "$distro" -u root -- env \
			KILD_DEV_NAME="${KILD_DEV_NAME:-}" KILD_DEV_PORT="${KILD_DEV_PORT:-}" KILD_DEV_NET_PREFIX="${KILD_DEV_NET_PREFIX:-}" KILD_DEV_REGISTRY="${KILD_DEV_REGISTRY:-}" KILD_DEV_OTLP_GRPC="${KILD_DEV_OTLP_GRPC:-}" KILD_DEV_OTLP_HTTP="${KILD_DEV_OTLP_HTTP:-}" \
			sh "$mnt/scripts/dev-real-wsl.sh" "$@" "${bin_mnt:-}"
	else
		sudo env KILD_DEV_NAME="${KILD_DEV_NAME:-}" KILD_DEV_PORT="${KILD_DEV_PORT:-}" KILD_DEV_NET_PREFIX="${KILD_DEV_NET_PREFIX:-}" KILD_DEV_REGISTRY="${KILD_DEV_REGISTRY:-}" KILD_DEV_OTLP_GRPC="${KILD_DEV_OTLP_GRPC:-}" KILD_DEV_OTLP_HTTP="${KILD_DEV_OTLP_HTTP:-}" \
			sh "$repo/scripts/dev-real-wsl.sh" "$@" "${bin_mnt:-}"
	fi
}

case "$action" in
up) ;;
uninstall)
	read -r -p "Remove the dev-real install AND its data (projects, volumes, databases)? Type 'remove' to confirm: " ok
	[ "$ok" = remove ] || fail "cancelled: nothing removed"
	inner uninstall
	exit
	;;
status | logs | stop | start) inner "$action"; exit ;;
*) fail "unknown action '$action'. Use: up, status, logs, stop, start or uninstall" ;;
esac

# Linux arch of the target (WSL or this machine) → GOARCH.
if [ "$windows" = 1 ]; then
	m=$(wsl.exe -d "$distro" -- uname -m 2>/dev/null | tr -d '\r') || m=
else
	m=$(uname -m)
fi
case "$m" in
x86_64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) fail "unsupported CPU '$m' (Kild builds for x86_64 and arm64)" ;;
esac

if [ "${KILD_DEV_SKIP_WEB:-0}" != 1 ]; then
	echo "▸ building the dashboard (web/dist)"
	(cd "$repo/web" && bun run build)
fi
[ -f "$repo/web/dist/index.html" ] || fail "web/dist is empty: run without KILD_DEV_SKIP_WEB=1"

bin=$repo/bin/linux/kild-dev-real
echo "▸ building kild-fx, which runs fx in coding sandboxes"
(cd "$repo" && sh scripts/build-kild-fx.sh)
echo "▸ building kild-folders, which fills the cache folders of builds"
(cd "$repo" && sh scripts/build-kild-folders.sh)
echo "▸ building kild for linux/$arch with the dashboard embedded"
(cd "$repo" && GOOS=linux GOARCH=$arch CGO_ENABLED=0 go build -tags webembed -o "$bin" ./cmd/kild)

if [ "$windows" = 1 ]; then
	bin_mnt=$(wsl.exe -d "$distro" -- wslpath -a "$(cygpath -m "$bin")" | tr -d '\r')
else
	bin_mnt=$bin
fi
[ -n "$bin_mnt" ] || fail "could not map $bin into WSL (wslpath failed)"
if [ "$windows" = 1 ]; then echo "▸ installing into WSL ($distro)"; else echo "▸ installing on this machine"; fi
inner up
