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
// point-in-time RDB from the replication stream), mongodump --archive --gzip.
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
		Tools:     "pg_dumpall and psql",
		Local:     pgLocal,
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
		Restore:    `A=""; [ -n "$MONGO_INITDB_ROOT_USERNAME" ] && A="-u $MONGO_INITDB_ROOT_USERNAME -p $MONGO_INITDB_ROOT_PASSWORD --authenticationDatabase admin"; exec mongorestore --archive --gzip --drop $A`,
		Mode:       "exec",
		Ready:      `M=$(command -v mongosh || command -v mongo); "$M" --quiet --host 127.0.0.1 --eval 'db.adminCommand("ping").ok' | grep -q 1`,
		Version:    `mongod --version | head -1 | sed 's/.*v//'`,
		Compressed: true,
		Tools:      "mongodump and mongorestore",
	},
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
	"redis": "redis", "valkey": "redis", "redis-stack-server": "redis", "bitnami/redis": "redis", "keydb": "redis", "dragonfly": "redis",
	"mongo": "mongo", "mongodb-community-server": "mongo", "bitnami/mongodb": "mongo",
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
	Engine string `json:"engine" doc:"postgres, mysql, mariadb, redis, mongo, or empty."`
	Method string `json:"method" doc:"What auto picks: dump, archive, snapshot, or none."`
	Reason string `json:"reason" doc:"Why, in one sentence."`
}

// Detect works out the engine of a resource from its template, then its image.
// image is the running image when known (the serving deployment's), else "".
func Detect(r *domain.Resource, image string) (eng *Engine, how string) {
	if r == nil {
		return nil, ""
	}
	name, dump, restore := TemplateBackup(r)
	if name == "" {
		img := firstOf(image, specOf(r).Source.Image)
		if name = ImageEngine(img); name != "" {
			how = "the image " + img
		}
	} else {
		how = "its template"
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
			"Back up the volumes it mounts instead (open the volume → Backups), or set its image to a known database (postgres, mysql, mariadb, redis, valkey, mongo).", nil)
	case "dump":
		if eng == nil {
			return Plan{}, problemf("no_dump_engine", "No dump method for this resource",
				"Kild dumps postgres, mysql, mariadb, redis/valkey and mongo, detected from the database template or the image name; this resource matches none.",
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
				"Snapshot backups need a driver with snapshots (v/btrfs, v/zfs); v/dir has none.",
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
