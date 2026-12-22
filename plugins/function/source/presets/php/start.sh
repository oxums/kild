#!/bin/sh
# Starts Apache for a PHP function and stays PID 1: it turns the signals that
# stop a container into Apache's graceful stop, and exits with 0 after it.

stopping= ready=
# Once only: a second SIGWINCH would end the calls in progress. PHP's image asks
# Docker for SIGWINCH instead of SIGTERM. Apache itself sends SIGTERM to its whole
# process group, this script too, at the end.
stop() {
  [ -z "$stopping" ] || return
  stopping=1
  [ -z "$ready" ] || kill -WINCH "$apache"
}
trap stop TERM INT WINCH

export PORT="${PORT:-8080}" KILD_ENTRY="${KILD_ENTRY:-/app/index.php}"
export PHP_INI_SCAN_DIR="${PHP_INI_SCAN_DIR-}:/kild" # /kild/php.ini, after the image's own

# Any page can read the environment, so the shim gets a hash: enough to check the token a request brings.
KILD_TRIGGER_SHA256=
if [ -n "$KILD_TRIGGER_TOKEN" ]; then
  KILD_TRIGGER_SHA256=$(printf %s "$KILD_TRIGGER_TOKEN" | sha256sum | cut -c 1-64)
fi
export KILD_TRIGGER_SHA256
unset KILD_TRIGGER_TOKEN

# Calls at the same time. Without KILD_PHP_WORKERS: one per 16 MB of the
# container's memory, 4 to 64; 32 when it has no limit.
if [ -z "$KILD_PHP_WORKERS" ]; then
  KILD_PHP_WORKERS=32
  memory=$(cat /sys/fs/cgroup/memory.max 2>/dev/null)
  case $memory in
    '' | *[!0-9]*) ;; # "max", or not there
    *)
      KILD_PHP_WORKERS=$((memory / 16777216))
      [ "$KILD_PHP_WORKERS" -ge 4 ] || KILD_PHP_WORKERS=4
      [ "$KILD_PHP_WORKERS" -le 64 ] || KILD_PHP_WORKERS=64
      ;;
  esac
fi
export KILD_PHP_WORKERS

if ! error=$(php -n -d display_errors=stderr -d log_errors=0 -l "$KILD_ENTRY" 2>&1); then
  echo "$error" >&2
  echo "kild: $KILD_ENTRY cannot be loaded, the error is above. Fix it and deploy again." >&2
  exit 1
fi

pidfile=/tmp/apache2.pid # as in apache.conf
rm -f "$pidfile"

[ -z "$stopping" ] || exit 0
apache2 -DFOREGROUND -f /kild/apache.conf &
apache=$!

# Apache writes the file after it took the port. Before that it would miss a signal.
while [ ! -s "$pidfile" ] && kill -0 "$apache" 2>/dev/null; do
  sleep 0.05
done
if [ -s "$pidfile" ]; then
  ready=1
  echo "kild: $KILD_ENTRY listening on :$PORT"
  [ -z "$stopping" ] || kill -WINCH "$apache"
fi

# wait also returns when a signal arrives.
while :; do
  wait "$apache"
  code=$?
  kill -0 "$apache" 2>/dev/null || break
done
[ -z "$stopping" ] || exit 0
echo "kild: Apache ended by itself with code $code, its error is above." >&2
[ "$code" != 0 ] || code=1
exit "$code"
