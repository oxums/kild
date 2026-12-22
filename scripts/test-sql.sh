#!/bin/sh
# Runs the tests of SQL over HTTP (core/dataapi/sql, D358) against real databases, each in a container of
# its own that is removed at the end: the attack list, cancelling, limits, types and roles.
#
#   sh scripts/test-sql.sh                                    everything below
#   sh scripts/test-sql.sh postgres:13 mariadb:11.4           some images, one after the other
#
# Exit status: 0 all passed, 1 something failed, 2 it could not start.
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
TIMEOUT=${KILD_TEST_SQL_TIMEOUT:-15m} # of the tests, per image
WAIT=${KILD_TEST_SQL_WAIT:-120}       # seconds a database has to start
[ $# -gt 0 ] || set -- postgres:13 postgres:19 mysql:8.4 mariadb:11.4

die() {
	printf 'test-sql: %s\n' "$@" >&2
	exit 2
}

command -v go >/dev/null || die "Go is not installed, and the tests are Go." "Install the version in mise.toml: mise install go"
command -v docker >/dev/null || die "docker is not installed, and the databases run in containers." "Install it (https://docs.docker.com/engine/install/), or push and read CI's sql job."
docker info >/dev/null 2>&1 || die "docker is installed but its server does not answer." "Start it (sudo systemctl start docker), and check that you may use it: docker info"

name=kild-test-sql-$$
trap 'docker rm -fv "$name" >/dev/null 2>&1' EXIT
trap 'exit 130' INT TERM

password=kild-test-$$
failed=
for image; do
	case $image in
	*postgres*) kind=POSTGRES port=5432 user=postgres ready="pg_isready -h 127.0.0.1 -U postgres" ;;
	*mariadb*) kind=MARIADB port=3306 user=root ready="mariadb-admin ping -h 127.0.0.1 -uroot -p$password" ;;
	*mysql*) kind=MYSQL port=3306 user=root ready="mysqladmin ping -h 127.0.0.1 -uroot -p$password" ;;
	*) die "$image is not an image this script knows." "Name one with postgres, mysql or mariadb in it, for example postgres:18." ;;
	esac
	echo "== $image"
	docker rm -fv "$name" >/dev/null 2>&1
	docker run -d --name "$name" -p "127.0.0.1::$port" -e POSTGRES_PASSWORD="$password" -e MYSQL_ROOT_PASSWORD="$password" -e MARIADB_ROOT_PASSWORD="$password" "$image" >/dev/null ||
		die "$image did not start (docker's reason is above): is the name right, is there internet and disk space?"
	# Over TCP: while the image sets itself up, its server listens on its socket only.
	i=0
	# shellcheck disable=SC2086 # the words of the command
	until docker exec "$name" $ready >/dev/null 2>&1; do
		i=$((i + 1))
		[ "$i" -lt "$WAIT" ] || {
			docker logs --tail 30 "$name" >&2
			die "$image was not ready after $WAIT seconds. Its last lines are above. KILD_TEST_SQL_WAIT=300 waits longer."
		}
		sleep 1
	done
	at=$(docker port "$name" "$port/tcp" | head -n 1)
	(cd "$ROOT" && env "KILD_SQL_${kind}_URL=$(echo "$kind" | tr '[:upper:]' '[:lower:]')://$user:$password@$at/" go test ./core/dataapi/sql -count=1 -timeout "$TIMEOUT") || failed="$failed $image"
done
[ -z "$failed" ] || {
	echo "test-sql: failed with$failed" >&2
	exit 1
}
