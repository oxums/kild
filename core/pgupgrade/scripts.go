package pgupgrade

// Every command runs in one of three containers: "old" (the old image, the live
// volume read-only and the new volume), "new" (the new image, the new volume)
// and "probe" (the new image, no volume). Names, versions and paths come in as
// environment variables, SQL and settings on standard input. Passwords are in
// neither: the servers here listen on a socket only their own user can open,
// and what Postgres stores of passwords moves inside files on the volume.

const (
	oldMount = "/kild-old"
	newMount = "/kild-new"
	workDir  = newMount + "/.kild-upgrade"
	probeDir = "/tmp/.kild-probe"
)

// shBase finds the tools and becomes the image's postgres user when it is root.
// The versioned directory is used for all of them: Debian's psql in /usr/bin is
// a wrapper that picks a server by itself.
const shBase = `V=` + newMount + `; K="$V/.kild-upgrade"; S=/tmp/.kild-pg; umask 077; export LC_MESSAGES=C LANGUAGE=C; ` +
	`unset PGHOST PGHOSTADDR PGPORT PGUSER PGDATABASE PGPASSWORD PGSERVICE PGSSLMODE PGDATA; export PGOPTIONS="-c standard_conforming_strings=on -c default_transaction_read_only=off -c statement_timeout=0 -c lock_timeout=0 -c idle_in_transaction_session_timeout=0 -c session_preload_libraries="; ` +
	`P=$(command -v postgres || ls /usr/lib/postgresql/*/bin/postgres 2>/dev/null | sort -V | tail -n 1); [ -n "$P" ] || { echo "postgres is not in this image" >&2; exit 127; }; B=$(dirname "$(readlink -f "$P")"); ` +
	`as() { if [ "$(id -u)" != 0 ]; then "$@"; elif command -v gosu >/dev/null; then gosu postgres "$@"; elif command -v su-exec >/dev/null; then su-exec postgres "$@"; ` +
	`else setpriv --reuid=postgres --regid=postgres --init-groups "$@"; fi; }; own() { [ "$(id -u)" != 0 ] || chown "$@"; }; ` +
	`q() { as "$B/psql" -X -qAt -w -v ON_ERROR_STOP=1 -v VERBOSITY=terse -h "$S" -p 5432 -U "$KILD_USER" "$@"; }; ` +
	`shut() { as env LC_ALL=C "$B/pg_controldata" "$1" | grep -q "cluster state: *shut down$" || { echo "the server in $1 did not shut down cleanly" >&2; return 1; }; }; `

const (
	// What the running database says of itself, through its own loopback and with its own password.
	scriptLive = `unset PGHOST PGHOSTADDR PGSERVICE PGOPTIONS; export PGPASSWORD="${POSTGRES_PASSWORD:-$PGPASSWORD}" PGAPPNAME=kild-upgrade PGDATABASE="${KILD_DB:-template1}"; ` +
		`exec psql -X -qAt -w -v ON_ERROR_STOP=1 -v VERBOSITY=terse -h 127.0.0.1 -p "${PGPORT:-5432}" -U "${POSTGRES_USER:-${PGUSER:-postgres}}" -f -`

	// Links and files SQL can't see.
	scriptLiveFiles = `D="$KILD_DIR"; [ ! -L "$D/pg_wal" ] || echo wal-link; ls /lib/ld-musl-* >/dev/null 2>&1 && echo "libc musl $( (/lib/ld-musl-* 2>&1 || true) | sed -n 's/^Version //p')" || echo "libc glibc $(getconf GNU_LIBC_VERSION 2>/dev/null | sed 's/glibc //')"; id -u postgres 2>/dev/null | sed 's/^/uid /'; exit 0`

	// A copy of the running database: Postgres' own base backup, with the log it needs.
	scriptBase = `unset PGHOST PGHOSTADDR PGSERVICE PGOPTIONS; export PGPASSWORD="${POSTGRES_PASSWORD:-$PGPASSWORD}" PGAPPNAME=kild-upgrade; ` +
		`B=$(command -v pg_basebackup || ls /usr/lib/postgresql/*/bin/pg_basebackup 2>/dev/null | tail -n 1); [ -n "$B" ] || { echo "pg_basebackup is not in this image" >&2; exit 127; }; ` +
		`M=; ! "$B" --help | grep -q -e --no-manifest || M=--no-manifest; ` + // 13 puts it into the tar without padding, which busybox refuses
		`exec "$B" $M -h 127.0.0.1 -p "${PGPORT:-5432}" -U "${POSTGRES_USER:-${PGUSER:-postgres}}" -w -D - -F tar -X fetch -c fast -l "kild upgrade rehearsal"`
	scriptUnpack = shBase + `set -e; rm -rf "$K"; mkdir -p "$K/old" "$K/keep/in" "$K/keep/out"; own postgres "$V"; own -R postgres "$K"; cd "$K/old"; as tar -xpf -; [ -s PG_VERSION ] || { echo "the copy holds no PG_VERSION" >&2; exit 1; }; chmod 700 .`

	// The final copy: the live volume is mounted read-only, and nothing runs on it.
	scriptCopy = shBase + `set -e; R="` + oldMount + `${KILD_REL:+/$KILD_REL}"; [ -s "$R/PG_VERSION" ] || { echo "there is no database in $R" >&2; exit 1; }; ` +
		`while read -r _ m _ o _; do [ "$m" != "` + oldMount + `" ] || W="$o"; done </proc/mounts; case ",$W," in *,ro,*) ;; *) echo "the live volume is not mounted read-only: $W" >&2; exit 9;; esac; ` +
		`rm -rf "$K"; mkdir -p "$K/old" "$K/keep/in" "$K/keep/out"; X=; ! cp --help 2>&1 | grep -q reflink || X=--reflink=auto; ` +
		`cp -a $X "$R/." "$K/old/"; ` +
		`if [ -n "$KILD_REL" ]; then for x in ` + oldMount + `/* ` + oldMount + `/.[!.]*; do [ -e "$x" ] || continue; n=${x##*/}; case "$n" in "${KILD_REL%%/*}"|lost+found|.kild-*) ;; *) cp -a $X "$x" "$K/keep/out/";; esac; done; fi; ` +
		`own postgres "$V" "$K" "$K/old" "$K/keep" "$K/keep/in" "$K/keep/out"; chmod 700 "$K/old"`

	// What of the old data directory is not Postgres' own: certificates, included files.
	scriptKeep = shBase + `set -e; cd "$K/old"; rm -f postmaster.pid postmaster.opts standby.signal recovery.signal; ` +
		`for x in * .[!.]*; do [ -e "$x" ] || continue; case "$x" in base|global|pg_*|log|PG_VERSION|postgresql.conf|postgresql.auto.conf|current_logfiles*|backup_label*|backup_manifest|tablespace_map*|.kild-*|lost+found) ;; *) cp -a "$x" "$K/keep/in/";; esac; done; ` +
		`for x in pg_hba.conf pg_ident.conf; do [ ! -e "$x" ] || cp "$x" "$K/keep/$x"; done; if [ "$(id -u)" = 0 ]; then id -u postgres; else id -u; fi >"$K/keep/uid"; own -R postgres "$K/keep"; cat PG_VERSION`

	// A server nobody else can reach, that does nothing of its own: no jobs, no
	// subscriptions, no archive, no autovacuum. KILD_SET adds settings, one a line.
	scriptStart = shBase + `set -e; D="$KILD_DIR"; as rm -rf "$S"; as mkdir "$S"; as rm -f "$D/postmaster.pid"; ` +
		`{ printf 'local all all trust\nlocal replication all trust\n'; [ -z "$KILD_HBA" ] || as cat "$K/keep/pg_hba.conf" 2>/dev/null || true; } | as tee "$S/hba.conf" >/dev/null; as touch "$S/ident.conf"; ` +
		`set -- -D "$D" -p 5432 -c listen_addresses= -c unix_socket_directories="$S" -c unix_socket_permissions=0700 -c hba_file="$S/hba.conf" -c ident_file="$S/ident.conf" -c external_pid_file= ` +
		`-c ssl=off -c logging_collector=off -c log_destination=stderr -c log_statement=none -c log_min_duration_statement=-1 -c log_min_error_statement=panic -c log_min_messages=warning -c log_line_prefix= -c lc_messages=C ` +
		`-c autovacuum=off -c max_worker_processes=0 -c max_logical_replication_workers=0 -c archive_mode=off -c synchronous_standby_names= -c synchronous_commit=off -c huge_pages=off -c jit=off -c max_wal_size=4GB; ` +
		"while IFS= read -r l; do [ -z \"$l\" ] || set -- \"$@\" -c \"$l\"; done <<KILD_EOF\n$KILD_SET\nKILD_EOF\n" +
		`X=$(command -v setsid || true); { as $X sh -c 'd=$1; shift; "$@" >>"$d/log" 2>&1 </dev/null; echo $? >"$d/exit"' sh "$S" "$B/postgres" "$@"; } >/dev/null 2>&1 </dev/null & ` + // braces: see core/pitr
		`E=$(($(date +%s) + KILD_WAIT)); until PGDATABASE=template1 q -c "SELECT 1" >/dev/null 2>&1; do ` +
		`if as test -e "$S/exit"; then echo "Postgres did not start:" >&2; as tail -n 20 "$S/log" >&2; exit 1; fi; ` +
		`[ "$(date +%s)" -lt "$E" ] || { echo "Postgres was not ready after $KILD_WAIT s:" >&2; as tail -n 20 "$S/log" >&2; exit 1; }; sleep 0.2 2>/dev/null || sleep 1; done`

	scriptStop = shBase + `set -e; as "$B/pg_ctl" -D "$KILD_DIR" -m fast -w -t "$KILD_WAIT" stop >/dev/null; shut "$KILD_DIR"`

	// SQL from standard input. The settings a role or a database brings along don't count here.
	scriptSQL = shBase + `export PGDATABASE="$KILD_DB" PGOPTIONS="$PGOPTIONS -c maintenance_work_mem=${KILD_MEM:-65536}kB $KILD_OPTS"; q -f -`

	scriptGlobals = shBase + `set -e; as "$B/pg_dumpall" -h "$S" -p 5432 -U "$KILD_USER" -w --globals-only -f "$K/globals.sql"; [ -s "$K/globals.sql" ]; as mkdir -p "$K/dump"`
	scriptDump    = shBase + `export PGDATABASE="$KILD_DB"; exec_() { as "$B/pg_dump" -h "$S" -p 5432 -U "$KILD_USER" -w -F d -j "$KILD_JOBS" -Z 1 --no-sync "$@" -f "$K/dump/$KILD_N"; }; if [ -n "$KILD_ROOTS" ]; then exec_ --load-via-partition-root; else exec_; fi`
	scriptDropOld = shBase + `rm -rf "$K/old"`

	// The old version's programs and the libraries they need, but not the C
	// library: pg_upgrade starts them in the new image, on that image's own.
	scriptBundle = shBase + `set -e; mkdir -p "$K/root" "$K/libs" "$K/bin"; tar -cf - -C / "${KILD_BIN#/}" "${KILD_LIB#/}" "${KILD_SHARE#/}" | tar -xf - -C "$K/root"; ` +
		`for f in "$KILD_BIN"/* "$KILD_LIB"/*.so; do case "$f" in */llvmjit.so) ;; *) ldd "$f" 2>/dev/null || true;; esac; done | tr ' \t' '\n\n' | grep '^/' | sort -u | ` +
		`grep -v -E '/(ld-linux[^/]*|ld-musl[^/]*|ld64[^/]*|libc\.[^/]*|libm\.so[^/]*|libpthread[^/]*|libdl[^/]*|librt\.[^/]*|libresolv[^/]*|libutil\.[^/]*|libnss[^/]*)$' | while IFS= read -r f; do case "$f" in "$KILD_LIB"/*) ;; *) [ ! -e "$f" ] || cp -L "$f" "$K/libs/";; esac; done; ` +
		`for f in "$KILD_BIN"/*; do n=${f##*/}; printf '#!/bin/sh\nLD_LIBRARY_PATH="%s/libs" exec "%s/root%s/%s" "$@"\n' "$K" "$K" "$KILD_BIN" "$n" >"$K/bin/$n"; done; chmod -R a+rX "$K/root" "$K/libs"; chmod 755 "$K"/bin/*; own -R postgres "$K/root" "$K/libs" "$K/bin"`

	// KILD_ARGS: one argument a line. The files get this image's user, whatever number it has.
	scriptInit = shBase + `set -e; U=$(if [ "$(id -u)" = 0 ]; then id -u postgres; else id -u; fi); [ "$(cat "$K/keep/uid" 2>/dev/null || echo "$U")" = "$U" ] || own -R postgres "$K"; as rm -rf "$KILD_DIR"; set --; ` +
		"while IFS= read -r l; do [ -z \"$l\" ] || set -- \"$@\" \"$l\"; done <<KILD_EOF\n$KILD_ARGS\nKILD_EOF\n" +
		`as "$B/initdb" -D "$KILD_DIR" -U "$KILD_USER" -A trust --no-sync "$@" >/dev/null`
	scriptConf = shBase + `as tee -a "$KILD_DIR/$KILD_FILE" >/dev/null`

	// The first superuser exists already, and older psql don't know \restrict.
	// KILD_SED is sedGrantor or empty.
	scriptRoles   = shBase + `set -e; [ -s "$K/globals.sql" ]; as grep -v -x -F "CREATE ROLE $KILD_QUOTED;" "$K/globals.sql" | grep -v -E '^\\(un)?restrict [A-Za-z0-9]+$' | sed -E "$KILD_SED" | PGDATABASE=template1 q -f - >/dev/null`
	scriptRestore = shBase + `set -e; if [ -n "$KILD_DROP" ]; then PGDATABASE="$KILD_CONN" q -v d="$KILD_DB" -f - <<'KILD_EOF'
SELECT format('ALTER DATABASE %I IS_TEMPLATE false', :'d') WHERE EXISTS (SELECT FROM pg_database WHERE datname = :'d') \gexec
SELECT format('DROP DATABASE %I', :'d') WHERE EXISTS (SELECT FROM pg_database WHERE datname = :'d') \gexec
KILD_EOF
fi; [ -z "$KILD_N" ] || { as "$B/pg_restore" -h "$S" -p 5432 -U "$KILD_USER" -w -d "$KILD_CONN" --create --exit-on-error -j "$KILD_JOBS" "$K/dump/$KILD_N"; as rm -rf "$K/dump/$KILD_N"; }`

	// On the copy only, always: --link writes into the old files.
	scriptUpgrade = shBase + `set -e; as rm -rf "$K/run" "$S"; as mkdir "$K/run" "$S"; printf 'local all all trust\n' | as tee "$K/old/pg_hba.conf" >/dev/null; cd "$K/run"; ` +
		`if as "$B/pg_upgrade" -b "$K/bin" -B "$B" -d "$K/old" -D "$KILD_DIR" -U "$KILD_USER" -s "$S" -j "$KILD_JOBS" --link -o "$KILD_OLDOPTS" -O "$KILD_NEWOPTS"; then exit 0; fi; ` +
		`find "$K/run" "$KILD_DIR/pg_upgrade_output.d" -name '*.txt' 2>/dev/null | while IFS= read -r f; do echo "${f##*/}:"; head -c 2000 "$f"; done >&2; exit 1`
	scriptExtensions = shBase + `[ ! -s "$K/run/update_extensions.sql" ] || { cd "$K/run"; PGDATABASE=template1 q -f update_extensions.sql >/dev/null; }`
	scriptAnalyze    = shBase + `as "$B/vacuumdb" -h "$S" -p 5432 -U "$KILD_USER" -w --maintenance-db=template1 --all --analyze-only -j "$KILD_JOBS" $KILD_MISSING >/dev/null`

	// The new data goes where the new version looks for it, everything of the
	// upgrade goes away, and all of it is on the disk before this returns.
	scriptFinish = shBase + `set -e; N="$K/new"; T="$V${KILD_REL:+/$KILD_REL}"; shut "$N"; for x in pg_hba.conf pg_ident.conf; do [ ! -e "$K/keep/$x" ] || as cp "$K/keep/$x" "$N/$x"; done; ` +
		`rm -rf "$K/old" "$K/dump" "$K/globals.sql" "$K/root" "$K/libs" "$K/bin" "$K/run" "$N/pg_upgrade_output.d" "$N/postmaster.opts"; mkdir -p "$T"; x="$T"; while [ "$x" != "$V" ]; do own postgres "$x"; x=$(dirname "$x"); done; own postgres "$V"; ` +
		`for d in "$N" "$K/keep/in"; do cd "$d"; for x in * .[!.]*; do if [ -e "$x" ] || [ -L "$x" ]; then [ -e "$T/$x" ] || mv "$x" "$T/"; fi; done; done; ` +
		`cd "$K/keep/out"; for x in * .[!.]*; do if [ -e "$x" ] || [ -L "$x" ]; then [ -e "$V/$x" ] || mv "$x" "$V/"; fi; done; ` +
		`cd /; rm -rf "$K"; chmod 700 "$T"; shut "$T"; as "$B/initdb" --sync-only -D "$T" >/dev/null; sync; cat "$T/PG_VERSION"`

	// What the new image is: a server of its own is started, so nothing is guessed.
	scriptProbe = `echo "pgdata ${PGDATA}"; ` + shBase + `set -e; mkdir -p "` + probeDir + `"; own postgres "` + probeDir + `"; [ -e "` + probeDir + `/data/PG_VERSION" ] || as "$B/initdb" -D "` + probeDir + `/data" -U postgres -A trust -E UTF8 --no-sync >/dev/null; ` +
		`ls /lib/ld-musl-* >/dev/null 2>&1 && echo "libc musl $( (/lib/ld-musl-* 2>&1 || true) | sed -n 's/^Version //p')" || echo "libc glibc $(getconf GNU_LIBC_VERSION 2>/dev/null | sed 's/glibc //')"`
	scriptHas = shBase + `for l in $KILD_LIBS; do [ -e "$KILD_LIB/$l.so" ] || echo "$l"; done`
)

// sedGrantor leaves out who granted a membership: until 15 that was only
// remembered, since 16 that role must have had the right to.
const sedGrantor = `/^GRANT /s/ GRANTED BY ("([^"]|"")*"|[^ ";]+);$/;/`
