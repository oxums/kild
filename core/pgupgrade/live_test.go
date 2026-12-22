package pgupgrade

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/container/docker"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// The proof on real images (D364), in CI: `just test-pgupgrade`. The real
// scripts in real containers of c/docker. What stays simulated is the lease of
// a volume and the deploy engine, which have tests of their own.
//
// A pair is from=to. Each is rehearsed with both methods where they are
// possible, while a client writes, then upgraded for real with a crash in the
// middle, checked by questions of this file (not of facts.go), and taken back.
const (
	livePairs = "KILD_TEST_PGUPGRADE" // "postgres:13=postgres:19 postgres:16-alpine=postgres:19"
	liveName  = "kild-pgup-live-"
)

func TestLiveUpgrade(t *testing.T) {
	pairs := strings.Fields(os.Getenv(livePairs))
	if len(pairs) == 0 {
		t.Skip("set " + livePairs + ` (for example "postgres:13=postgres:19") to run against real images in Docker`)
	}
	for i, p := range pairs {
		from, to, _ := strings.Cut(p, "=")
		t.Run(p, func(t *testing.T) { testLivePair(t, i, from, to) })
	}
}

func dockerCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// liveVolumes are the fake's leases over the named volumes c/docker makes.
type liveVolumes struct{ volumeSide }

func (v liveVolumes) Delete(ctx context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	res, err := v.volumeSide.Delete(ctx, req)
	if err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "-q", "--filter", "label=kild.volume-id="+req.Msg.VolumeId).Output()
	if name := strings.TrimSpace(string(out)); err == nil && strings.HasPrefix(name, liveName) {
		out, err = exec.CommandContext(ctx, "docker", "volume", "rm", name).CombinedOutput()
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("%w: %s", err, out))
	}
	return res, nil
}

// liveServer runs deployments as containers of c/docker.
type liveServer struct{ fakeServer }

func (h liveServer) Stop(ctx context.Context, _, _ string) error { // the containers are Live.StopRest's
	for _, d := range h.list(ctx) {
		if d.State == domain.DeployActive {
			return h.move(ctx, d, domain.DeployPaused)
		}
	}
	return nil
}

func (h liveServer) Start(ctx context.Context, _, _, depID string) error {
	r := h.r
	for _, d := range h.list(ctx) {
		if depID == "" && d.State == domain.DeployPaused {
			depID = d.ID
		}
	}
	d, err := r.st.GetDeployment(ctx, depID)
	if err != nil {
		return err
	}
	if d.State == domain.DeployActive {
		return nil
	}
	for _, o := range h.list(ctx) {
		if o.ID != d.ID && o.State == domain.DeployPaused {
			must(r.t, h.move(ctx, o, domain.DeployDraining))
			must(r.t, h.move(ctx, o, domain.DeployRemoved))
		}
	}
	if d.State == domain.DeployQueued {
		must(r.t, h.move(ctx, d, domain.DeployBuilding))
		must(r.t, h.move(ctx, d, domain.DeployDeploying))
	}
	l, err := r.bk.LiveOf(ctx, r.env.ID, r.db, d.ID)
	must(r.t, err)
	snap, id := deploy.ReadSnapshot(d), "w-"+strings.ToLower(d.ID)
	r.f.mu.Lock()
	n, err := r.f.attach(l.VolumeKey, id, false)
	r.f.mu.Unlock()
	if err != nil {
		return err
	}
	if _, err := r.comps.c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{
		WorkloadId: id, Image: &containerv1.Image{Ref: snap.Image}, Env: snap.Env,
		Mounts: []*containerv1.Mount{{VolumeId: l.VolumeKey, Path: snap.Volumes[0].MountPath, Name: "data", LeaseGeneration: n}},
		Labels: map[string]string{deploy.LabelDeployment: d.ID, deploy.LabelResource: r.db},
		Stop:   &containerv1.StopPolicy{Signal: "SIGINT", GracePeriodMs: 60_000},
	}})); err != nil {
		return err
	}
	for end := time.Now().Add(3 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		if _, err = r.psql(d.ID, "postgres", "SELECT 1", ""); err == nil {
			return h.move(ctx, d, domain.DeployActive)
		}
		if time.Now().After(end) {
			must(r.t, h.move(ctx, d, domain.DeployFailed))
			return fmt.Errorf("%w: %w", ErrNotStarted, err)
		}
	}
}

// psql asks the container of a deployment as a client from outside does: over
// its address, where the image wants a password. as "" is the superuser.
func (r *rig) psql(dep, db, sql, as string) (string, error) {
	l, err := r.bk.LiveOf(r.ctx, r.env.ID, r.db, dep)
	if err != nil {
		return "", err
	}
	w, err := l.Workload(r.ctx)
	if err != nil {
		return "", err
	}
	env := map[string]string{"PGDATABASE": db, "PGUSER": "postgres", "PGPASSWORD": secret, "PGOPTIONS": "-c search_path=public -c standard_conforming_strings=on"}
	if as != "" {
		env["PGUSER"], env["PGPASSWORD"] = as, "their-"+secret
	}
	var out bytes.Buffer
	code, stderr, err := w.Exec(r.ctx, `exec psql -X -qAt -w -v ON_ERROR_STOP=1 -h "$(hostname -i | cut -d' ' -f1)" -f -`, env, strings.NewReader(sql), &out, nil)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit code %d: %s", code, stderr)
	}
	return strings.TrimSpace(out.String()), err
}

func (r *rig) serves() string {
	r.t.Helper()
	for _, d := range (fakeServer{r}).list(r.ctx) {
		if d.State == domain.DeployActive {
			return d.ID
		}
	}
	r.t.Fatal("nothing runs")
	return ""
}

func (r *rig) ask(db, sql string) string {
	r.t.Helper()
	out, err := r.psql(r.serves(), db, sql, "")
	if err != nil {
		r.t.Fatalf("%s\n%v", sql, err)
	}
	return out
}

func testLivePair(t *testing.T, i int, from, to string) {
	clean := func() {
		if ids := strings.Fields(dockerCLI(t, "ps", "-aq", "--filter", "name="+liveName)); len(ids) > 0 {
			dockerCLI(t, append([]string{"rm", "-fv"}, ids...)...)
		}
		if vs := strings.Fields(dockerCLI(t, "volume", "ls", "-q", "--filter", "name="+liveName)); len(vs) > 0 {
			dockerCLI(t, append([]string{"volume", "rm", "-f"}, vs...)...)
		}
	}
	clean()
	t.Cleanup(clean)
	for _, img := range []string{from, to, "docker.io/library/busybox:1.37"} { // the last is c/docker's portForwardImage
		dockerCLI(t, "pull", "-q", img)
	}
	major := tagMajor(from)
	mount, dir := mountPath, ""
	if major >= 18 { // as the images say it: below their new volume
		mount = "/var/lib/postgresql"
	} else if i%2 == 0 { // as Kild's own template has it
		dir = dataDir
	}

	p, err := docker.New(&sdk.Env{InstanceID: "pgup-live", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	must(t, err)
	var schema struct {
		Properties map[string]struct {
			Default json.RawMessage `json:"default"`
		} `json:"properties"`
	}
	must(t, json.Unmarshal(p.Info.InstanceSchema, &schema))
	conf := map[string]json.RawMessage{"namePrefix": json.RawMessage(strconv.Quote(liveName))}
	for k, v := range schema.Properties {
		if v.Default != nil && conf[k] == nil {
			conf[k] = v.Default
		}
	}
	raw, err := json.Marshal(conf)
	must(t, err)
	must(t, p.Configure(context.Background(), raw))
	t.Cleanup(p.Close)
	f := &fakeMachine{t: t, vols: map[string]*fakeVolume{}, wls: map[string]*fakeWL{}, free: 1 << 40}
	r := openRig(t, f, func(mux *http.ServeMux) {
		p.Mount(mux)
		mux.Handle(volumev1connect.NewVolumeServiceHandler(liveVolumes{volumeSide{fakeMachine: f}}))
	})
	r.host = liveServer{fakeServer{r}}
	r.project(from, mount, dir)
	f.vols[r.key(r.vol)] = &fakeVolume{id: r.key(r.vol)}
	must(t, r.host.Start(r.ctx, r.env.ID, r.db, r.dep))

	r.seed(major)
	asked := append(slices.Clone(questions), r.extensions(from)...)
	want := r.answers(asked)
	if t.Failed() {
		t.FailNow()
	}

	// A client that writes all the time and remembers what it was told is written.
	ctx, cancel := context.WithCancel(r.ctx)
	var mu sync.Mutex
	acked, done := []int{}, make(chan struct{})
	told := func() []int { mu.Lock(); defer mu.Unlock(); return slices.Clone(acked) }
	quit := func() []int { cancel(); <-done; return told() }
	t.Cleanup(func() { quit() })
	go func() {
		defer close(done)
		for n := 1; ctx.Err() == nil; n++ {
			for _, d := range (fakeServer{r}).list(r.ctx) {
				if d.State != domain.DeployActive && d.State != domain.DeployPaused {
					continue
				}
				if _, err := r.psql(d.ID, "app", fmt.Sprintf("INSERT INTO written VALUES (%d)", n), ""); err == nil {
					mu.Lock()
					acked = append(acked, n)
					mu.Unlock()
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	var could []string
	for _, m := range []string{MethodDump, MethodLink} {
		x, err := r.act(ActRehearse, image(to), method(m))
		must(t, err)
		x = r.finish(x.ID)
		w := workOf(x)
		switch {
		case x.State == store.RestoreDone:
			could = append(could, m)
			t.Logf("%s: %s, %+v", m, time.Duration(w.EstimateMs)*time.Millisecond, *w.Compared)
		case m == MethodLink && x.Error.Code == "method_impossible", m == MethodDump && x.Error.Code == "timescaledb_method":
			t.Logf("%s: %s", m, x.Error.Why)
		default:
			t.Fatalf("%s: %+v\n%s", m, x.Error, r.log(x.ID))
		}
	}
	if len(could) == 0 {
		t.Fatal("no method works")
	}
	r.f.mu.Lock()
	vols := len(r.f.vols)
	r.f.mu.Unlock()
	if r.switches != 0 || vols != 1 {
		t.Fatalf("a rehearsal switched, or left its copy: %d switches, %d volumes", r.switches, vols)
	}

	// The method that was rehearsed last runs. Kild dies once on the way.
	early := told()
	x := r.started()
	points := []string{"intent", "stopped", "copied", "compared", "switched", "released", "started"}
	died := points[i%len(points)]
	r.m.crash = func(at string) error {
		if at == died {
			return errCrash
		}
		return nil
	}
	if x = r.finish(x.ID); x.State != store.RestoreSwapped {
		t.Fatalf("%+v\n%s", x.Error, r.log(x.ID))
	}
	w := workOf(x)
	t.Logf("%s, after a crash at %s: writes stopped for %s", w.Method, died, w.StartedAt.Sub(*w.StoppedAt).Round(time.Millisecond))
	n := len(strings.Fields(r.ask("app", "SELECT n FROM written")))
	for end := time.Now().Add(time.Minute); len(strings.Fields(r.ask("app", "SELECT n FROM written"))) <= n; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nobody can write into the new version")
		}
	}
	all := quit()
	r.holds(all)
	if v := r.ask("app", "SHOW server_version_num"); v[:len(v)-4] != strconv.Itoa(w.To) || w.To <= w.From {
		t.Fatalf("it runs %s", v)
	}
	r.same(asked, want)
	r.healthy(w.To)
	s := r.state()
	if s.Phase != "upgraded" || s.Writes == nil || !s.Writes.Known || s.Writes.Rows == 0 {
		t.Fatalf("%+v, written since: %+v", s, s.Writes)
	}

	// And back: exactly what was there when writes stopped.
	x, err = r.act(ActRevert, sure)
	must(t, err)
	if x = r.finish(x.ID); x.State != store.RestoreSwapped {
		t.Fatalf("%+v\n%s", x.Error, r.log(x.ID))
	}
	r.same(asked, want)
	r.holds(early)
	r.noSecret()
}

func (r *rig) holds(acked []int) {
	r.t.Helper()
	had := map[string]bool{}
	for _, x := range strings.Fields(r.ask("app", "SELECT n FROM written")) {
		had[x] = true
	}
	for _, n := range acked {
		if !had[strconv.Itoa(n)] {
			r.t.Fatalf("row %d was acknowledged and is lost (%d were, %d are there)", n, len(acked), len(had))
		}
	}
	r.t.Logf("%d acknowledged rows, all there", len(acked))
}

//go:embed testdata/roles.sql
var rolesSQL string

//go:embed testdata/app.sql
var appSQL string

func (r *rig) seed(major int) {
	r.t.Helper()
	pw := "'their-" + secret + "'"
	r.ask("postgres", strings.ReplaceAll(rolesSQL, "PW", pw))
	r.ask("app", strings.ReplaceAll(appSQL, "PW", pw))
	r.ask("we ird'DB", `CREATE TABLE "T a'b" ("c ol" text PRIMARY KEY); INSERT INTO "T a'b" SELECT 'x' || g FROM generate_series(1, 100) g; COMMENT ON TABLE "T a'b" IS 'it''s';`)
	for from, sql := range map[int]string{
		14: `CREATE TABLE packed (x text COMPRESSION pglz); INSERT INTO packed SELECT repeat('x', 9000); CREATE STATISTICS worded ON (lower(name)), (id % 10) FROM "Sales".customers;`,
		15: `CREATE TABLE nulls (a int, UNIQUE NULLS NOT DISTINCT (a)); INSERT INTO nulls VALUES (NULL);`,
		18: `CREATE TABLE lately (a int, twice int GENERATED ALWAYS AS (a * 2) VIRTUAL, PRIMARY KEY (a)); INSERT INTO lately VALUES (21);`,
	} {
		if major >= from {
			r.ask("app", sql)
		}
	}
}

// question is one thing that has to be the same afterwards.
type question struct{ db, sql, as string }

// These are not the questions of facts.go: what that forgets has to show here.
var questions = []question{
	{"app", `SELECT count(*), md5(string_agg(c::text, E'\n' ORDER BY id)) FROM "Sales".customers c`, ""},
	{"app", `SELECT count(*), sum(n), md5(string_agg(kind, ',' ORDER BY n)) FROM events; SELECT count(*) FROM events_1; SELECT count(*), md5(string_agg(k, ',' ORDER BY k COLLATE "C")) FROM hashed; SELECT count(*) FROM hashed WHERE k = 'h77'`, ""},
	{"app", `SELECT count(*) FROM parent; SELECT count(*) FROM ONLY parent; SELECT x FROM child; SELECT count(*), sum(parent) FROM orders; SELECT x FROM scratch; SELECT id, x FROM scratch_ids ORDER BY 1; SELECT count(*), md5(string_agg(j::text, ',' ORDER BY j::text COLLATE "C")) FROM tags`, ""},
	{"app", `SELECT sequencename, start_value, min_value, max_value, increment_by, cycle, cache_size, last_value FROM pg_sequences WHERE schemaname IN ('public', 'Sales') ORDER BY 1`, ""},
	{"app", `SELECT last_value, is_called FROM used; SELECT last_value, is_called FROM untouched; SELECT last_value, is_called FROM orders_id_seq`, ""},
	{"app", `SELECT md5(string_agg(concat_ws(' ', table_schema, table_name, column_name, data_type, is_nullable, collation_name, is_identity, identity_generation, identity_start, is_generated), E'\n' ORDER BY table_schema COLLATE "C", table_name COLLATE "C", column_name COLLATE "C")) FROM information_schema.columns WHERE table_schema IN ('public', 'Sales')`, ""},
	{"app", `SELECT string_agg(concat_ws(' ', grantee, table_name, privilege_type, is_grantable), ',' ORDER BY grantee COLLATE "C", table_name COLLATE "C", privilege_type COLLATE "C") FROM information_schema.role_table_grants WHERE table_schema IN ('public', 'Sales') AND table_name IN ('orders', 'customers')`, ""},
	{"app", `SELECT string_agg(concat_ws(' ', grantee, column_name, privilege_type), ',' ORDER BY column_name COLLATE "C") FROM information_schema.column_privileges WHERE grantee = 'old_way'; SELECT has_function_privilege('bob', 'pg_ls_waldir()', 'EXECUTE'), has_function_privilege('old_way', 'double(int)', 'EXECUTE'), has_schema_privilege('readers', 'Sales', 'USAGE')`, ""},
	{"app", `SELECT tablename, tableowner, rowsecurity FROM pg_tables WHERE schemaname IN ('public', 'Sales') ORDER BY 1; SELECT policyname, roles, cmd, qual FROM pg_policies; SELECT tgname, tgenabled FROM pg_trigger WHERE NOT tgisinternal ORDER BY 1; SELECT evtname, evtenabled FROM pg_event_trigger WHERE evtname = 'watch'`, ""},
	{"app", `SELECT oid, lomowner::regrole, length(lo_get(oid)), md5(lo_get(oid)), obj_description(oid, 'pg_largeobject') FROM pg_largeobject_metadata ORDER BY oid; SELECT has_largeobject_privilege FROM (SELECT lomacl::text LIKE '%bob=r%' AS has_largeobject_privilege FROM pg_largeobject_metadata WHERE oid = 77001) x`, ""},
	{"app", `SELECT double(21), total(n), 1 === 1, 'happy'::mood::int, (SELECT count(*) FROM "Sales".customers WHERE m = 'ok') FROM events; SELECT to_tsvector('mine', 'running dogs'); SELECT kept.hstore('a', '1'); SELECT upper(s), (q).b FROM "Sales".customers WHERE id = 1001`, ""},
	{"app", `SELECT count(*), md5(string_agg(x::text, ',' ORDER BY id)) FROM cheap x; SELECT md5(string_agg(x::text, ',' ORDER BY n, kind COLLATE "C")) FROM summary x`, ""},
	{"app", `SELECT string_agg(concat_ws(' ', conname, contype, condeferrable, condeferred, confdeltype), ',' ORDER BY conname COLLATE "C", contype) FROM pg_constraint WHERE contype IN ('c', 'f', 'p', 'u') AND connamespace::regnamespace::text IN ('public', '"Sales"')`, ""},
	{"app", `SELECT string_agg(indexname || ' ' || indexdef, E'\n' ORDER BY indexname COLLATE "C") FROM pg_indexes WHERE schemaname IN ('public', 'Sales'); SELECT count(*) FROM pg_index WHERE indisclustered`, ""},
	{"app", `SELECT srvname, ARRAY(SELECT unnest(srvoptions) ORDER BY 1) FROM pg_foreign_server; SELECT md5(ARRAY(SELECT unnest(umoptions) ORDER BY 1)::text) FROM pg_user_mappings; SELECT pubname FROM pg_publication; SELECT stxname, array_length(stxkeys::int2[], 1) FROM pg_statistic_ext ORDER BY 1`, ""},
	{"app", `SELECT obj_description('orders'::regclass), col_description('orders'::regclass, 1), reloptions FROM pg_class WHERE oid = 'orders'::regclass; SELECT attstattarget FROM pg_attribute WHERE attrelid = '"Sales".customers'::regclass AND attname = 'name'; SELECT count(*) FROM pg_default_acl`, ""},
	{"app", `SELECT extname, extnamespace::regnamespace FROM pg_extension ORDER BY 1; SHOW timezone; SHOW work_mem; SHOW log_line_prefix`, ""},
	{"we ird'DB", `SELECT count(*), md5(string_agg("c ol", ',' ORDER BY "c ol")) FROM "T a'b"; SELECT obj_description('"T a''b"'::regclass)`, ""},
	{"postgres", `SELECT rolname, rolsuper, rolcanlogin, rolcreatedb, rolconnlimit, rolvaliduntil, md5(rolpassword), shobj_description(oid, 'pg_authid') FROM pg_authid WHERE rolname !~ '^pg_' ORDER BY 1`, ""},
	{"postgres", `SELECT datname, datdba::regrole, pg_encoding_to_char(encoding), datcollate, datctype, datconnlimit, datistemplate, shobj_description(oid, 'pg_database') FROM pg_database WHERE datname <> 'template0' ORDER BY 1; SELECT has_database_privilege('bob', 'app', 'CONNECT'), datacl::text LIKE '%,=c%' OR datacl::text LIKE '{=c%' FROM pg_database WHERE datname = 'app'`, ""},
	{"postgres", `SELECT coalesce(datname, '*'), coalesce(rolname, '*'), setconfig FROM pg_db_role_setting s LEFT JOIN pg_database d ON d.oid = setdatabase LEFT JOIN pg_roles r ON r.oid = setrole ORDER BY 1, 2; SELECT roleid::regrole::text COLLATE "C", member::regrole::text COLLATE "C", admin_option FROM pg_auth_members WHERE member >= 16384 ORDER BY 1, 2`, ""},
	{"app", `SELECT current_user, current_setting('statement_timeout'), count(*) FROM orders`, "ow\"n er"},
	{"app", `SELECT current_user, current_setting('work_mem'), current_setting('transaction_read_only'), count(*) FROM orders`, "bob"},
}

// extensions uses what the image brings, and returns what to ask about it.
func (r *rig) extensions(image string) (q []question) {
	r.t.Helper()
	switch {
	case strings.Contains(image, "pgvector"):
		r.ask("app", `CREATE EXTENSION vector; CREATE TABLE docs (id int PRIMARY KEY, e vector(3)); INSERT INTO docs SELECT g, ARRAY[g, g % 7, 1]::vector FROM generate_series(1, 2000) g; CREATE INDEX ON docs USING hnsw (e vector_l2_ops);`)
		q = append(q, question{"app", `SELECT count(*), md5(string_agg(e::text, ',' ORDER BY id)) FROM docs; SET enable_seqscan = off; SELECT id FROM docs ORDER BY e <-> '[500,3,1]' LIMIT 1`, ""})
	case strings.Contains(image, "timescale"):
		r.ask("app", `CREATE EXTENSION IF NOT EXISTS timescaledb;`)
		r.ask("app", `CREATE TABLE metrics (at timestamptz NOT NULL, device text, v float8); SELECT create_hypertable('metrics', 'at'); INSERT INTO metrics SELECT '2024-01-01'::timestamptz + g * interval '1 hour', 'd' || g % 5, g FROM generate_series(1, 3000) g;
ALTER TABLE metrics SET (timescaledb.compress, timescaledb.compress_segmentby = 'device'); SELECT count(compress_chunk(c)) FROM show_chunks('metrics', older_than => '2024-02-01'::timestamptz) c;`)
		q = append(q, question{"app", `SELECT count(*), sum(v), md5(string_agg(device || v, ',' ORDER BY at)) FROM metrics; SELECT num_chunks FROM timescaledb_information.hypertables WHERE hypertable_name = 'metrics'`, ""})
	case strings.Contains(image, "postgis"):
		for _, db := range []string{"postgres", "template_postgis"} { // not in the images of 3.7: the check says to drop it
			r.ask(db, `DROP EXTENSION IF EXISTS postgis_tiger_geocoder`)
		}
		r.ask("app", `CREATE EXTENSION IF NOT EXISTS postgis; CREATE TABLE places (id int PRIMARY KEY, g geometry(Point, 4326)); INSERT INTO places SELECT n, ST_SetSRID(ST_MakePoint(n % 180, n % 90), 4326) FROM generate_series(1, 2000) n; CREATE INDEX ON places USING gist (g);`)
		q = append(q, question{"app", `SELECT count(*), md5(string_agg(ST_AsText(g), ',' ORDER BY id)) FROM places; SET enable_seqscan = off; SELECT count(*) FROM places WHERE g && ST_MakeEnvelope(10, 10, 20, 20, 4326)`, ""})
	}
	return q
}

func (r *rig) answers(q []question) []string {
	r.t.Helper()
	var out []string
	for _, x := range q {
		a, err := r.psql(r.serves(), x.db, x.sql, x.as)
		if err != nil {
			r.t.Errorf("%s (as %q): %v", x.sql, x.as, err)
		}
		out = append(out, a)
	}
	return out
}

func (r *rig) same(q []question, want []string) {
	r.t.Helper()
	for i, got := range r.answers(q) {
		if want[i] != got {
			r.t.Errorf("%s\nbefore: %s\nafter:  %s", q[i].sql, want[i], got)
		}
	}
	if r.t.Failed() {
		r.t.FailNow()
	}
}

// healthy looks into every index: each has to be in the order of this machine's
// collations, and hold every row. An index that was only copied to another C library fails here.
func (r *rig) healthy(major int) {
	r.t.Helper()
	r.ask("app", `CREATE EXTENSION IF NOT EXISTS amcheck`)
	n := r.ask("app", `SELECT count(*) FROM (SELECT bt_index_check(i.indexrelid, true) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am a ON a.oid = c.relam WHERE a.amname = 'btree' AND c.relkind = 'i' AND i.indisvalid OFFSET 0) x`)
	if k, _ := strconv.Atoi(n); k < 50 {
		r.t.Errorf("only %s indexes were looked at", n)
	}
	if major >= 15 {
		if n := r.ask("app", `SELECT count(*) FROM pg_database WHERE datallowconn AND datcollversion IS DISTINCT FROM pg_database_collation_actual_version(oid)`); n != "0" {
			r.t.Errorf("%s databases still have the old collation version", n)
		}
	}
	if n := r.ask("app", `SELECT count(*) FROM pg_collation WHERE collversion IS NOT NULL AND collversion IS DISTINCT FROM pg_collation_actual_version(oid)`); n != "0" {
		r.t.Errorf("%s collations still have the old version", n)
	}
	if n := r.ask("app", `SELECT count(*) FROM pg_stats WHERE schemaname = 'Sales'`); n == "0" {
		r.t.Error("there are no statistics")
	}
}
