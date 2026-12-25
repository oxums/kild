package backup

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
)

// Engines Kild knows how to dump and restore. Commands run inside the
// database's own workload (or the throwaway restore workload) through the
// container contract's Exec, with the workload's environment, so credentials
// come from the variables the image itself reads (POSTGRES_USER,
// MYSQL_ROOT_PASSWORD, MONGO_INITDB_ROOT_*…). Each is `sh -c` so it can pick
// the right binary and fall back.
//
// Methods follow each engine's documented logical backup: pg_dumpall
// (PostgreSQL docs, "SQL Dump"), mysqldump/mariadb-dump --single-transaction
// (consistent InnoDB snapshot without locking), redis-cli --rdb (a
// point-in-time RDB from the replication stream), mongodump --archive --gzip,
// Dragonfly's SAVE RDB, a copy of CouchDB's append-only .couch files (its
// docs: safe while it runs, indexes first), a Qdrant full storage snapshot
// (POST /snapshots; restored at start with --storage-snapshot) and a CQL export
// for ScyllaDB (DESC SCHEMA plus cqlsh COPY per table).
type Engine struct {
	Name string
	// Dump writes the backup to stdout.
	Dump string
	// Restore reads a dump on stdin (Mode "exec") into a running server.
	Restore string
	// Mode "exec": restore into the running server; "file": write the dump
	// to FilePath under the data mount ($KILD_DATA) and start a server to verify.
	Mode string
	// Ready exits 0 once the final server accepts connections (TCP, so the
	// entrypoints' socket-only init servers do not count).
	Ready string
	// Facts prints one line describing the data (database names, key count):
	// recorded at backup time, compared after a restore.
	Facts string
	// Version prints the server version (first token used; "17.2").
	Version string
	// Post runs after a restore (re-applies the target's own credentials).
	// It gets no stdin: containerd keeps an exec's stdin open after the client
	// closes it, so a command reading stdin to EOF would never finish.
	Post string
	// Compressed: the dump is already compressed (skip gzip).
	Compressed bool
	// Tools are the binaries that must exist for Dump/Restore (for the error message).
	Tools string
	// Local goes before a template's own dump/restore commands so they reach
	// the server in this workload (see pgLocal).
	Local string
}

// pgLocal makes psql and friends use the server in this workload, over its
// Unix socket: the Postgres template sets PGHOST to the service's private
// domain (for references), which a throwaway restore workload cannot resolve.
const pgLocal = `unset PGHOST PGHOSTADDR; `

const shPG = pgLocal + `U="${POSTGRES_USER:-postgres}"; export PGUSER="$U"; `

var engines = map[string]*Engine{
	"postgres": {
		Name:    "postgres",
		Dump:    shPG + `command -v pg_dumpall >/dev/null || { echo "pg_dumpall is not in this image" >&2; exit 127; }; exec pg_dumpall --clean --if-exists -l postgres`,
		Restore: shPG + `exec psql -X -q -d postgres`,
		Mode:    "exec",
		Ready:   shPG + `pg_isready -q -h 127.0.0.1 -d postgres`,
		Facts:   shPG + `psql -X -tA -d postgres -c "select string_agg(datname, ',' order by datname) from pg_database where not datistemplate"`,
		Version: `postgres --version 2>/dev/null | sed 's/.*) //' || psql --version | sed 's/.*) //'`,
		// psql's :"u" / :'pw' quote the values, so any password is safe.
		Post: shPG + `[ -n "$POSTGRES_PASSWORD" ] || exit 0; exec psql -X -q -v ON_ERROR_STOP=1 -v u="$U" -v pw="$POSTGRES_PASSWORD" -d postgres <<'SQL'` + "\n" +
			`ALTER ROLE :"u" WITH PASSWORD :'pw';` + "\nSQL\n",
		Tools: "pg_dumpall and psql",
		Local: pgLocal,
	},
	"mysql":   mysqlEngine("mysql"),
	"mariadb": mysqlEngine("mariadb"),
	"redis": {
		Name: "redis",
		Dump: `C=$(command -v valkey-cli || command -v redis-cli) || { echo "redis-cli is not in this image" >&2; exit 127; }; ` +
			`[ -n "$REDIS_PASSWORD" ] && export REDISCLI_AUTH="$REDIS_PASSWORD"; f=$(mktemp); "$C" --rdb "$f" >&2 && cat "$f"; r=$?; rm -f "$f"; exit $r`,
		Restore: `cat > "$KILD_DATA/dump.rdb"`,
		Mode:    "file",
		Ready: `S=$(command -v valkey-server || command -v redis-server); C=$(command -v valkey-cli || command -v redis-cli); ` +
			`"$C" -p 6390 ping >/dev/null 2>&1 || "$S" --port 6390 --bind 127.0.0.1 --dir "$KILD_DATA" --dbfilename dump.rdb --appendonly no --save '' --daemonize yes >&2; sleep 1; "$C" -p 6390 ping | grep -q PONG`,
		Facts: `C=$(command -v valkey-cli || command -v redis-cli); P=6379; [ -n "$KILD_DATA" ] && P=6390; [ -n "$REDIS_PASSWORD" ] && [ -z "$KILD_DATA" ] && export REDISCLI_AUTH="$REDIS_PASSWORD"; ` +
			`echo "keys=$("$C" -p $P dbsize)"`,
		Version: `(command -v valkey-server || command -v redis-server) >/dev/null && $(command -v valkey-server || command -v redis-server) --version | sed 's/.* v=\([^ ]*\).*/\1/'`,
		Tools:   "redis-cli (or valkey-cli)",
	},
	"mongo": {
		Name: "mongo",
		Dump: `command -v mongodump >/dev/null || { echo "mongodump is not in this image" >&2; exit 127; }; A=""; ` +
			`[ -n "$MONGO_INITDB_ROOT_USERNAME" ] && A="-u $MONGO_INITDB_ROOT_USERNAME -p $MONGO_INITDB_ROOT_PASSWORD --authenticationDatabase admin"; exec mongodump --archive --gzip $A`,
		// admin.system.* stays out: with --drop, restoring the admin database replaces
		// every user with the dump's (mongorestore docs), locking the target's apps out.
		Restore:    `A=""; [ -n "$MONGO_INITDB_ROOT_USERNAME" ] && A="-u $MONGO_INITDB_ROOT_USERNAME -p $MONGO_INITDB_ROOT_PASSWORD --authenticationDatabase admin"; exec mongorestore --archive --gzip --drop --nsExclude 'admin.system.*' $A`,
		Mode:       "exec",
		Ready:      `M=$(command -v mongosh || command -v mongo); "$M" --quiet --host 127.0.0.1 --eval 'db.adminCommand("ping").ok' | grep -q 1`,
		Version:    `mongod --version | head -1 | sed 's/.*v//'`,
		Compressed: true,
		Tools:      "mongodump and mongorestore",
	},
	"dragonfly": {
		Name: "dragonfly",
		// SAVE RDB writes a point-in-time Redis-format snapshot into --dir (the template's /data).
		Dump: `command -v redis-cli >/dev/null || { echo "redis-cli is not in this image (the Dragonfly image ships it)" >&2; exit 127; }; ` +
			`[ -n "$REDIS_PASSWORD" ] && export REDISCLI_AUTH="$REDIS_PASSWORD"; D="${DRAGONFLY_DIR:-/data}"; rm -f "$D"/kild-backup*; ` +
			`redis-cli -p 6379 SAVE RDB kild-backup >&2; f=$(ls "$D"/kild-backup* 2>/dev/null | head -1); ` +
			`[ -n "$f" ] || { echo "Dragonfly wrote no snapshot to $D: check its --dir (set DRAGONFLY_DIR to it) and free disk space" >&2; exit 1; }; ` +
			`cat "$f"; r=$?; rm -f "$D"/kild-backup*; exit $r`,
		// At start Dragonfly loads the newest dump*.rdb / dump*summary.dfs in --dir (--dbfilename dump).
		Restore: `cat > "$KILD_DATA/dump.rdb"`,
		Mode:    "file",
		Ready: `redis-cli -p 6390 ping 2>/dev/null | grep -q PONG && exit 0; [ -e /tmp/kild-dragonfly ] || { touch /tmp/kild-dragonfly; ` +
			`(setsid dragonfly --logtostderr --port 6390 --bind 127.0.0.1 --dir "$KILD_DATA" --dbfilename dump --proactor_threads 1 >/dev/null 2>&1 </dev/null &); }; ` +
			`sleep 1; redis-cli -p 6390 ping | grep -q PONG`,
		Facts: `P=6379; [ -n "$KILD_DATA" ] && P=6390; [ -n "$REDIS_PASSWORD" ] && [ -z "$KILD_DATA" ] && export REDISCLI_AUTH="$REDIS_PASSWORD"; ` +
			`echo "keys=$(redis-cli -p $P dbsize)"`,
		Version: `dragonfly --version 2>/dev/null | head -1 | sed 's/^[^0-9]*\([0-9][0-9.]*\).*/\1/'`,
		Tools:   "redis-cli (the Dragonfly image ships it)",
	},
	"couchdb": couchDBEngine,
	"qdrant":  qdrantEngine,
	"scylla":  scyllaEngine,
}

// shHTTP defines req PORT METHOD PATH [HEADER]: one HTTP/1.0 request to
// 127.0.0.1 over bash's /dev/tcp, printing the raw response. The CouchDB and
// Qdrant images ship no curl or wget (both are Debian slim, which has bash).
// HEADER is a full header line ending in \r\n; HTTP/1.0 keeps the answer unchunked.
const shHTTP = `req() { bash -c 'exec 3<>"/dev/tcp/127.0.0.1/$0" || exit 1; ` +
	`printf "%s %s HTTP/1.0\r\nHost: localhost\r\nContent-Length: 0\r\n%b\r\n" "$1" "$2" "$3" >&3; cat <&3' "$@"; }; `

// couchDBEngine copies the data directory's .couch files: CouchDB's storage is
// append-only, so its docs call copying them live safe, view indexes (.shards)
// first so none is newer than its database. GNU tar's "file changed as we read
// it" (exit 1) is that append, not an error. Restores extract the files into
// the staged volume and start CouchDB on them to check it opens them.
var couchDBEngine = &Engine{
	Name: "couchdb",
	Dump: `cd "${COUCHDB_DATA:-/opt/couchdb/data}" || exit 1; L=""; for p in .shards shards *.couch; do [ -e "$p" ] && L="$L $p"; done; ` +
		`[ -n "$L" ] || { echo "No CouchDB data files in $PWD: is the data volume mounted at /opt/couchdb/data (or COUCHDB_DATA)?" >&2; exit 1; }; ` +
		`tar -cf - --warning=no-file-changed $L; r=$?; [ $r -le 1 ] || exit $r`,
	Restore: `cd "$KILD_DATA" && exec tar -xpf -`,
	Mode:    "file",
	Ready: shHTTP + `req 5984 GET /_up 2>/dev/null | head -1 | grep -q " 200" && exit 0; [ -e /tmp/kild-couchdb ] || { touch /tmp/kild-couchdb; ` +
		`(setsid /docker-entrypoint.sh /opt/couchdb/bin/couchdb >/dev/null 2>&1 </dev/null &); }; exit 1`,
	Facts: `cd "${KILD_DATA:-${COUCHDB_DATA:-/opt/couchdb/data}}/shards" 2>/dev/null || exit 0; ` +
		`find . -name '*.couch' | sed -e 's|^\./[^/]*/||' -e 's|\.[0-9]*\.couch$||' | sort -u | paste -sd, -`,
	Version: `echo "${COUCHDB_VERSION:-$(ls /opt/couchdb/lib 2>/dev/null | sed -n 's/^couch-\([0-9][0-9.]*\)$/\1/p' | head -1)}"`,
	Tools:   "tar",
}

// qdrantEngine takes a full storage snapshot (Qdrant docs, Snapshots: for one
// node), prints the file and deletes it. A full snapshot restores only when
// Qdrant starts (--storage-snapshot), so restores write it into the staged
// volume and start Qdrant on it.
var qdrantEngine = &Engine{
	Name: "qdrant",
	Dump: shHTTP + `K="$QDRANT__SERVICE__API_KEY"; R=$(req 6333 POST "/snapshots?wait=true" "${K:+api-key: $K\r\n}") || ` +
		`{ echo "Qdrant is not answering on 127.0.0.1:6333" >&2; exit 1; }; N=$(printf '%s' "$R" | grep -o '"name":"[^"]*"' | head -1 | cut -d'"' -f4); ` +
		`[ -n "$N" ] || { echo "Qdrant made no snapshot: $(printf '%s' "$R" | tail -c 300)" >&2; exit 1; }; ` +
		`D="${QDRANT__STORAGE__SNAPSHOTS_PATH:-/qdrant/snapshots}"; case "$D" in /*) ;; *) D="/qdrant/$D";; esac; ` +
		`cat "$D/$N"; r=$?; rm -f "$D/$N" "$D/$N.checksum"; exit $r`,
	Restore: `cat > "$KILD_DATA/kild-restore.snapshot"`,
	Mode:    "file",
	// /readyz needs no API key (Qdrant docs, Security).
	Ready: shHTTP + `req 6333 GET /readyz 2>/dev/null | head -1 | grep -q " 200" && { rm -f "$KILD_DATA/kild-restore.snapshot"; exit 0; }; ` +
		`[ -e /tmp/kild-qdrant ] || { touch /tmp/kild-qdrant; S=""; [ -f "$KILD_DATA/kild-restore.snapshot" ] && S="--storage-snapshot $KILD_DATA/kild-restore.snapshot"; ` +
		`(cd /qdrant && QDRANT__STORAGE__STORAGE_PATH="$KILD_DATA" setsid ./qdrant $S >/dev/null 2>&1 </dev/null &); }; exit 1`,
	Facts:   shHTTP + `K="$QDRANT__SERVICE__API_KEY"; req 6333 GET /collections "${K:+api-key: $K\r\n}" | grep -o '"name":"[^"]*"' | cut -d'"' -f4 | sort | paste -sd, -`,
	Version: `/qdrant/qdrant --version 2>/dev/null | sed 's/.* v*//'`,
	Tools:   "bash (Qdrant's image has it)",
}

// scyllaCQL runs cqlsh with the template's credentials (none against a server
// without PasswordAuthenticator). The image's entrypoint writes the host into
// ~/.cassandra/cqlshrc.
const scyllaCQL = `command -v cqlsh >/dev/null || { echo "cqlsh is not in this image" >&2; exit 127; }; ` +
	`Q() { if [ -n "$SCYLLA_PASSWORD" ] && [ -z "$KILD_DATA" ]; then cqlsh -u "${SCYLLA_USER:-cassandra}" -p "$SCYLLA_PASSWORD" "$@"; else cqlsh "$@"; fi; }; `

// scyllaEngine is a logical export, honest about its reach: the schema (DESC
// SCHEMA, without system keyspaces or roles) and every user table through
// cqlsh COPY TO as CSV, in one tar. It suits small and medium tables on one
// node (ScyllaDB's docs point large data at snapshots and Scylla Manager).
// Restores start ScyllaDB on the staged volume with the template's size flags
// and no auth (the workload is private), recreate the schema and COPY FROM
// each table; the live server adds its own superuser on its next start.
var scyllaEngine = &Engine{
	Name: "scylla",
	Dump: scyllaCQL + `T=$(mktemp -d) || exit 1; trap 'rm -rf "$T"' EXIT; mkdir "$T/k"; Q -e "DESC SCHEMA" > "$T/k/schema.cql" || exit 1; ` +
		`Q -e "SELECT keyspace_name, table_name FROM system_schema.tables" | awk -F'|' 'NF==2 {gsub(/ /,"",$1); gsub(/ /,"",$2); print $1" "$2}' | ` +
		`grep -v -e '^system' -e '^keyspace_name ' | while read -r ks tb; do Q -e "COPY \"$ks\".\"$tb\" TO '$T/k/$ks.$tb.csv' WITH HEADER = true" >&2 || exit 1; done || exit 1; ` +
		`tar -C "$T/k" -cf - .`,
	Restore: `mkdir -p "$KILD_DATA/kild-restore" && cd "$KILD_DATA/kild-restore" && exec tar -xpf -`,
	Mode:    "file",
	Ready: scyllaCQL + `[ -e /tmp/kild-scylla ] || { touch /tmp/kild-scylla; (setsid /docker-entrypoint.py --smp "${SCYLLA_SMP:-1}" --memory "${SCYLLA_MEMORY:-1G}" ` +
		`--overprovisioned 1 --developer-mode "${SCYLLA_DEVELOPER_MODE:-1}" >/dev/null 2>&1 </dev/null &); exit 1; }; ` +
		`Q -e "SELECT now() FROM system.local" >/dev/null 2>&1 || exit 1; R="$KILD_DATA/kild-restore"; [ -d "$R" ] || exit 0; ` +
		`[ -e "$R/.schema" ] || { Q -f "$R/schema.cql" >&2 && touch "$R/.schema"; } || exit 1; ` +
		`for f in "$R"/*.csv; do [ -e "$f" ] || continue; t=$(basename "$f" .csv); ks=${t%%.*}; tb=${t#*.}; ` +
		`Q -e "TRUNCATE \"$ks\".\"$tb\"; COPY \"$ks\".\"$tb\" FROM '$f' WITH HEADER = true" >&2 || exit 1; done; rm -rf "$R"`,
	Facts: scyllaCQL + `Q -e "SELECT keyspace_name FROM system_schema.keyspaces" | sed -n 's/^ *\([A-Za-z0-9_]*\) *$/\1/p' | ` +
		`grep -v -e '^system' -e '^keyspace_name$' -e '^$' | sort | paste -sd, -`,
	Version: `scylla --version 2>/dev/null | sed 's/-.*//'`,
	Tools:   "cqlsh and tar",
}

func mysqlEngine(name string) *Engine {
	// The system schemas are left out, so the target keeps its own users and
	// root password (a cross-environment restore does not take the source's).
	pre := `export MYSQL_PWD="${MARIADB_ROOT_PASSWORD:-$MYSQL_ROOT_PASSWORD}"; M=$(command -v mariadb || command -v mysql); ` +
		`D=$(command -v mariadb-dump || command -v mysqldump); A=$(command -v mariadb-admin || command -v mysqladmin); `
	return &Engine{
		Name: name,
		Dump: pre + `[ -n "$D" ] || { echo "mysqldump / mariadb-dump is not in this image" >&2; exit 127; }; ` +
			`DBS=$("$M" -uroot -N -e "select schema_name from information_schema.schemata where schema_name not in ('mysql','information_schema','performance_schema','sys')"); ` +
			`[ -n "$DBS" ] || { echo "-- no user databases"; exit 0; }; exec "$D" -uroot --single-transaction --quick --routines --events --triggers --databases $DBS`,
		Restore: pre + `exec "$M" -uroot`,
		Mode:    "exec",
		Ready:   pre + `"$A" ping -h 127.0.0.1 -uroot --silent`,
		Facts:   pre + `"$M" -uroot -N -e "select group_concat(schema_name order by schema_name) from information_schema.schemata where schema_name not in ('mysql','information_schema','performance_schema','sys')"`,
		Version: `(mariadbd --version 2>/dev/null || mysqld --version) | sed 's/.*Ver \([^ -]*\).*/\1/'`,
		Tools:   "mysqldump (or mariadb-dump) and mysql",
	}
}

// EngineByName returns a built-in engine strategy.
func EngineByName(name string) *Engine { return engines[name] }

// imageEngines maps image repositories (the last path element, or the full
// path for vendor images) to engines.
var imageEngines = map[string]string{
	"postgres": "postgres", "postgis": "postgres", "timescaledb": "postgres", "timescaledb-ha": "postgres", "pgvector": "postgres",
	"supabase/postgres": "postgres", "bitnami/postgresql": "postgres", "postgresql": "postgres",
	"mysql": "mysql", "percona": "mysql", "percona-server": "mysql", "bitnami/mysql": "mysql",
	"mariadb": "mariadb", "bitnami/mariadb": "mariadb",
	"redis": "redis", "valkey": "redis", "redis-stack-server": "redis", "bitnami/redis": "redis", "keydb": "redis",
	"dragonfly": "dragonfly", "dragonflydb/dragonfly": "dragonfly",
	"mongo": "mongo", "mongodb-community-server": "mongo", "bitnami/mongodb": "mongo",
	"couchdb": "couchdb", "apache/couchdb": "couchdb",
	"qdrant/qdrant":   "qdrant",
	"scylladb/scylla": "scylla",
}

// ImageEngine returns the engine an image reference runs, or "".
func ImageEngine(ref string) string {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	parts := strings.Split(ref, "/")
	if len(parts) >= 2 {
		if e := imageEngines[strings.Join(parts[len(parts)-2:], "/")]; e != "" {
			return e
		}
	}
	return imageEngines[path.Base(ref)]
}

// resourceSpec is the part of a resource's spec backups read.
type resourceSpec struct {
	Source struct {
		Image string `json:"image"`
	} `json:"source"`
	Config struct {
		Backups string `json:"backups"` // docs/20: off | daily | hourly
		Backup  *bool  `json:"backup"`  // volumes: x-kild volumes.<name>.backup

		RunAsUser string `json:"runAsUser"`
	} `json:"config"`
	// Engine and Backup are the database template's x-kild engine and backup
	// block (core/templates ServiceExt), when the template renderer stores them.
	Engine string `json:"engine"`
	Backup *struct {
		Dump    []string `json:"dump"`
		Restore []string `json:"restore"`
	} `json:"backup"`
	Template *struct {
		Engine string `json:"engine"`
		Backup *struct {
			Dump    []string `json:"dump"`
			Restore []string `json:"restore"`
		} `json:"backup"`
	} `json:"template"`
}

func specOf(r *domain.Resource) resourceSpec {
	var s resourceSpec
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // a malformed spec reads as defaults, as in core/deploy
	}
	return s
}

// TemplateBackup is the seam to the data agent's template format: the
// engine and x-kild.backup {dump, restore} commands a database resource was
// created with. The default reads "engine"/"backup" (or "template.engine" /
// "template.backup") from the resource spec; core/templates may replace it.
var TemplateBackup = func(r *domain.Resource) (engine string, dump, restore []string) {
	s := specOf(r)
	engine = s.Engine
	if s.Backup != nil {
		dump, restore = s.Backup.Dump, s.Backup.Restore
	}
	if t := s.Template; t != nil {
		engine = firstOf(engine, t.Engine)
		if t.Backup != nil && dump == nil {
			dump, restore = t.Backup.Dump, t.Backup.Restore
		}
	}
	return engine, dump, restore
}

// Detected is what Kild found out about a resource.
type Detected struct {
	Engine string `json:"engine" doc:"postgres, mysql, mariadb, redis, mongo, dragonfly, couchdb, qdrant, scylla, or empty."`
	Method string `json:"method" doc:"What auto picks: dump, archive, snapshot, or none."`
	Reason string `json:"reason" doc:"Why, in one sentence."`
}

// Detect works out the engine of a resource from its template, then its image.
// image is the running image when known (the serving deployment's), else "".
func Detect(r *domain.Resource, image string) (eng *Engine, how string) {
	if r == nil || isMachine(r) {
		return nil, ""
	}
	name, dump, restore := TemplateBackup(r)
	img := firstOf(image, specOf(r).Source.Image)
	if name == "" {
		if name = ImageEngine(img); name != "" {
			how = "the image " + img
		} else if r.InHA(domain.HADatabase, domain.HAMember) { // its image may have any name (pgha.image)
			name, how = "postgres", "its high-availability group"
		}
	} else {
		how = "its template"
	}
	if name == "redis" && ImageEngine(img) == "dragonfly" {
		name = "dragonfly" // explored as Redis (its template's engine), but no redis-server to restore with
	}
	e := engines[name]
	if e == nil {
		return nil, ""
	}
	if len(dump) > 0 || len(restore) > 0 { // the template's own commands win
		c := *e
		if len(dump) > 0 {
			c.Dump = e.Local + shellJoin(dump)
		}
		if len(restore) > 0 {
			c.Restore = e.Local + shellJoin(restore)
		}
		e = &c
	}
	return e, how
}

// shellJoin quotes argv for sh -c.
func shellJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return "exec " + strings.Join(q, " ")
}

// Plan is the method a backup of a resource uses.
type Plan struct {
	Method string // dump | archive | snapshot
	Engine *Engine
	Reason string
}

// PlanFor picks the method: requested ("auto" or explicit), the resource and
// whether its volume driver takes snapshots. Archiving a running database's
// files is refused (docs/08: file-level copies of a live database directory
// are corrupt); snapshots are allowed (crash consistent, like a power cut).
func PlanFor(method string, r *domain.Resource, image string, snapshots bool) (Plan, *Problem) {
	eng, how := Detect(r, image)
	if method == "" {
		method = "auto"
	}
	if isMachine(r) {
		return planMachine(method)
	}
	isVolume := r != nil && r.Kind == domain.KindVolume
	switch method {
	case "auto":
		switch {
		case eng != nil:
			return Plan{Method: "dump", Engine: eng, Reason: fmt.Sprintf("Detected %s from %s: a logical dump inside the running database.", eng.Name, how)}, nil
		case isVolume && snapshots:
			return Plan{Method: "snapshot", Reason: "The volume driver takes snapshots: snapshot, then archive the snapshot."}, nil
		case isVolume:
			return Plan{Method: "archive", Reason: "The volume driver has no snapshots: a tar archive of the volume through the workload that mounts it."}, nil
		}
		return Plan{}, problemf("nothing_to_back_up", "Nothing to back up on this resource",
			"It is not a database Kild recognises (by template or image) and not a volume.",
			"Back up the volumes it mounts instead (open the volume → Backups), or set its image to a known database (postgres, mysql, mariadb, redis, valkey, dragonfly, mongo, couchdb, qdrant, scylladb/scylla).", nil)
	case "dump":
		if eng == nil {
			return Plan{}, problemf("no_dump_engine", "No dump method for this resource",
				"Kild dumps postgres, mysql, mariadb, redis/valkey, dragonfly, mongo, couchdb, qdrant and scylla, detected from the database template or the image name; this resource matches none.",
				"Use method archive or snapshot on its volume, or add an x-kild backup block {dump, restore} to its template.", nil)
		}
		return Plan{Method: "dump", Engine: eng, Reason: "Dump requested."}, nil
	case "archive":
		if eng != nil {
			return Plan{}, problemf("live_database_archive", "A file copy of a running database is refused",
				fmt.Sprintf("This resource runs %s. Copying the files of a live database directory gives a backup that is usually corrupt (pages are written while the copy runs).", eng.Name),
				"Use method dump (the default, a consistent logical dump), or snapshot if the volume driver supports it.", nil)
		}
		if !isVolume {
			return Plan{}, problemf("archive_needs_volume", "Archive backups work on volumes", "This resource is not a volume.", "Back up the volume resource it mounts instead.", nil)
		}
		return Plan{Method: "archive", Reason: "Archive requested."}, nil
	case "snapshot":
		if !snapshots {
			return Plan{}, problemf("no_snapshots", "The volume driver takes no snapshots",
				"Snapshot backups need a driver with snapshots (v/btrfs, v/zfs); v/dir and v/image have none.",
				"Bind the volume to a snapshot driver in Settings → Components, or use method "+map[bool]string{true: "dump", false: "archive"}[eng != nil]+".", nil)
		}
		return Plan{Method: "snapshot", Engine: eng, Reason: "Snapshot requested."}, nil
	}
	return Plan{}, problemf("bad_method", fmt.Sprintf("Unknown backup method %q", method), "Methods are auto, dump, archive and snapshot.", "Pick one of those.", nil)
}

func firstOf(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
