#!/bin/sh
# Runs inside WSL as root, called by scripts/dev-real.sh: a real Kild for trying
# the product (containerd, BuildKit, the registry, Caddy, bridge networking),
# installed under its own name and prefix so it never touches a real install or
# the test installs (kild-*-e2e). Same installer as production: reruns upgrade
# in place and keep the data.
#
# Usage: dev-real-wsl.sh up <linux-binary> | status | logs | stop | start | uninstall
# Settings (env, forwarded by dev-real.sh):
#   KILD_DEV_NAME        unit name and prefix   (default kild-dev)
#   KILD_DEV_PORT        dashboard and API port (default 7780)
#   KILD_DEV_NET_PREFIX  the agent's bridge/netns/nft prefix (default kild-dev-; 10 characters at most)
#   KILD_DEV_REGISTRY    the embedded registry's listen address (default 127.0.0.1:5180)
#   KILD_DEV_OTLP_GRPC / KILD_DEV_OTLP_HTTP  OTLP receiver ports (default :4327 / :4328)
#   (Not the defaults 5100 / 4317 / 4318: the test installs, kild-*-e2e, use those on this distro.)
set -u

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
NAME=${KILD_DEV_NAME:-kild-dev}
PORT=${KILD_DEV_PORT:-7780}
NETP=${KILD_DEV_NET_PREFIX:-kild-dev-}
REGISTRY=${KILD_DEV_REGISTRY:-127.0.0.1:5180}
OTLP_GRPC=${KILD_DEV_OTLP_GRPC:-:4327}
OTLP_HTTP=${KILD_DEV_OTLP_HTTP:-:4328}
PREFIX=/opt/$NAME
DATA=$PREFIX/var/lib/$NAME

die() { printf '✗ %s\n' "$*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run as root (dev-real.sh does: wsl -u root)"

case ${1:-} in
up)
	bin=${2:-}
	[ -f "$bin" ] || die "no binary at $bin: build it first (dev-real.sh does)"
	[ "$(ps -p 1 -o comm= 2>/dev/null)" = systemd ] || die "systemd is not running in this WSL distro.
  Why: Kild runs as systemd services. Fix: add to /etc/wsl.conf
    [boot]
    systemd=true
  then from Windows: wsl --shutdown, and run this again."
	mkdir -p "$PREFIX/etc/$NAME" || exit 1
	# The agent's bridges, netns and nft tables carry their own prefix, so other kild-* never clash.
	[ -f "$PREFIX/etc/$NAME/agent.yaml" ] || printf 'agent:\n  network:\n    prefix: %s\n' "$NETP" >"$PREFIX/etc/$NAME/agent.yaml"
	# Server settings through the environment (core/config EnvName), in a drop-in the installer leaves alone.
	dropin=/etc/systemd/system/$NAME.service.d
	mkdir -p "$dropin" && printf '[Service]\nEnvironment=KILD_REGISTRY_LISTEN=%s\nEnvironment=KILD_TELEMETRY_OTLP_GRPC_LISTEN=%s\nEnvironment=KILD_TELEMETRY_OTLP_HTTP_LISTEN=%s\n' \
		"$REGISTRY" "$OTLP_GRPC" "$OTLP_HTTP" >"$dropin/dev-real.conf" || exit 1
	sh "$here/install.sh" --binary "$bin" --yes --prefix "$PREFIX" --name "$NAME" --user "$NAME" --port "$PORT" || exit 1
	;;
status) systemctl --no-pager status "$NAME" "$NAME-agent" ;;
logs) exec journalctl -f -n 100 -u "$NAME" -u "$NAME-agent" ;;
stop) systemctl stop "$NAME" "$NAME-agent" && echo "stopped $NAME (data kept; start again with: just dev-real start)" ;;
start) systemctl start "$NAME-agent" "$NAME" && echo "started $NAME on http://localhost:$PORT" ;;
uninstall) sh "$here/install.sh" --uninstall --purge --yes --prefix "$PREFIX" --name "$NAME" && rm -rf "/etc/systemd/system/$NAME.service.d" && systemctl daemon-reload ;;
*) die "usage: dev-real-wsl.sh up <binary> | status | logs | stop | start | uninstall" ;;
esac

if [ "${1:-}" = up ]; then
	link=$(head -n 1 "$DATA/setup-link" 2>/dev/null)
	echo
	echo "  ✦ Kild (real components) is running: http://localhost:$PORT"
	if [ -n "$link" ]; then
		echo "  ✦ First run: finish setup at ${link}"
		echo "    In the wizard, apply the proposed components: they are the real ones."
	fi
	echo "  ✦ Logs: just dev-real logs    Stop: just dev-real stop    Remove everything: just dev-real uninstall"
fi
