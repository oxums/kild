package pgupgrade

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/backup"
)

// minMajor is the oldest version an upgrade starts from: pg_dump, pg_basebackup
// and the catalog questions are the same from here on.
const minMajor = 12

// Levels of a Finding.
const (
	Block = "block"
	Warn  = "warn"
	Info  = "info"
)

// Finding is something the check has to say.
type Finding struct {
	Code  string   `json:"code"`
	Level string   `json:"level" enum:"block,warn,info" doc:"block: the upgrade does not start until it is fixed."`
	What  string   `json:"what"`
	Why   string   `json:"why"`
	Fix   string   `json:"fix,omitempty"`
	Items []string `json:"items" nullable:"false" doc:"What it is about: extensions, settings, databases."`
}

// The question to the live server. to_jsonb asks for columns only some versions have.
const liveCluster = `SELECT json_build_array('version', current_setting('server_version_num'), current_setting('server_version'));
SELECT json_build_array('conf', name, setting, source, coalesce(sourcefile, '')) FROM pg_settings WHERE source IN ('configuration file', 'command line') OR name IN ('data_directory', 'data_checksums', 'wal_segment_size', 'config_file', 'shared_preload_libraries', 'cron.database_name');
SELECT json_build_array('db', datname, pg_encoding_to_char(encoding), datcollate, datctype, coalesce(to_jsonb(d)->>'datlocprovider', 'c'), coalesce(to_jsonb(d)->>'datlocale', to_jsonb(d)->>'daticulocale', ''), datallowconn::text, datistemplate::text, datconnlimit::text, pg_database_size(oid)::text, quote_ident(datname)) FROM pg_database d ORDER BY oid;
SELECT json_build_array('slot', slot_name, slot_type, coalesce(database, ''), active::text) FROM pg_replication_slots;
SELECT json_build_array('prepared', gid, database) FROM pg_prepared_xacts;
SELECT json_build_array('tablespace', spcname) FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global');
SELECT json_build_array('super', rolname, quote_ident(rolname), current_setting('is_superuser')) FROM pg_roles WHERE oid = 10;
SELECT json_build_array('roleconf', split_part(c, '=', 1), 'ALTER ' || CASE WHEN setrole = 0 THEN 'DATABASE ' || quote_ident(d.datname) ELSE 'ROLE ' || quote_ident(pg_get_userbyid(setrole)) || coalesce(' IN DATABASE ' || quote_ident(d.datname), '') END || ' RESET ' || split_part(c, '=', 1) || ';', lower(substr(c, strpos(c, '=') + 1))) FROM pg_db_role_setting s LEFT JOIN pg_database d ON d.oid = s.setdatabase, unnest(setconfig) c;
SELECT json_build_array('recovery', pg_is_in_recovery()::text);
SELECT json_build_array('subscription', d.datname || '.' || subname, 'ALTER SUBSCRIPTION ' || quote_ident(subname) || ' ENABLE;') FROM pg_subscription s JOIN pg_database d ON d.oid = s.subdbid;
SELECT json_build_array('icu', coalesce(max(pg_collation_actual_version(oid)), '')) FROM pg_collation WHERE collname = 'und-x-icu';
`

const liveDatabase = `SELECT json_build_array('ext', extname, extversion) FROM pg_extension WHERE extname <> 'plpgsql';
SELECT json_build_array('badindex', indexrelid::regclass::text) FROM pg_index WHERE NOT indisvalid AND NOT EXISTS (SELECT FROM pg_class c WHERE c.oid = indexrelid AND c.relkind = 'I');
SELECT json_build_array('type', t.typname, min(a.attrelid::regclass::text || '.' || a.attname)) FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_type t0 ON t0.oid = a.atttypid JOIN pg_type t ON t.oid = CASE WHEN t0.typelem <> 0 AND t0.typlen = -1 THEN t0.typelem ELSE t0.oid END
 WHERE a.attnum > 0 AND NOT a.attisdropped AND c.relkind IN ('r', 'p', 'm', 'v', 'f') AND t.typnamespace = 'pg_catalog'::regnamespace AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' GROUP BY t.typname;
SELECT json_build_array('textpart', p.partrelid::regclass::text) FROM pg_partitioned_table p WHERE partstrat <> 'h' AND EXISTS (SELECT FROM unnest(p.partcollation::oid[]) c WHERE c NOT IN (0, 950, 951));
SELECT json_build_array('textindex', count(*)::text, coalesce(sum(pg_relation_size(indexrelid)), 0)::text) FROM pg_index i WHERE indrelid >= 16384 AND EXISTS (SELECT FROM unnest(i.indcollation::oid[]) c WHERE c NOT IN (0, 950, 951));
`

const probeSQL = `SELECT json_build_array('version', current_setting('server_version_num'), current_setting('server_version'));
SELECT json_build_array('setting', name) FROM pg_settings;
SELECT json_build_array('ext', name, default_version) FROM pg_available_extensions;
SELECT json_build_array('type', typname) FROM pg_type WHERE typnamespace = 'pg_catalog'::regnamespace;
SELECT json_build_array('path', name, setting) FROM pg_config;
SELECT json_build_array('icu', coalesce(max(pg_collation_actual_version(oid)), '')) FROM pg_collation WHERE collname = 'und-x-icu';
`

type database struct {
	Name, Encoding, Collate, Ctype, Provider, Locale string
	Allow, Template                                  bool
	Limit                                            int
	Size                                             int64
	Quoted                                           string
}

type setting struct{ Value, Source, File string }

// liveInfo is what the running server says of itself.
type liveInfo struct {
	Version     int
	VersionText string
	Conf        map[string]setting
	DBs         []database
	Ext         map[string]string // extension -> its newest installed version
	ExtIn       map[string][]string
	Types       map[string]string // type -> a column of it
	lines       []line            // the rest, by kind
	LibcKind    string
	Libc        string
	ICU         string
	WALLink     bool
	Super       string
	SuperQuoted string
	IsSuper     bool
	TextIndexes int64
}

func (l *liveInfo) major() int { return l.Version / 10000 }

// of lists the first values of the lines of a kind.
func (l *liveInfo) of(kind string) (out []string) {
	for _, x := range l.lines {
		if x.at(0) == kind {
			out = append(out, x.at(1))
		}
	}
	return out
}

func (l *liveInfo) dataDir() string { return path.Clean(l.Conf["data_directory"].Value) }

func (l *liveInfo) open() []database {
	return slices.DeleteFunc(slices.Clone(l.DBs), func(d database) bool { return !d.Allow })
}

func readLive(cluster []line) *liveInfo {
	l := &liveInfo{Conf: map[string]setting{}, Ext: map[string]string{}, ExtIn: map[string][]string{}, Types: map[string]string{}}
	for _, x := range cluster {
		switch x.at(0) {
		case "version":
			l.Version, _ = strconv.Atoi(x.at(1))
			l.VersionText = x.at(2)
		case "conf":
			l.Conf[x.at(1)] = setting{x.at(2), x.at(3), x.at(4)}
		case "db":
			n, _ := strconv.Atoi(x.at(9))
			size, _ := strconv.ParseInt(x.at(10), 10, 64)
			l.DBs = append(l.DBs, database{Name: x.at(1), Encoding: x.at(2), Collate: x.at(3), Ctype: x.at(4), Provider: x.at(5), Locale: x.at(6), Allow: x.at(7) == "true", Template: x.at(8) == "true", Limit: n, Size: size, Quoted: x.at(11)})
		case "super":
			l.Super, l.SuperQuoted, l.IsSuper = x.at(1), x.at(2), x.at(3) == "on"
		case "icu":
			l.ICU = x.at(1)
		default:
			l.lines = append(l.lines, x)
		}
	}
	return l
}

func (l *liveInfo) addDatabase(db string, ls []line) {
	for _, x := range ls {
		switch x.at(0) {
		case "ext":
			l.ExtIn[x.at(1)] = append(l.ExtIn[x.at(1)], db)
			if older(l.Ext[x.at(1)], x.at(2)) {
				l.Ext[x.at(1)] = x.at(2)
			}
		case "type":
			l.Types[x.at(1)] = db + "." + x.at(2)
		case "textindex":
			n, _ := strconv.ParseInt(x.at(2), 10, 64)
			l.TextIndexes += n
		default:
			l.lines = append(l.lines, line{x.at(0), db + "." + x.at(1)})
		}
	}
}

// probeInfo is what a server of the new image says of itself.
type probeInfo struct {
	Version     int
	VersionText string
	Settings    map[string]bool
	Ext         map[string]string
	Types       map[string]bool
	Path        map[string]string
	LibcKind    string
	Libc        string
	ICU         string
	PGData      string   // the image's default
	NoLibs      []string // preloaded libraries it lacks
	NoLocales   []string // databases whose locale it can't do, with its words
}

// takes says whether the new version knows a setting and takes that value.
// Since 19 plain strings are always standard ones.
func (p *probeInfo) takes(name, value string) bool {
	name = strings.ToLower(name)
	return (p.Settings[name] || strings.Contains(name, ".")) && (name != "standard_conforming_strings" || value != "off" || p.major() < 19)
}

func (p *probeInfo) major() int { return p.Version / 10000 }

func readProbe(ls []line) *probeInfo {
	p := &probeInfo{Settings: map[string]bool{}, Ext: map[string]string{}, Types: map[string]bool{}, Path: map[string]string{}}
	for _, x := range ls {
		switch x.at(0) {
		case "version":
			p.Version, _ = strconv.Atoi(x.at(1))
			p.VersionText = x.at(2)
		case "setting":
			p.Settings[strings.ToLower(x.at(1))] = true
		case "ext":
			p.Ext[x.at(1)] = x.at(2)
		case "type":
			p.Types[x.at(1)] = true
		case "path":
			p.Path[x.at(1)] = x.at(2)
		case "icu":
			p.ICU = x.at(1)
		}
	}
	return p
}

// older compares versions like 0.8.0 number by number. What can't be compared is not older.
func older(a, b string) bool {
	if a == "" {
		return b != ""
	}
	x, y := strings.FieldsFunc(a, notDigit), strings.FieldsFunc(b, notDigit)
	for i := range min(len(x), len(y)) {
		n, _ := strconv.Atoi(x[i])
		m, _ := strconv.Atoi(y[i])
		if n != m {
			return n < m
		}
	}
	return len(x) < len(y)
}

func notDigit(r rune) bool { return r < '0' || r > '9' }

// sortsAnew says whether text may sort differently in the new image: another C
// library, another version of it, or another ICU. musl compares bytes, always.
func sortsAnew(l *liveInfo, p *probeInfo) bool {
	return l.LibcKind != p.LibcKind || l.LibcKind == "glibc" && (l.Libc != p.Libc || l.Libc == "") || l.ICU != p.ICU
}

func (p *probeInfo) textFrom(l *liveInfo) string {
	return fmt.Sprintf("%s %s to %s %s", l.LibcKind, cmp.Or(l.Libc, "(unknown)"), p.LibcKind, cmp.Or(p.Libc, "(unknown)"))
}

// Methods.
const (
	MethodDump = "dump"
	MethodLink = "pg_upgrade"
)

const timescale = "timescaledb"

// noLink says why pg_upgrade can't do it; "" when it can. It needs the old
// version's programs next to the new ones, so both images have to fit together.
func noLink(l *liveInfo, p *probeInfo) string {
	switch {
	case l.LibcKind != p.LibcKind:
		return "one image is built on " + l.LibcKind + " and the other on " + p.LibcKind
	case l.LibcKind == "glibc" && (l.Libc == "" || p.Libc == "" || older(p.Libc, l.Libc)):
		return "the new image has an older C library than the old one"
	case !slices.ContainsFunc(l.DBs, func(d database) bool { return d.Name == "postgres" }):
		return "it needs a database named postgres"
	case sortsAnew(l, p) && len(l.of("textpart")) > 0:
		return "text sorts differently in the new image and " + strings.Join(l.of("textpart"), ", ") + " is partitioned by text, so its rows have to be sorted into the partitions again"
	}
	return ""
}

// pickMethod chooses, and says why.
func pickMethod(want string, l *liveInfo, p *probeInfo, used, dumpMax int64) (method, why string, block *Finding) {
	if p == nil { // before the new image was looked at: what it will most likely be
		if want != "" {
			return want, "You chose it.", nil
		}
		if used > dumpMax || l.Ext[timescale] != "" {
			return MethodLink, "For a database of this size a dump and a restore would take long. The check decides once it has seen both images.", nil
		}
		return MethodDump, "Everything is written again, so the new files are clean.", nil
	}
	no := noLink(l, p)
	ts := l.Ext[timescale] != ""
	switch {
	case ts && no != "":
		return MethodLink, "", &Finding{Code: "timescaledb_method", Level: Block, What: "TimescaleDB data can't be moved between these images", Why: "It needs pg_upgrade, and here that is not possible: " + no + ".",
			Fix: "Pick an image built like the running one, for example timescale/timescaledb:latest-pg" + strconv.Itoa(p.major()) + ".", Items: []string{timescale}}
	case ts && want == MethodDump:
		return MethodDump, "", &Finding{Code: "timescaledb_method", Level: Block, What: "TimescaleDB data can't go through a plain dump", Why: "Its hypertables need pg_upgrade.", Fix: "Leave the method to Kild, or choose pg_upgrade.", Items: []string{timescale}}
	case ts:
		return MethodLink, "TimescaleDB needs it.", nil
	case want == MethodLink && no != "":
		return MethodLink, "", &Finding{Code: "method_impossible", Level: Block, What: "pg_upgrade can't be used here", Why: "It needs both versions' programs in one container, and " + no + ".", Fix: "Choose dump and restore, or an image built like the running one.", Items: []string{}}
	case want != "":
		return want, "You chose it.", nil
	case used <= dumpMax:
		return MethodDump, "Everything is written again, so the new files are clean.", nil
	case no != "":
		return MethodDump, "pg_upgrade would be faster for " + backup.HumanBytes(used) + ", but " + no + ".", nil
	}
	return MethodLink, "The database is larger than " + backup.HumanBytes(dumpMax) + ", and this is much faster than a dump.", nil
}

// need is the most the new volume holds at once: the copy next to its dump, or
// the dump next to the new data; or the copy with new catalogs and, when text
// sorts differently, the new text indexes next to the old.
func need(method string, used, textIndexes int64) int64 {
	if method == MethodLink {
		return used + used/10 + textIndexes + 1<<30
	}
	return 2*used + 512<<20
}

type room struct {
	Used, Free, Limit   int64
	Enforced, Resizable bool
}

// judge says everything that is in the way. p is nil before the new image was looked at.
func judge(l *liveInfo, p *probeInfo, r room, from, to int, needBytes int64, imagesFor func(ext string) []string) []Finding {
	fs := []Finding{}
	add := func(level, code, what, why, fix string, items ...string) {
		fs = append(fs, Finding{Code: code, Level: level, What: what, Why: why, Fix: fix, Items: append([]string{}, items...)})
	}
	if from < minMajor {
		add(Block, "too_old", fmt.Sprintf("Postgres %d is too old for a guided upgrade", from), fmt.Sprintf("It starts at version %d.", minMajor),
			"Back it up (Backups, Back up now), switch the image with an empty volume, and restore the backup into it.")
	}
	if !l.IsSuper {
		add(Block, "not_superuser", "Kild's login is not a superuser", "Reading every role, password and setting needs one. Kild signs in as POSTGRES_USER.", "Set POSTGRES_USER and POSTGRES_PASSWORD to the user the database was created with, then deploy.")
	}
	if slices.Contains(l.of("recovery"), "true") {
		add(Block, "is_replica", "This server is a replica", "It takes its data from another server and can't be upgraded by itself.", "Upgrade the primary, then make the replica again from it.")
	}
	if x := l.of("prepared"); len(x) > 0 {
		add(Block, "prepared_transactions", "There are prepared transactions", "They are half way through a two-phase commit, and an upgrade can't carry them.", "Finish each with COMMIT PREPARED '<id>'; or ROLLBACK PREPARED '<id>';", x...)
	}
	var logical, physical []string
	for _, x := range l.lines {
		if x.at(0) == "slot" && x.at(2) == "logical" {
			logical = append(logical, x.at(1))
		} else if x.at(0) == "slot" && !strings.HasPrefix(x.at(1), "kild_pitr_") {
			physical = append(physical, x.at(1))
		}
	}
	if len(logical) > 0 {
		add(Block, "logical_slots", "Something reads this database's changes through logical replication slots", "The slots don't come along, so whoever reads them would miss changes without being told.",
			"Stop the reader once it is caught up, drop the slot (SELECT pg_drop_replication_slot('<name>');), and set the reader up again after the upgrade.", logical...)
	}
	if len(physical) > 0 {
		add(Warn, "replicas", "Replicas have to be made again", "A replica can't follow its primary to a new major version.", "After the upgrade, create each replica again from the new server.", physical...)
	}
	if x := l.of("tablespace"); len(x) > 0 {
		add(Block, "tablespaces", "There are tablespaces of your own", "Their files are outside the data directory, where a copy does not find them.", "Move what is in them back (ALTER TABLE ... SET TABLESPACE pg_default;) and drop them.", x...)
	}
	if l.WALLink {
		add(Block, "wal_elsewhere", "The write-ahead log is in another directory", "pg_wal is a link that leads out of the data directory, so a copy would not have it.", "Stop the database, move that directory's contents into pg_wal inside the data directory, and start it again.")
	}
	var closed, invalid, quoted []string
	for _, d := range l.DBs {
		switch {
		case d.Limit == -2:
			invalid = append(invalid, d.Name)
		case !d.Allow && d.Name != "template0":
			closed, quoted = append(closed, d.Name), append(quoted, "ALTER DATABASE "+d.Quoted+" ALLOW_CONNECTIONS true;")
		}
	}
	if len(invalid) > 0 {
		add(Block, "invalid_databases", "Some databases are broken", "Dropping them was interrupted, so what is left can't be read.", "Drop each again: DROP DATABASE <name>;", invalid...)
	}
	if len(closed) > 0 {
		add(Block, "closed_databases", "Some databases don't allow connections", "Postgres' own tools leave them out without a word, and their data would be lost.", "Allow connections, or drop them: "+strings.Join(quoted, " "), closed...)
	}
	if !slices.ContainsFunc(l.DBs, func(d database) bool { return d.Name == "template1" && d.Allow }) {
		add(Block, "no_template1", "The database template1 is missing", "Every tool that upgrades Postgres connects to it.", "Create it: CREATE DATABASE template1 TEMPLATE template0 IS_TEMPLATE true;")
	}
	if x := l.of("subscription"); len(x) > 0 {
		var on []string
		for _, y := range l.lines {
			if y.at(0) == "subscription" {
				on = append(on, y.at(2))
			}
		}
		add(Warn, "subscriptions", "Subscriptions come back switched off", "Otherwise the rehearsal would take changes that belong to the live database.", "After the upgrade, switch each on in its database: "+strings.Join(on, " "), x...)
	}
	if x := l.of("badindex"); len(x) > 0 {
		add(Warn, "invalid_indexes", "Some indexes are invalid", "Building them was interrupted, and no query uses them. A dump leaves them out.", "Rebuild them now if you want them: REINDEX INDEX CONCURRENTLY <name>;", x...)
	}
	limit := r.Limit
	if limit > 0 && r.Enforced && !r.Resizable && needBytes > limit {
		add(Block, "disk_full", "The volume is too small to upgrade in", fmt.Sprintf("While it works, the new volume holds up to %s, and this database's volume is limited to %s.", backup.HumanBytes(needBytes), backup.HumanBytes(limit)),
			"Give the volume more room (its Size setting) and deploy.")
	} else if r.Free > 0 && r.Free < needBytes {
		add(Block, "disk_full", "There is not enough free disk space", fmt.Sprintf("The database is %s. The upgrade works on a copy and needs up to %s next to it, and %s is free.", backup.HumanBytes(r.Used), backup.HumanBytes(needBytes), backup.HumanBytes(r.Free)),
			"Free space on the machine (kild backup list shows old backups; sudo kild agent images prune removes unused images), or make its disk larger. Then check again.")
	}
	if p == nil {
		return fs
	}

	var gone, stale []string
	var hint []string
	for _, x := range slices.Sorted(maps.Keys(l.Ext)) {
		has, ok := p.Ext[x]
		switch {
		case !ok:
			gone = append(gone, x)
			for _, img := range imagesFor(x) {
				hint = append(hint, x+" is in "+img)
			}
		case x == timescale && has != l.Ext[x]:
			add(Block, "timescaledb_version", "TimescaleDB has to be the same version on both sides", fmt.Sprintf("%s is installed and the new image brings %s.", l.Ext[x], has),
				"Update it first on the running version, with psql -X: ALTER EXTENSION timescaledb UPDATE; (its image must be new enough: timescale/timescaledb:"+has+"-pg"+strconv.Itoa(from)+").", x)
		case older(has, l.Ext[x]):
			stale = append(stale, fmt.Sprintf("%s %s (installed: %s)", x, has, l.Ext[x]))
		}
	}
	if len(gone) > 0 {
		fix := "Choose an image that has all of them"
		if len(hint) > 0 {
			fix += ": " + strings.Join(hint, "; ")
		}
		in := l.ExtIn[gone[0]]
		add(Block, "extensions_missing", "The new image lacks extensions this database uses", "Tables and functions that need them could not be created.",
			fix+". Or drop what you don't use, in "+strings.Join(in, ", ")+": DROP EXTENSION \""+gone[0]+"\";", gone...)
	}
	if len(stale) > 0 {
		add(Block, "extensions_older", "The new image has older extensions than this database", "What a newer version of an extension wrote, an older one may not read.", "Choose an image with the same or newer versions, for example a more recent tag of it.", stale...)
	}
	if len(p.NoLibs) > 0 {
		add(Block, "libraries_missing", "The new image lacks libraries the server loads at start", "They are in shared_preload_libraries, and Postgres does not start without them.", "Choose an image that has them. Or name only the ones that stay, each in its own quotes (ALTER SYSTEM SET shared_preload_libraries = 'a', 'b';), and restart.", p.NoLibs...)
	}
	var dropped, fixed, where []string
	inside := l.dataDir() + "/"
	for _, n := range slices.Sorted(maps.Keys(l.Conf)) {
		c := l.Conf[n]
		if p.takes(n, c.Value) || c.Source != "configuration file" && c.Source != "command line" {
			continue
		}
		if strings.HasPrefix(c.File, inside) {
			dropped = append(dropped, n)
		} else {
			fixed, where = append(fixed, n), append(where, cmp.Or(c.File, "the start command"))
		}
	}
	if len(dropped) > 0 {
		add(Warn, "settings_dropped", fmt.Sprintf("Postgres %d does not take some settings", to), "They are in this server's configuration and are left out in the new one. Everything else is carried over.", "Nothing to do, unless you want what replaced them: see the release notes.", dropped...)
	}
	if len(fixed) > 0 {
		slices.Sort(where)
		add(Block, "settings_removed", fmt.Sprintf("Postgres %d does not start with these settings", to), "They, or their values, don't exist any more, and they are set in "+strings.Join(slices.Compact(where), ", ")+", which the upgrade does not change.", "Remove them there, deploy, and check again.", fixed...)
	}
	var resets, names []string
	for _, x := range l.lines {
		if x.at(0) == "roleconf" && !p.takes(x.at(1), x.at(3)) {
			names, resets = append(names, x.at(1)), append(resets, x.at(2))
		}
	}
	if len(names) > 0 {
		add(Block, "role_settings_removed", fmt.Sprintf("Roles or databases have settings that Postgres %d does not know", to), "Creating them again would fail.", "Remove them: "+strings.Join(resets, " "), names...)
	}
	var types []string
	for _, t := range slices.Sorted(maps.Keys(l.Types)) {
		if !p.Types[t] {
			types = append(types, t+" ("+l.Types[t]+")")
		}
	}
	if len(types) > 0 {
		add(Block, "types_removed", fmt.Sprintf("Some columns have types that Postgres %d does not have", to), "They were removed from Postgres.", "Change each column to another type first: ALTER TABLE ... ALTER COLUMN ... TYPE ...;", types...)
	}
	if len(p.NoLocales) > 0 {
		add(Block, "locale_missing", "The new image can't sort text the way this database does", "A database keeps its locale for ever, and the new image does not have it.", "Choose an image that has it. In an image of your own on Debian: RUN localedef -i <language> -c -f UTF-8 <locale>", p.NoLocales...)
	}
	if sortsAnew(l, p) {
		add(Info, "text_sorts_differently", "Indexes on text are built again", "The new image sorts text with another library ("+p.textFrom(l)+"), and an index in the old order would miss rows. That is why this takes longer than the size alone suggests.",
			"", l.of("textpart")...)
	}
	return fs
}

func blocked(fs []Finding) *Finding {
	if i := slices.IndexFunc(fs, func(f Finding) bool { return f.Level == Block }); i >= 0 {
		return &fs[i]
	}
	return nil
}

// initArgs make the new cluster like the old one where that can't be changed later.
func initArgs(l *liveInfo, to int, method string) []string {
	t := l.DBs[0]
	for _, d := range l.DBs {
		if d.Name == "template0" {
			t = d
		}
	}
	args := []string{"--encoding=" + t.Encoding, "--lc-collate=" + t.Collate, "--lc-ctype=" + t.Ctype}
	switch t.Provider {
	case "i":
		args = append(args, "--locale-provider=icu", "--icu-locale="+t.Locale)
	case "b":
		args = append(args, "--locale-provider=builtin", "--builtin-locale="+t.Locale)
	}
	if n, _ := strconv.ParseInt(l.Conf["wal_segment_size"].Value, 10, 64); n >= 1<<20 && n != 16<<20 {
		args = append(args, "--wal-segsize="+strconv.FormatInt(n>>20, 10))
	}
	switch on := l.Conf["data_checksums"].Value == "on"; {
	case on:
		args = append(args, "--data-checksums")
	case method == MethodLink && to >= 18: // on by default since 18, and pg_upgrade wants both alike
		args = append(args, "--no-data-checksums")
	}
	return args
}

// localeSQL makes a database with d's locale and drops it again.
func localeSQL(d database) string {
	s := "CREATE DATABASE kild_locale TEMPLATE template0 ENCODING " + lit(d.Encoding) + " LC_COLLATE " + lit(d.Collate) + " LC_CTYPE " + lit(d.Ctype)
	switch d.Provider {
	case "i":
		s += " LOCALE_PROVIDER icu ICU_LOCALE " + lit(d.Locale)
	case "b":
		s += " LOCALE_PROVIDER builtin BUILTIN_LOCALE " + lit(d.Locale)
	}
	return s + ";\nDROP DATABASE kild_locale;\n"
}

func lit(s string) string {
	s = strings.ReplaceAll(s, "'", "''")
	if strings.Contains(s, `\`) {
		return ` E'` + strings.ReplaceAll(s, `\`, `\\`) + "'"
	}
	return "'" + s + "'"
}

// places never come along: they name the old server's own files.
var places = []string{"data_directory", "config_file", "hba_file", "ident_file", "external_pid_file"}

// carried writes the settings of one configuration file for the new server.
// The last line of a setting counts, as in Postgres.
func carried(rows []line, p *probeInfo, auto bool) (text string, dropped []string) {
	last := map[string]string{}
	for _, x := range rows { // file, name, value
		if (path.Base(x.at(1)) == "postgresql.auto.conf") == auto {
			last[x.at(2)] = x.at(3)
		}
	}
	var b strings.Builder
	for _, n := range slices.Sorted(maps.Keys(last)) {
		switch {
		case slices.Contains(places, n):
		case !p.takes(n, last[n]):
			dropped = append(dropped, n)
		default:
			b.WriteString(n + " = '" + strings.ReplaceAll(strings.ReplaceAll(last[n], `\`, `\\`), "'", "''") + "'\n")
		}
	}
	return b.String(), dropped
}

const confRows = `SELECT json_build_array('conf', sourcefile, name, setting) FROM pg_file_settings WHERE name IS NOT NULL ORDER BY seqno;`

// where says how the data directory lies on the volume (rel, "" for its root)
// and, when the new image would look elsewhere, that PGDATA has to be set.
func where(dataDir, mount, imageDefault, variable string) (oldRel, newRel string, setVar bool, err error) {
	rel := func(d string) (string, bool) {
		d, m := path.Clean(d), path.Clean(mount)
		if d == m {
			return "", true
		}
		return strings.CutPrefix(d, m+"/")
	}
	oldRel, ok := rel(dataDir)
	if !ok {
		return "", "", false, backup.NewProblem("data_elsewhere", "The data is not on the database's volume", "Postgres keeps it in "+dataDir+", and the volume is mounted at "+mount+".", "Mount the volume so that the data directory is on it, then try again.", nil)
	}
	if variable != "" {
		return oldRel, oldRel, false, nil
	}
	if d, ok := rel(imageDefault); ok && imageDefault != "" {
		return oldRel, d, false, nil
	}
	return oldRel, oldRel, true, nil
}
