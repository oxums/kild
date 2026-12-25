package pgha

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/pitr"
)

// Facts are what a running database says of itself before it becomes a group.
type Facts struct {
	Version     int               `json:"version"` // server_version_num
	User        string            `json:"user"`
	Super       bool              `json:"super"`
	Recovery    bool              `json:"recovery"`
	DataDir     string            `json:"dataDir"`
	HBA         string            `json:"hba"`
	Conf        string            `json:"conf"`
	PostgresDB  bool              `json:"postgresDb"`
	Tablespaces []string          `json:"tablespaces"`
	Slots       []slotFact        `json:"slots"`
	Preload     string            `json:"preload"`
	Settings    map[string]string `json:"settings"`
	CommandLine map[string]string `json:"commandLine"`
	Collations  []string          `json:"collations"` // of databases that sort text with the C library, "C" left out
	Role        bool              `json:"role"`       // kild_ha exists

	Extensions map[string][]string `json:"-"` // extension → databases
	Libc       string              `json:"-"` // "glibc 2.41" or "musl"
	WalLink    bool                `json:"-"`
	Cluster    bool                `json:"-"` // it runs in a cluster of its own (c/kubernetes)

	Name, Image, DeploymentID, VolumeID string `json:"-"`
	MountPath, Node                     string `json:"-"`
	Used, Size, Free                    int64  `json:"-"` // of the volume
}

type slotFact struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func (f *Facts) major() int { return f.Version / 10000 }

// ImageFacts are what the group's image has.
type ImageFacts struct {
	Patroni, Libc string
	Major         int
	Controls      []string // extensions it can create
	Libraries     []string // that a server can load
}

// serverSettings are what paramsFor and the checks read.
const serverSettings = `'max_connections','max_worker_processes','max_prepared_transactions','max_locks_per_transaction','track_commit_timestamp','wal_keep_size','wal_keep_segments','max_wal_senders','max_replication_slots','wal_level','synchronous_standby_names'`

// factsSQL asks for one JSON object.
const factsSQL = `SELECT json_build_object('version', current_setting('server_version_num')::int, 'user', current_user, 'super', (SELECT rolsuper FROM pg_roles WHERE rolname = current_user), 'recovery', pg_is_in_recovery(),
'dataDir', current_setting('data_directory'), 'hba', current_setting('hba_file'), 'conf', current_setting('config_file'), 'postgresDb', EXISTS (SELECT FROM pg_database WHERE datname = 'postgres' AND datallowconn),
'tablespaces', (SELECT coalesce(json_agg(spcname), '[]') FROM pg_tablespace WHERE oid >= 16384), 'slots', (SELECT coalesce(json_agg(json_build_object('name', slot_name, 'type', slot_type)), '[]') FROM pg_replication_slots),
'preload', concat_ws(',', nullif(current_setting('shared_preload_libraries'), ''), nullif(current_setting('session_preload_libraries'), '')), 'role', EXISTS (SELECT FROM pg_roles WHERE rolname = '` + roleName + `'),
'collations', (SELECT coalesce(json_agg(DISTINCT datcollate), '[]') FROM pg_database WHERE datallowconn AND datcollate NOT IN ('C', 'POSIX', 'C.UTF-8', 'C.utf8') AND coalesce(to_jsonb(pg_database)->>'datlocprovider', 'c') = 'c'),
'settings', (SELECT json_object_agg(name, setting) FROM pg_settings WHERE name IN (` + serverSettings + `)),
'commandLine', (SELECT coalesce(json_object_agg(name, setting), '{}') FROM pg_settings WHERE source = 'command line'));`

// extensionsSQL runs in every database: one JSON pair a line.
const extensionsSQL = `SELECT json_build_array(current_database(), extname) FROM pg_extension;`

// notParams are command line settings that Patroni or the group's image decide.
var notParams = []string{"config_file", "hba_file", "ident_file", "data_directory", "listen_addresses", "port", "unix_socket_directories", "cluster_name", "hot_standby", "wal_level", "wal_log_hints", "external_pid_file", "restore_command", "archive_mode", "primary_conninfo"}

func readFacts(raw string) (*Facts, error) {
	f := &Facts{Extensions: map[string][]string{}}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), f); err != nil {
		return nil, fmt.Errorf("the database's answer about itself can't be read: %w", err)
	}
	return f, nil
}

// Finding is one thing the check says. One that blocks has to be dealt with first.
type Finding struct {
	Code   string `json:"code"`
	What   string `json:"what"`
	Why    string `json:"why"`
	Fix    string `json:"fix"`
	Blocks bool   `json:"blocks"`
}

func (f Finding) problem() error { return refuse(f.Code, f.What, f.Why, f.Fix, nil) }

// judge says what stands in the way of a conversion. Pure. img is nil as long
// as nobody looked into the image.
func judge(f *Facts, img *ImageFacts, image string, replicas int) []Finding {
	var out []Finding
	no := func(code, what, why, fix string) { out = append(out, Finding{code, what, why, fix, true}) }
	note := func(code, what, why, fix string) { out = append(out, Finding{code, what, why, fix, false}) }

	if f.Cluster {
		no("in_cluster", f.Name+" runs in a Kubernetes cluster", "The group's voters and proxies are made for Kild's own machines, and private names do not reach from those into a cluster. The database would stop and not come up as a group.",
			"Move it to Kild's own machines (back it up, change Container backend in Settings › Deploy, restore the backup), or use an operator of the cluster, such as CloudNativePG.")
	}
	if f.major() < 14 {
		no("version_unsupported", fmt.Sprintf("Postgres %d is too old for a group", f.major()), "The group's image exists for 14 and later.", fmt.Sprintf("Upgrade first: kild db upgrade %s --image postgres:18.", f.Name))
	}
	if !f.Super {
		no("no_superuser", f.User+" is not a superuser", "Patroni manages the server with the user from POSTGRES_USER, and that one may not do it here.", "Run ALTER ROLE \""+f.User+"\" SUPERUSER; as a superuser, then try again.")
	}
	if f.Recovery {
		no("is_replica", f.Name+" is a replica of another server", "A group has to start from a server that takes writes.", "Promote it first (SELECT pg_promote();), then try again.")
	}
	if !f.PostgresDB {
		no("no_postgres_db", "The database \"postgres\" is missing", "Patroni connects to it to look after the server.", "Run CREATE DATABASE postgres; in it, then try again.")
	}
	in := func(dir, file string) bool { return strings.HasPrefix(file, strings.TrimSuffix(dir, "/")+"/") }
	for _, x := range [][2]string{{"postgresql.conf", f.Conf}, {"pg_hba.conf", f.HBA}} {
		if x[1] != "" && !in(f.DataDir, x[1]) {
			no("config_outside", x[0]+" is outside of the data directory", x[1]+" is a file of this container. Each member needs the same settings, and gets them with the copied data directory.",
				"Move the settings into the database (ALTER SYSTEM SET …, or the "+x[0]+" in "+f.DataDir+"), take the file and its -c option away, deploy, then try again.")
		}
	}
	if f.MountPath != "" && f.DataDir != f.MountPath && !in(f.MountPath, f.DataDir) {
		no("data_outside", "The data is not on the volume", "Postgres writes to "+f.DataDir+", and the volume is at "+f.MountPath+".", "Mount the volume there, or set PGDATA to a folder of it.")
	}
	if len(f.Tablespaces) > 0 || f.WalLink {
		what := "tablespaces: " + strings.Join(f.Tablespaces, ", ")
		if f.WalLink {
			what = "pg_wal is a link"
		}
		no("tablespaces", "Data outside of the data directory", what+". A copy of it on another machine would point nowhere.", "Move everything back into the data directory (ALTER TABLE … SET TABLESPACE pg_default; DROP TABLESPACE …), then try again.")
	}
	for _, s := range f.Slots {
		if s.Type == "logical" {
			note("logical_slots", "Logical replication starts over after a failover", "The slot "+s.Name+" exists on the primary only.", "After a failover, create the slot again and copy its tables anew, or use a slot with failover = true (Postgres 17 and later).")
		} else if !strings.HasPrefix(s.Name, "kild_") {
			no("foreign_slot", "Another server replicates from this one", "The slot "+s.Name+" is not Kild's. Patroni removes slots it does not know, and that server would lose its place.", fmt.Sprintf("If nothing uses it any more: SELECT pg_drop_replication_slot('%s'); then try again.", s.Name))
		}
	}
	if v := f.Settings["synchronous_standby_names"]; v != "" {
		no("sync_names", "synchronous_standby_names is set already", "It says "+v+". In a group Patroni decides that.", "ALTER SYSTEM RESET synchronous_standby_names; SELECT pg_reload_conf(); then try again.")
	}
	if _, err := keep(f); err != nil {
		no("disk_low", "Too little disk space", fmt.Sprintf("%s is free next to the data. While a replica is away the primary keeps its log for it, and may use half of what is free.", backup.HumanBytes(f.Free)), "Give the volume more room (its Size setting), or free at least 128 MiB on its disk, then try again.")
	}
	if replicas > 0 && f.Used > 0 {
		note("copies", fmt.Sprintf("Each replica needs another %s", backup.HumanBytes(f.Used)), "A replica is a whole copy of the data on a machine of its own.", "")
	}
	if img == nil {
		return out
	}
	if img.Major != f.major() {
		no("image_version", fmt.Sprintf("%s holds Postgres %d", image, img.Major), fmt.Sprintf("The database runs %d, and its files only start with that.", f.major()), "Put {major} into pgha.image, or name an image of the same version.")
	}
	if img.Patroni == "" {
		no("image_no_patroni", image+" has no Patroni", "Without it nothing decides who the primary is.", f.build())
	}
	if missing := absent(f, img); len(missing) > 0 {
		no("extensions_missing", "The group's image lacks "+strings.Join(missing, ", "), "The database uses that, and a member without it does not start or can't answer.", f.build())
	}
	switch {
	case strings.HasPrefix(f.Libc, "musl") != strings.HasPrefix(img.Libc, "musl"):
		no("other_libc", "The database runs on another C library than the group's image", "It has "+f.Libc+", the image "+img.Libc+". They sort text differently, so indexes would give wrong answers.",
			"Move the data into an image on Debian first: back it up, switch the image to postgres:"+fmt.Sprint(f.major())+" with an empty volume, restore the backup, then try again.")
	case f.Libc != img.Libc && len(f.Collations) > 0:
		no("other_libc", "The group's image has another version of the C library", "The database runs with "+f.Libc+", the image has "+img.Libc+", and "+strings.Join(f.Collations, ", ")+" may sort differently in it. Then indexes on text give wrong answers.",
			"Deploy the database with the newest postgres:"+fmt.Sprint(f.major())+" first, and run REINDEX DATABASE and ALTER DATABASE … REFRESH COLLATION VERSION in it. Or keep your version: "+f.build())
	}
	return out
}

// buildContext is the folder with the image's Dockerfile, which docker build
// reads by itself: the machine of whoever reads the message has no copy of it.
const buildContext = "https://github.com/oxums/kild.git#master:images/postgres-ha"

// build says how to make an image for a group of this database, on the one it
// runs now: that has its extensions and sorts text as its indexes do.
func (f *Facts) build() string {
	base := f.Image
	if strings.HasPrefix(f.Libc, "musl") { // Alpine, which members can't be
		base = "postgres:" + fmt.Sprint(f.major())
	}
	tag := " <registry>/postgres-ha:" + fmt.Sprint(f.major())
	return "Build the group's image on yours and use that: docker build --build-arg BASE=" + base + " -t" + tag + " " + buildContext + ", then docker push" + tag + ", then kild config set pgha.image <registry>/postgres-ha:{major}."
}

// absent names the extensions and libraries in use that the image lacks, with where they are used.
func absent(f *Facts, img *ImageFacts) []string {
	var out []string
	for _, e := range sortedKeys(f.Extensions) {
		if !slices.Contains(img.Controls, e) {
			out = append(out, fmt.Sprintf("%s (in %s)", e, strings.Join(f.Extensions[e], ", ")))
		}
	}
	for _, l := range strings.Split(f.Preload, ",") {
		l = strings.TrimSuffix(strings.TrimPrefix(strings.Trim(strings.TrimSpace(l), `"`), "$libdir/"), ".so")
		if l != "" && !slices.Contains(img.Libraries, l) && !slices.ContainsFunc(out, func(s string) bool { return strings.HasPrefix(s, l+" ") }) {
			out = append(out, l+" (shared_preload_libraries)")
		}
	}
	return out
}

func firstBlock(fs []Finding) error {
	for _, f := range fs {
		if f.Blocks {
			return f.problem()
		}
	}
	return nil
}

// params are the server parameters of a group made from f.
func (f *Facts) params(keepMB int64) map[string]string {
	p := paramsFor(f.Settings, keepMB)
	for k, v := range f.CommandLine {
		if _, set := p[k]; !set && !slices.Contains(notParams, k) {
			p[k] = v
		}
	}
	return p
}

// keep is how much log a primary may keep for a replica, in MB, when nobody set
// pgha.max_retained (dynamic). It is chosen like the continuous archive's
// (core/pitr): both keep it on the same disk.
func keep(f *Facts) (int64, error) {
	n, p := pitr.KeepMB(0, f.Size, f.Used, f.Free, 0)
	if p != nil {
		return 0, p
	}
	return n, nil
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// ---- scripts ----

const (
	// scriptSQL reads SQL from its input. The image's own rules trust the
	// socket; the password is there for a database whose rules do not.
	scriptSQL = `unset PGHOST PGHOSTADDR PGSERVICE PGOPTIONS; export PGPASSWORD="${POSTGRES_PASSWORD:-$PGPASSWORD}" PGAPPNAME=kild-ha; ` +
		`exec psql -X -qAt -w -v ON_ERROR_STOP=1 -v VERBOSITY=terse -p "${PGPORT:-5432}" -U "${POSTGRES_USER:-${PGUSER:-postgres}}" -d "${KILD_DB:-postgres}" -f -`

	// scriptExtensions asks every database.
	scriptExtensions = `unset PGHOST PGHOSTADDR PGSERVICE PGOPTIONS; export PGPASSWORD="${POSTGRES_PASSWORD:-$PGPASSWORD}" PGAPPNAME=kild-ha; ` +
		`q() { psql -X -qAt -w -v ON_ERROR_STOP=1 -p "${PGPORT:-5432}" -U "${POSTGRES_USER:-${PGUSER:-postgres}}" -d "$1" -c "$2"; }; ` +
		`q template1 "SELECT datname FROM pg_database WHERE datallowconn" | while IFS= read -r d; do q "$d" "$KILD_SQL" || exit 1; done`

	scriptLibc = `if ls /lib/ld-musl-* >/dev/null 2>&1; then echo musl; else echo "glibc $(getconf GNU_LIBC_VERSION 2>/dev/null | sed 's/glibc //')"; fi; [ ! -L "$KILD_DIR/pg_wal" ] || echo wal-link; exit 0`

	// scriptImage says what the group's image has.
	scriptImage = `D=$(pg_config --sharedir 2>/dev/null || dirname "$(ls -d /usr/share/postgresql/*/extension | tail -n 1)"); L=$(pg_config --pkglibdir 2>/dev/null || ls -d /usr/lib/postgresql/*/lib | tail -n 1); ` +
		`echo "patroni $(patroni --version 2>/dev/null | awk '{print $2}')"; echo "major $(postgres --version | sed 's/[^0-9]*\([0-9]*\).*/\1/')"; ` +
		`if ls /lib/ld-musl-* >/dev/null 2>&1; then echo "libc musl"; else echo "libc glibc $(getconf GNU_LIBC_VERSION | sed 's/glibc //')"; fi; ` +
		`for f in "$D"/extension/*.control; do [ ! -e "$f" ] || { f=${f##*/}; echo "control ${f%.control}"; }; done; for f in "$L"/*.so; do [ ! -e "$f" ] || { f=${f##*/}; echo "library ${f%.so}"; }; done`

	// scriptHurry makes a stop that waits for clients a fast one. Kild asks every
	// container to stop with SIGTERM, on which Postgres lets its clients go on
	// and refuses new ones, until the time is up and it is killed.
	scriptHurry = `f="$KILD_DATA/postmaster.pid"; while [ -s "$f" ]; do case "$(sed -n 8p "$f")" in stopping*) p=$(sed -n 1p "$f"); ` +
		`kill -INT "$p" 2>/dev/null || gosu postgres kill -INT "$p" 2>/dev/null || su-exec postgres kill -INT "$p"; exit;; esac; sleep 0.2; done`

	// scriptState prints how the server of a data directory was left and up to where its log goes.
	scriptState = `LC_ALL=C pg_controldata "$KILD_DATA" | sed -n 's/^Database cluster state: */state /p; s/^Latest checkpoint location: */checkpoint /p; s/^Latest checkpoint.s TimeLineID: */timeline /p'`

	// scriptMeet says "apart" of a stopped member's data that has a timeline
	// from KILD_SINCE on, and says "gone" once it has deleted that, with
	// KILD_FRESH=on. The mark is for a machine that dies in the middle. The control
	// file goes first: no server starts with what is left, and Patroni would not copy over it.
	// While that is there the mark says nothing: the data may have led since, and members copied it with the mark.
	scriptMeet = `set -e; [ -d "$KILD_DATA" ] || exit 0; cd "$KILD_DATA"; if [ ! -e .kild-apart ] || [ -e global/pg_control ]; then [ -s PG_VERSION ] || exit 0; ` +
		`t=$(LC_ALL=C pg_controldata . | sed -n "s/^Latest checkpoint's TimeLineID: *//p"); ` +
		`for f in pg_wal/[0-9A-F]*.history; do [ -e "$f" ] || continue; f=${f##*/}; n=$((0x${f%.history})); [ "$n" -le "${t:-0}" ] || t=$n; done; ` +
		`[ "${t:-0}" -ge "$KILD_SINCE" ] || exit 0; fi; [ "$KILD_FRESH" = on ] || { echo apart; exit 0; }; ` +
		`: > .kild-apart; sync; rm -f global/pg_control; sync; find . -mindepth 1 ! -name .kild-apart -delete; rm .kild-apart; sync; echo gone`

	// scriptReach logs in where a replica gets its log from, with what it was given
	// for that. One without a control file never had all of the data, and nothing to lose.
	scriptReach = `[ -s "$KILD_DATA/global/pg_control" ] || exit 0; as() { if [ "$(id -u)" = 0 ]; then gosu postgres "$@"; else "$@"; fi; }; c=$(as postgres -C primary_conninfo -D "$KILD_DATA"); ` +
		`[ -n "$c" ] || { echo "it was not told yet who the primary is" >&2; exit 1; }; as psql "$c replication=true connect_timeout=10" -X -qAt -w -c IDENTIFY_SYSTEM`

	// scriptMark prints something else as long as a server that takes no
	// connections gets on: it reads its log, is rewound, or is copied. Patroni
	// starts those programs by their bare names, a wrapper of Debian's with the path.
	scriptMark = `for f in /proc/[0-9]*/cmdline; do a=$(tr '\0' ' ' < "$f" 2>/dev/null) || continue; case "$a" in ` +
		`"postgres: "*startup*) echo "$a";; pg_rewind\ *|*/pg_rewind\ *|pg_basebackup\ *|*/pg_basebackup\ *|postgres\ --single*|*/postgres\ --single*) date +%s;; esac; done; ` +
		`LC_ALL=C pg_controldata "$KILD_DATA" | sed -n '/^Latest checkpoint location/p; /^Minimum recovery ending location/p'`

	// scriptClean turns a member's data directory back into a plain server's:
	// what Patroni wrote goes, and postgresql.conf is the one from before.
	scriptClean = `set -e; cd "$KILD_DATA"; [ -s PG_VERSION ] || { echo "there is no database in $KILD_DATA" >&2; exit 1; }; ` +
		pitr.Plain +
		`for s in pg_replslot/*; do n=${s##*/}; case " $KILD_SLOTS " in *" $n "*) rm -rf "$s";; esac; done; ` +
		`[ "$(id -u)" != 0 ] || chown -R postgres "$KILD_DATA"; sync`
)

// left is what scriptState says.
type left struct {
	State      string
	Checkpoint uint64
	Timeline   int
}

func readLeft(out string) (*left, error) {
	l := &left{}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch k {
		case "state":
			l.State = strings.TrimSpace(v)
		case "checkpoint":
			l.Checkpoint = lsn(v)
		case "timeline":
			_, _ = fmt.Sscanf(strings.TrimSpace(v), "%d", &l.Timeline)
		}
	}
	if l.State == "" || l.Checkpoint == 0 {
		return nil, fmt.Errorf("the state of the stopped database can't be read: %q", short(out))
	}
	return l, nil
}

// lsn reads a position in the log, 0 when it is none.
func lsn(s string) uint64 {
	var hi, lo uint64
	if n, _ := fmt.Sscanf(strings.TrimSpace(s), "%X/%X", &hi, &lo); n != 2 {
		return 0
	}
	return hi<<32 | lo
}
