#!/usr/bin/env bash
# Runs the storage conformance suite for s/s3 and s/r2 against a throwaway
# SeaweedFS S3 gateway in one Docker container, in bucketPrefix and
# sharedBucket mode. The stricter check next to minio-conformance.sh: MinIO
# hides an object and a prefix of the same name and lists multipart uploads
# only by exact key; SeaweedFS follows S3 there. The container is named
# kild-storage-seaweedfs, labelled kild.agent=storage, and removed on exit.
#
# Usage (on a Linux host with Docker; build kild first):
#   GOOS=linux GOARCH=amd64 go build -o bin/linux/kild-storage ./cmd/kild
#   bash plugins/storage/s3/testdata/seaweedfs-conformance.sh bin/linux/kild-storage
# Env: IMAGE (chrislusf/seaweedfs), PORT (19312), RUN (a --run filter).
set -euo pipefail

KILD=${1:-bin/linux/kild-storage}
IMAGE=${IMAGE:-chrislusf/seaweedfs}
PORT=${PORT:-19312}
NAME=kild-storage-seaweedfs
SHARED=kild-storage-shared
ENDPOINT=http://127.0.0.1:$PORT
CFG=$(mktemp -d /tmp/kild-storage-seaweedfs.XXXXXX)

die() { echo "seaweedfs-conformance: $*" >&2; exit 2; }

[ -x "$KILD" ] || die "no kild binary at $KILD: GOOS=linux GOARCH=amd64 go build -o bin/linux/kild-storage ./cmd/kild"
command -v docker >/dev/null || die "docker is missing: install Docker (or Docker Desktop with WSL integration)"
command -v curl >/dev/null || die "curl is missing: apt-get install -y curl"
docker info >/dev/null 2>&1 || die "the Docker daemon is not reachable: start Docker, then rerun"
if (exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null; then die "port $PORT is in use: stop what listens there (ss -ltnp | grep $PORT) or set PORT"; fi
[ -z "$(docker ps -aq --filter "name=^$NAME$")" ] || die "container $NAME exists (a previous run was interrupted?): docker rm -f $NAME"

cleanup() {
  status=$?
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  rm -rf "$CFG"
  if [ -n "$(docker ps -aq --filter "name=^$NAME$")" ]; then
    echo "seaweedfs-conformance: CLEANUP INCOMPLETE: container $NAME is still there" >&2
    status=3
  else
    echo "seaweedfs-conformance: cleaned up (container $NAME removed)"
  fi
  exit "$status"
}
trap cleanup EXIT INT TERM

KEY=kildstorage$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')
SECRET=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
cat >"$CFG/s3.json" <<EOF
{"identities":[{"name":"kild","credentials":[{"accessKey":"$KEY","secretKey":"$SECRET"}],"actions":["Admin","Read","Write","List","Tagging"]}]}
EOF
chmod 644 "$CFG/s3.json"

docker run -d --name "$NAME" --label kild.agent=storage -p "127.0.0.1:$PORT:8333" -v "$CFG/s3.json:/etc/kild-s3.json:ro" \
  "$IMAGE" server -dir=/data -s3 -s3.port=8333 -s3.config=/etc/kild-s3.json >/dev/null
for i in $(seq 120); do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$ENDPOINT/" || true)
  [ "$code" != 000 ] && [ "$code" != 503 ] && break
  [ "$(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null)" = true ] || { docker logs "$NAME" >&2; die "SeaweedFS exited during start"; }
  [ "$i" = 120 ] && { docker logs "$NAME" 2>&1 | tail -20 >&2; die "SeaweedFS S3 not answering after 60s"; }
  sleep 0.5
done
echo "seaweedfs-conformance: $(docker exec "$NAME" weed version 2>/dev/null | head -1) on $ENDPOINT"

# The shared bucket must exist before sharedBucket mode starts; retry while the filer settles.
for i in $(seq 20); do
  curl -fsS -X PUT --aws-sigv4 "aws:amz:us-east-1:s3" --user "$KEY:$SECRET" "$ENDPOINT/$SHARED" >/dev/null 2>&1 && break
  [ "$i" = 20 ] && die "could not create the shared bucket $SHARED"
  sleep 0.5
done

keys="\"accessKeyId\":\"$KEY\",\"secretAccessKey\":\"$SECRET\""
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
echo
echo "=== summary"
printf '%s' "$summary"
exit "$failed"
