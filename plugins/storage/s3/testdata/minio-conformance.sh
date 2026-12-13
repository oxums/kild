#!/usr/bin/env bash
# Runs the storage conformance suite for s/s3 and s/r2 against a throwaway
# MinIO, in bucketPrefix and sharedBucket mode. Everything it makes is named
# kild-storage-* and removed on exit (trap), even after a failure.
#
# Usage (as root on the Linux test host; build kild first on any OS with
#   GOOS=linux GOARCH=amd64 go build -o bin/linux/kild ./cmd/kild):
#   bash plugins/storage/s3/testdata/minio-conformance.sh [path/to/linux/kild]
#
# From Windows with WSL:
#   wsl -d Ubuntu -u root -- bash /mnt/c/<repo>/plugins/storage/s3/testdata/minio-conformance.sh /mnt/c/<repo>/bin/linux/kild
#
# MinIO stopped publishing community binaries and images in late 2025
# (dl.min.io answers 410, Docker Hub and quay.io refuse pulls), so by default
# the server is built from source, which is still published:
#   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go install github.com/minio/minio@latest
#   MINIO_BIN=$(go env GOPATH)/bin/linux_amd64/minio bash minio-conformance.sh ...
#
# Env: MINIO_BIN (a linux-amd64 minio server binary; copied into the test
# directory), MINIO_URL (download one instead), PORT (19310), CONSOLE_PORT
# (19311), RUN (a --run filter passed to kild conformance).
set -euo pipefail

KILD=${1:-bin/linux/kild}
PORT=${PORT:-19310}
CONSOLE_PORT=${CONSOLE_PORT:-19311}
DIR=/var/lib/kild-storage-minio
MINIO_BIN=${MINIO_BIN:-}
MINIO_URL=${MINIO_URL:-}
SHARED=kild-storage-shared
ENDPOINT=http://127.0.0.1:$PORT
MINIO_PID=

die() { echo "minio-conformance: $*" >&2; exit 2; }

[ "$(uname -s)" = Linux ] || die "run this on Linux (WSL: wsl -d Ubuntu -u root -- bash $0)"
[ "$(uname -m)" = x86_64 ] || echo "minio-conformance: not x86_64: MINIO_BIN must be built for $(uname -m) (GOARCH)" >&2
[ -n "$MINIO_BIN$MINIO_URL" ] || die "no MinIO server: build one with GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go install github.com/minio/minio@latest and pass MINIO_BIN=<GOPATH>/bin/linux_amd64/minio (dl.min.io no longer serves community binaries)"
[ -z "$MINIO_BIN" ] || [ -f "$MINIO_BIN" ] || die "MINIO_BIN=$MINIO_BIN does not exist"
[ "$(id -u)" = 0 ] || die "run as root: it uses $DIR (sudo bash $0 ...)"
[ -x "$KILD" ] || die "no kild binary at $KILD: build one with GOOS=linux GOARCH=amd64 go build -o bin/linux/kild ./cmd/kild"
command -v curl >/dev/null || die "curl is missing: apt-get install -y curl"
if (exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null; then die "port $PORT is in use: stop what listens there (ss -ltnp | grep $PORT) or set PORT"; fi
if [ -e "$DIR" ]; then die "$DIR exists (a previous run was interrupted?): check nothing uses it, then rm -rf $DIR"; fi

cleanup() {
  status=$?
  if [ -n "$MINIO_PID" ] && kill -0 "$MINIO_PID" 2>/dev/null; then
    kill "$MINIO_PID" 2>/dev/null || true
    for _ in $(seq 50); do kill -0 "$MINIO_PID" 2>/dev/null || break; sleep 0.1; done
    kill -9 "$MINIO_PID" 2>/dev/null || true
  fi
  rm -rf "$DIR"
  left=$(ls /var/lib | grep kild-storage || true)
  if pgrep -f "$DIR/minio" >/dev/null || [ -n "$left" ]; then
    echo "minio-conformance: CLEANUP INCOMPLETE: processes $(pgrep -f "$DIR/minio" | tr '\n' ' ') dirs: $left" >&2
    status=3
  else
    echo "minio-conformance: cleaned up (no kild-storage processes or directories left)"
  fi
  exit "$status"
}
trap cleanup EXIT INT TERM

mkdir -p "$DIR/data"
if [ -n "$MINIO_BIN" ]; then
  cp "$MINIO_BIN" "$DIR/minio"
else
  echo "minio-conformance: downloading MinIO into $DIR"
  curl -fsSL --retry 3 -o "$DIR/minio" "$MINIO_URL" || die "download of $MINIO_URL failed: check internet access, or build MinIO and pass MINIO_BIN (see the top of this script)"
fi
chmod +x "$DIR/minio"

USER_KEY=kildstorage$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')
SECRET=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
MINIO_ROOT_USER=$USER_KEY MINIO_ROOT_PASSWORD=$SECRET MINIO_BROWSER=off \
  "$DIR/minio" server "$DIR/data" --address "127.0.0.1:$PORT" --console-address "127.0.0.1:$CONSOLE_PORT" >"$DIR/minio.log" 2>&1 &
MINIO_PID=$!
for i in $(seq 100); do
  curl -fs "$ENDPOINT/minio/health/ready" >/dev/null && break
  kill -0 "$MINIO_PID" 2>/dev/null || { cat "$DIR/minio.log" >&2; die "MinIO exited during start"; }
  [ "$i" = 100 ] && { cat "$DIR/minio.log" >&2; die "MinIO not ready after 10s"; }
  sleep 0.1
done
echo "minio-conformance: MinIO $("$DIR/minio" --version | head -1 | awk '{print $3}') on $ENDPOINT"

# The shared bucket must exist before sharedBucket mode starts (a SigV4 PUT with curl).
curl -fsS -X PUT --aws-sigv4 "aws:amz:us-east-1:s3" --user "$USER_KEY:$SECRET" "$ENDPOINT/$SHARED" >/dev/null \
  || die "could not create the shared bucket $SHARED"

keys="\"accessKeyId\":\"$USER_KEY\",\"secretAccessKey\":\"$SECRET\""
declare -a NAMES CONFIGS
NAMES+=("s/s3 bucketPrefix");  CONFIGS+=("s/s3|{\"endpoint\":\"$ENDPOINT\",$keys,\"pathStyle\":\"on\",\"bucketPrefix\":\"kild-storage-\"}")
NAMES+=("s/s3 sharedBucket");  CONFIGS+=("s/s3|{\"endpoint\":\"$ENDPOINT\",$keys,\"pathStyle\":\"on\",\"sharedBucket\":\"$SHARED\"}")
NAMES+=("s/r2 bucketPrefix");  CONFIGS+=("s/r2|{\"endpointOverride\":\"$ENDPOINT\",$keys,\"bucketPrefix\":\"kild-storage-r2-\"}")
NAMES+=("s/r2 sharedBucket");  CONFIGS+=("s/r2|{\"endpointOverride\":\"$ENDPOINT\",$keys,\"sharedBucket\":\"$SHARED\"}")

failed=0
summary=""
for i in "${!NAMES[@]}"; do
  comp=${CONFIGS[$i]%%|*}
  cfg=${CONFIGS[$i]#*|}
  echo
  echo "=== ${NAMES[$i]}"
  args=(conformance --kind storage --config "$cfg")
  [ -n "${RUN:-}" ] && args+=(--run "$RUN")
  if out=$("$KILD" "${args[@]}" "$comp" 2>&1); then res=PASS; else res=FAIL; failed=1; fi
  echo "$out"
  summary+="$res  ${NAMES[$i]}: $(echo "$out" | tail -1)"$'\n'
done

# Nothing of ours may be left in MinIO: the suite cleans up its buckets.
left=$(curl -fsS --aws-sigv4 "aws:amz:us-east-1:s3" --user "$USER_KEY:$SECRET" "$ENDPOINT/" | grep -o '<Name>[^<]*</Name>' | sed 's/<[^>]*>//g' | grep -v "^$SHARED$" || true)
inshared=$(curl -fsS --aws-sigv4 "aws:amz:us-east-1:s3" --user "$USER_KEY:$SECRET" "$ENDPOINT/$SHARED?list-type=2" | grep -o '<Key>[^<]*</Key>' | sed 's/<[^>]*>//g' || true)
echo
echo "=== summary"
printf '%s' "$summary"
[ -z "$left" ] || { echo "buckets left behind: $left"; failed=1; }
[ -z "$inshared" ] || { echo "objects left in $SHARED: $inshared"; failed=1; }
exit "$failed"
