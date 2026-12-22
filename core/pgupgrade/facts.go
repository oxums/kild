package pgupgrade

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The comparison: the same questions to the old server and to the new one, both
// private and both on the copy. An answer is a line [kind, name, value]; the
// upgrade is right when every line of one is in the other. What a new version
// words differently (the text of a view, a default expression) is not asked,
// only that it is there: a comparison people learn to ignore protects nobody.

// factOpts pin what the text of a value depends on.
const factOpts = "-c search_path=pg_catalog -c TimeZone=UTC -c DateStyle=ISO,MDY -c IntervalStyle=postgres -c extra_float_digits=1 -c bytea_output=hex -c lc_monetary=C -c lc_numeric=C -c xmloption=content -c quote_all_identifiers=off"

// aclOf lists the grants in an ACL column, one per role and privilege. Postgres
// 17 gave owners MAINTAIN: that is no change of the user's grants.
func aclOf(col, kind, owner string) string {
	return `(SELECT coalesce(string_agg(x, ',' ORDER BY x COLLATE "C"), '') FROM (SELECT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(a.grantee) END || ':' || a.privilege_type || CASE WHEN a.is_grantable THEN '*' ELSE '' END AS x ` +
		`FROM aclexplode(coalesce(` + col + `, acldefault('` + kind + `', ` + owner + `))) a WHERE a.privilege_type <> 'MAINTAIN') g)`
}

// notExt leaves out what belongs to an extension: its new version may bring other objects.
func notExt(class, oid string) string {
	return `NOT EXISTS (SELECT FROM pg_depend e WHERE e.classid = '` + class + `'::regclass AND e.objid = ` + oid + ` AND e.deptype = 'e')`
}

// notOwn is notExt that also leaves out what comes with a range type: since 14
// that makes a multirange type too, with functions and casts.
func notOwn(class, oid string) string {
	return strings.Replace(notExt(class, oid), "e.deptype = 'e'", "e.deptype IN ('e', 'i')", 1)
}

const userNS = `n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'`

func fact(kind, name, value, from string) string {
	return `SELECT json_build_array('` + kind + `', ` + name + `, ` + value + `) FROM ` + from + ";\n"
}

// clusterFacts are asked once.
var clusterFacts = fact("role", "rolname", `concat_ws(' ', rolsuper, rolinherit, rolcreaterole, rolcreatedb, rolcanlogin, rolreplication, rolbypassrls, rolconnlimit, coalesce(rolvaliduntil::text, '-'), coalesce(md5(rolpassword), '-'))`,
	"pg_authid WHERE rolname !~ '^pg_'") +
	fact("member", "pg_get_userbyid(roleid) || ' < ' || pg_get_userbyid(member)", "bool_or(admin_option)::text", "pg_auth_members WHERE member >= 16384 GROUP BY roleid, member") +
	fact("database", "datname", `concat_ws(' ', pg_get_userbyid(datdba), pg_encoding_to_char(encoding), datcollate, datctype, datistemplate, datallowconn, datconnlimit, `+aclOf("datacl", "d", "datdba")+`)`, "pg_database WHERE datname <> 'template0'") +
	fact("config", "coalesce(d.datname, '*') || '/' || CASE WHEN setrole = 0 THEN '*' ELSE pg_get_userbyid(setrole) END", `array_to_string(ARRAY(SELECT unnest(setconfig) ORDER BY 1), E'\n')`, "pg_db_role_setting s LEFT JOIN pg_database d ON d.oid = s.setdatabase") +
	fact("tablespace", "spcname", "''", "pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global')") +
	fact("subscription", "d.datname || '.' || subname", "''", "pg_subscription s JOIN pg_database d ON d.oid = s.subdbid") +
	fact("comment on database", "datname", "md5(shobj_description(oid, 'pg_database'))", "pg_database WHERE datname <> 'template0' AND shobj_description(oid, 'pg_database') IS NOT NULL") +
	fact("comment on role", "rolname", "md5(shobj_description(oid, 'pg_authid'))", "pg_authid WHERE rolname !~ '^pg_' AND shobj_description(oid, 'pg_authid') IS NOT NULL")

// databaseFacts are asked in every database.
var databaseFacts = fact("schema", "n.nspname", `pg_get_userbyid(n.nspowner) || ' ' || `+aclOf("n.nspacl", "n", "n.nspowner"), "pg_namespace n WHERE "+userNS+" AND "+notExt("pg_namespace", "n.oid")) +
	fact("extension", "extname", "extnamespace::regnamespace::text", "pg_extension") +
	// The sequence of an identity column follows its table into being unlogged since 15.
	fact("relation", "n.nspname || '.' || c.relname", `concat_ws(' ', c.relkind, CASE WHEN c.relkind <> 'S' THEN c.relpersistence END, pg_get_userbyid(c.relowner), c.relrowsecurity, c.relforcerowsecurity, c.relispartition, CASE WHEN c.relkind = 'm' THEN c.relispopulated END, (SELECT string_agg(o, ',' ORDER BY o COLLATE "C") FROM unnest(c.reloptions) o), `+
		`CASE WHEN c.relkind = 'S' THEN `+aclOf("c.relacl", "s", "c.relowner")+` ELSE `+aclOf("c.relacl", "r", "c.relowner")+` END)`,
		"pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f') AND "+userNS+" AND "+notExt("pg_class", "c.oid")) +
	fact("columns", "n.nspname || '.' || c.relname", `count(*) || ' ' || md5(string_agg(concat_ws(' ', a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull, a.atthasdef, a.attidentity, to_jsonb(a)->>'attgenerated', (SELECT collname FROM pg_collation l WHERE l.oid = a.attcollation), `+
		`(SELECT string_agg(CASE WHEN x.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(x.grantee) END || x.privilege_type || x.is_grantable, ',' ORDER BY x.grantee = 0, pg_get_userbyid(x.grantee) COLLATE "C", x.privilege_type COLLATE "C") FROM aclexplode(a.attacl) x)), E'\n' ORDER BY a.attname COLLATE "C"))`,
		"pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND a.attnum > 0 AND NOT a.attisdropped AND "+userNS+" AND "+notExt("pg_class", "c.oid")+" GROUP BY n.nspname, c.relname") +
	// NOT NULL became a constraint of its own in 18; the columns say it already.
	// Partitions have copies of their table's constraints and triggers, under names Postgres makes up.
	fact("constraint", "coalesce(n.nspname || '.' || c.relname, 'domain ' || k.contypid::regtype::text) || '.' || k.conname", "concat_ws(' ', k.contype, k.convalidated, k.condeferrable, k.condeferred, k.confupdtype, k.confdeltype)",
		"pg_constraint k JOIN pg_namespace s ON s.oid = k.connamespace LEFT JOIN pg_class c ON c.oid = k.conrelid LEFT JOIN pg_namespace n ON n.oid = c.relnamespace WHERE k.contype <> 'n' AND s.nspname !~ '^pg_' AND s.nspname <> 'information_schema' AND k.conparentid = 0 AND "+notExt("pg_class", "k.conrelid")+" AND "+notExt("pg_type", "k.contypid")) +
	// A dump leaves invalid indexes out: they answer no query.
	fact("index", "n.nspname || '.' || i.relname", "concat_ws(' ', c.relname, m.amname, x.indisunique, x.indisprimary, x.indisexclusion, x.indnatts, x.indpred IS NOT NULL, x.indexprs IS NOT NULL, x.indisclustered, x.indisreplident)",
		"pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class c ON c.oid = x.indrelid JOIN pg_namespace n ON n.oid = i.relnamespace JOIN pg_am m ON m.oid = i.relam WHERE x.indisvalid AND "+userNS+" AND "+notExt("pg_class", "c.oid")) +
	fact("function", "n.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')'", `concat_ws(' ', p.prokind, l.lanname, pg_get_userbyid(p.proowner), p.prosecdef, p.provolatile, p.proleakproof, p.proisstrict, p.proparallel, md5(p.prosrc), array_to_string(p.proconfig, ','), `+aclOf("p.proacl", "f", "p.proowner")+`)`,
		"pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace JOIN pg_language l ON l.oid = p.prolang WHERE "+userNS+" AND "+notOwn("pg_proc", "p.oid")) +
	fact("trigger", "n.nspname || '.' || c.relname || '.' || t.tgname", "concat_ws(' ', t.tgenabled, t.tgfoid::regproc)", "pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE NOT t.tgisinternal AND NOT c.relispartition AND "+userNS+" AND "+notExt("pg_class", "c.oid")) +
	fact("policy", "n.nspname || '.' || c.relname || '.' || p.polname", `concat_ws(' ', p.polcmd, p.polpermissive, (SELECT string_agg(CASE WHEN r = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(r) END, ',' ORDER BY r = 0, pg_get_userbyid(r) COLLATE "C") FROM unnest(p.polroles) r))`, "pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace") +
	fact("rule", "n.nspname || '.' || c.relname || '.' || r.rulename", "concat_ws(' ', r.ev_type, r.ev_enabled)", "pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class JOIN pg_namespace n ON n.oid = c.relnamespace WHERE r.rulename <> '_RETURN' AND "+userNS+" AND "+notExt("pg_class", "c.oid")) +
	fact("type", "n.nspname || '.' || t.typname", `concat_ws(' ', t.typtype, pg_get_userbyid(t.typowner), (SELECT string_agg(enumlabel, ',' ORDER BY enumsortorder) FROM pg_enum WHERE enumtypid = t.oid))`, "pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE t.typtype IN ('d', 'e', 'r') AND "+userNS+" AND "+notExt("pg_type", "t.oid")) +
	fact("event trigger", "evtname", "concat_ws(' ', evtevent, evtenabled, evtfoid::regproc)", "pg_event_trigger t WHERE "+notExt("pg_event_trigger", "t.oid")) +
	fact("publication", "pubname", "concat_ws(' ', puballtables, pubinsert, pubupdate, pubdelete, (SELECT count(*) FROM pg_publication_rel r WHERE r.prpubid = p.oid))", "pg_publication p") +
	// A dump writes options sorted.
	fact("foreign server", "srvname", `concat_ws(' ', pg_get_userbyid(srvowner), (SELECT count(*) FROM pg_user_mapping u WHERE u.umserver = s.oid), md5(array_to_string(ARRAY(SELECT unnest(srvoptions) ORDER BY 1), E'\n')))`, "pg_foreign_server s") +
	fact("default privileges", "coalesce(defaclnamespace::regnamespace::text, '') || ' ' || pg_get_userbyid(defaclrole) || ' ' || defaclobjtype::text", aclOf("defaclacl", "r", "defaclrole"), "pg_default_acl") +
	fact("system grant", "p.oid::regprocedure || ' ' || pg_get_userbyid(a.grantee)", "a.privilege_type", "pg_proc p, aclexplode(p.proacl) a WHERE p.oid < 16384 AND a.grantee >= 16384") +
	fact("system grant", "c.oid::regclass || ' ' || pg_get_userbyid(a.grantee)", `string_agg(a.privilege_type, ',' ORDER BY a.privilege_type COLLATE "C")`, "pg_class c, aclexplode(c.relacl) a WHERE c.oid < 16384 AND a.grantee >= 16384 AND a.privilege_type <> 'MAINTAIN' GROUP BY c.oid, a.grantee") +
	fact("statistics object", "stxnamespace::regnamespace || '.' || stxname", "''", "pg_statistic_ext") +
	fact("text search", "n.nspname || '.' || x.cfgname", "''", "pg_ts_config x JOIN pg_namespace n ON n.oid = x.cfgnamespace WHERE "+userNS+" AND "+notExt("pg_ts_config", "x.oid")) +
	fact("collation", "n.nspname || '.' || x.collname", "''", "pg_collation x JOIN pg_namespace n ON n.oid = x.collnamespace WHERE "+userNS+" AND "+notExt("pg_collation", "x.oid")) +
	fact("count", "'operators'", "count(*)::text", "pg_operator x WHERE oid >= 16384 AND "+notExt("pg_operator", "x.oid")) +
	fact("count", "'casts'", "count(*)::text", "pg_cast x WHERE oid >= 16384 AND "+notOwn("pg_cast", "x.oid")) +
	fact("count", "'comments'", "count(*)::text", "pg_description x WHERE objoid >= 16384 AND classoid <> 'pg_extension'::regclass AND NOT EXISTS (SELECT FROM pg_depend e WHERE e.classid = x.classoid AND e.objid = x.objoid AND e.deptype = 'e')") +
	// Holes in a large object come back as zeros, which read the same.
	fact("large objects", "'all'", `(SELECT count(*) FROM pg_largeobject_metadata) || ' ' || coalesce(sum(('x' || left(md5(loid || ':' || pageno || ':' || encode(btrim(data, '\x00'::bytea), 'hex')), 16))::bit(64)::bigint::numeric), 0)`, `pg_largeobject WHERE btrim(data, '\x00'::bytea) <> ''::bytea`) +
	fact("large object grants", "'all'", `coalesce(md5(string_agg(m.oid || ' ' || pg_get_userbyid(m.lomowner) || ' ' || `+aclOf("m.lomacl", "L", "m.lomowner")+`, ',' ORDER BY m.oid)), '')`, "pg_largeobject_metadata m") +
	`SELECT format('SELECT json_build_array(''sequence'', %L, last_value || '' '' || is_called) FROM %I.%I', n.nspname || '.' || c.relname, n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'S' AND ` + userNS + ` AND ` + notExt("pg_class", "c.oid") + " \\gexec\n" +
	// pg_cron says of its table that a dump need not have it. The jobs are the user's.
	`SELECT 'SELECT json_build_array(''cron jobs'', ''all'', count(*) || '' '' || coalesce(md5(string_agg(concat_ws('' '', schedule, command, database, username), E''\n'' ORDER BY jobid)), '''')) FROM cron.job' WHERE to_regclass('cron.job') IS NOT NULL \gexec` + "\n"

// rowFacts counts every table and, up to %d bytes, adds up a hash of each row:
// the order does not matter. A partitioned table is asked as a whole, because
// rows may move between partitions when text sorts differently, except when a
// partition is a foreign table, whose server nobody should ask.
const rowFacts = `SELECT format('SELECT json_build_array(''rows'', %%L, count(*)::text, %%s) FROM %%s%%I.%%I kild_row', n.nspname || '.' || c.relname,
 CASE WHEN size <= %d THEN 'coalesce(sum((''x'' || left(md5(kild_row::text), 16))::bit(64)::bigint::numeric), 0)::text' ELSE 'null' END, CASE WHEN c.relkind = 'r' THEN 'ONLY ' ELSE '' END, n.nspname, c.relname)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL (SELECT CASE WHEN c.relkind = 'p' THEN (SELECT coalesce(sum(pg_table_size(relid)), 0) FROM pg_partition_tree(c.oid)) ELSE pg_table_size(c.oid) END AS size, pg_partition_root(c.oid) AS root) z
WHERE ` + userNS + ` AND (c.relkind = 'p' AND NOT c.relispartition AND NOT EXISTS (SELECT FROM pg_partition_tree(c.oid) t JOIN pg_class f ON f.oid = t.relid WHERE f.relkind = 'f')
 OR c.relkind = 'r' AND (NOT c.relispartition OR EXISTS (SELECT FROM pg_partition_tree(z.root) t JOIN pg_class f ON f.oid = t.relid WHERE f.relkind = 'f')))
AND NOT EXISTS (SELECT FROM pg_depend e WHERE e.classid = 'pg_class'::regclass AND e.objid = c.oid AND e.deptype = 'e') ORDER BY size DESC \gexec
`

// loadLibraries loads every library an extension's functions are in. The old
// server is asked too: what did not load there is no fault of the upgrade.
const loadLibraries = `SELECT DISTINCT format('LOAD %L', probin) FROM pg_proc WHERE prolang = 13 AND probin IS NOT NULL AND probin !~ 'timescaledb' AND oid >= 16384 \gexec
`

// extensionChecks ask known extensions something only a working one answers. New server only.
const extensionChecks = `SELECT format('SELECT json_build_array(''works'', %L, ''yes'') FROM (SELECT ' || q || ') x WHERE x::text IS NOT NULL', e.extname, e.extnamespace::regnamespace) FROM pg_extension e JOIN (VALUES
('vector', '%2$s.l2_distance(''[1,2]''::%2$s.vector, ''[2,3]''::%2$s.vector)'), ('postgis', '%2$s.postgis_lib_version()'), ('pg_trgm', '%2$s.similarity(''a'', ''b'')'), ('hstore', '''a=>1''::%2$s.hstore'),
('uuid-ossp', '%2$s.uuid_generate_v4()'), ('pgcrypto', '%2$s.gen_random_bytes(4)'), ('citext', '''a''::%2$s.citext'), ('timescaledb', 'count(*) FROM timescaledb_information.hypertables'), ('pg_cron', 'count(*) FROM cron.job')
) k(n, q) ON k.n = e.extname \gexec
`

// changesSQL is how many rows were changed since the statistics began. It
// survives a clean stop. A crash loses it and moves the second time, and then
// nobody can tell.
const changesSQL = `SELECT json_build_array('changes', current_database(), coalesce(sum(n_tup_ins + n_tup_upd + n_tup_del), 0)::text, concat_ws('/', (SELECT stats_reset FROM pg_stat_database WHERE datname = current_database()), (SELECT stats_reset FROM pg_stat_bgwriter))) FROM pg_stat_user_tables;`

// line is one answer.
type line []string

func (l line) at(i int) string {
	if i < len(l) {
		return l[i]
	}
	return ""
}

// readLines parses psql's output: a JSON array of strings a line. null is "".
func readLines(out []byte) ([]line, error) {
	var ls []line
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		b := bytes.TrimSpace(sc.Bytes())
		if len(b) == 0 || b[0] != '[' {
			continue // the answers of LOAD and the like
		}
		var raw []any
		if err := json.Unmarshal(b, &raw); err != nil {
			return nil, fmt.Errorf("the server's answer can't be read: %w", err)
		}
		l := make(line, len(raw))
		for i, v := range raw {
			switch v := v.(type) {
			case string:
				l[i] = v
			case nil:
			default:
				l[i] = fmt.Sprint(v)
			}
		}
		ls = append(ls, l)
	}
	return ls, sc.Err()
}

// facts are answers by "database<TAB>kind<TAB>name".
type facts map[string]line

func (f facts) add(db string, ls []line) {
	for _, l := range ls {
		f[db+"\t"+l.at(0)+"\t"+l.at(1)] = l
	}
}

// Compared is what a comparison looked at, and what differs.
type Compared struct {
	Databases  int   `json:"databases"`
	Tables     int   `json:"tables"`
	Rows       int64 `json:"rows"`
	Sequences  int   `json:"sequences"`
	Extensions int   `json:"extensions"`
	Hashed     int   `json:"hashed" doc:"Tables whose contents were compared, row by row. Of the others the rows were counted (pgupgrade.compare.max_bytes)."`
	// Differences is empty when everything is the same.
	Differences []string `json:"differences" nullable:"false" doc:"What is not the same, at most 50. Empty: everything is."`
}

const maxDifferences = 50

// kindNames say what is compared where the kind alone does not.
var kindNames = map[string]string{"rows": "the rows of", "columns": "the columns of", "config": "the settings of", "member": "membership", "count": "the number of", "relation": "table, view or sequence", "sequence": "the position of sequence"}

// compare lists every fact that is missing, new or different.
func compare(before, after facts) *Compared {
	c := &Compared{Differences: []string{}}
	more := 0
	say := func(key, what string) {
		if len(c.Differences) == maxDifferences {
			more++
			return
		}
		db, rest, _ := strings.Cut(key, "\t")
		kind, name, _ := strings.Cut(rest, "\t")
		s := cmp.Or(kindNames[kind], kind) + " " + name
		if db != "" {
			s += " in " + db
		}
		c.Differences = append(c.Differences, s+": "+what)
	}
	for _, k := range slices.Sorted(maps.Keys(before)) {
		a := before[k]
		b, ok := after[k]
		switch a.at(0) {
		case "database":
			c.Databases++
		case "sequence":
			c.Sequences++
		case "extension":
			c.Extensions++
		case "rows":
			c.Tables++
			n, _ := strconv.ParseInt(a.at(2), 10, 64)
			c.Rows += n
			if a.at(3) != "" && b.at(3) != "" {
				c.Hashed++
			}
		}
		switch {
		case !ok:
			say(k, "missing after the upgrade")
		case a.at(0) == "rows" && a.at(2) != b.at(2):
			say(k, a.at(2)+" before, "+b.at(2)+" after")
		case a.at(0) == "rows" && a.at(3) != "" && b.at(3) != "" && a.at(3) != b.at(3):
			say(k, "the same number, but not the same contents")
		case a.at(0) == "rows":
		case a.at(2) != b.at(2) && a.at(0) == "role": // the value holds a password's hash
			say(k, "its attributes or its password are different")
		case a.at(2) != b.at(2):
			say(k, fmt.Sprintf("%q before, %q after", short(a.at(2)), short(b.at(2))))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[k]; !ok {
			say(k, "was not there before the upgrade")
		}
	}
	if more > 0 {
		c.Differences[maxDifferences-1] = fmt.Sprintf("and %d more", more+1)
	}
	return c
}

func short(s string) string {
	if len(s) > 120 {
		return s[:117] + "..."
	}
	return s
}
