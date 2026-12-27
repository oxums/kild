package pgha

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/plugins/container/docker"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// The proof on real servers (D360), in CI: `just test-pgha sync:18`. The real
// manager converts a real Postgres with the group's own image, etcd and
// HAProxy, in containers of c/docker on one machine. What stays simulated are
// the machines (killing all containers of one is its power cut), the leases of
// volumes and the deploy engine, which have tests of their own.
//
// A client writes all the time through the group's address and remembers what
// it was told is written. A commit whose answer it never got counts for nothing.
const (
	liveParts = "KILD_TEST_PGHA"       // "sync:18 two:16": what to prove, and with which Postgres
	liveImage = "KILD_TEST_PGHA_IMAGE" // the group's image; {major} is the version
	liveKills = "KILD_TEST_PGHA_KILLS"
	liveName  = "kild-pgha-live-"
	liveTTL   = 20 * time.Second // the least Patroni takes
	liveLag   = 1 << 20          // pgha.max_lag_on_failover
)

var livePartFuncs = map[string]func(l *live){
	"sync":    func(l *live) { l.kills(true) },
	"async":   func(l *live) { l.kills(false); l.tooFarBehind() },
	"voters":  (*live).voters,
	"moves":   (*live).moves,
	"two":     (*live).two,
	"archive": (*live).archive,
}

func TestLiveGroup(t *testing.T) {
	parts := strings.Fields(os.Getenv(liveParts))
	if len(parts) == 0 {
		t.Skip("set " + liveParts + ` (for example "sync:18") to run against real servers in Docker; just test-pgha builds the image first`)
	}
	for _, p := range parts {
		name, major, _ := strings.Cut(p, ":")
		f := livePartFuncs[name]
		n, err := strconv.Atoi(major)
		if f == nil || err != nil {
			t.Fatalf("there is no part %q: use one of %v with a version, like sync:18", p, sortedKeys(livePartFuncs))
		}
		t.Run(p, func(t *testing.T) {
			nodes := []string{"n1", "n2"}
			if name == "two" {
				nodes = nodes[:1]
			}
			f(newLive(t, n, name == "sync", nodes...))
		})
	}
}

func cli(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// live is a rig whose containers are real.
type live struct {
	*rig
	*Containers
	c     containerv1connect.ContainerServiceClient
	names map[string]string // container by resource
	wr    *writer
}

func (l *live) Backup(ctx context.Context, envID, resID, id string) (string, bool, error) {
	return l.world.Backup(ctx, envID, resID, id) // core/backup's own tests have the real one
}

type liveComps struct {
	deploy.Components
	c containerv1connect.ContainerServiceClient
	v volumev1connect.VolumeServiceClient
}

func (f *liveComps) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return f.c, nil
}
func (f *liveComps) Volume(string) (volumev1connect.VolumeServiceClient, error) { return f.v, nil }

// liveVolumes are the named volumes c/docker makes; they have no leases.
type liveVolumes struct {
	volumev1connect.UnimplementedVolumeServiceHandler
}

func (liveVolumes) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{}}), nil
}
func (liveVolumes) Usage(context.Context, *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: 64 << 20, FreeBytes: 100 << 30}), nil
}
func (liveVolumes) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	return connect.NewResponse(&volumev1.GetResponse{Volume: &volumev1.Volume{VolumeId: req.Msg.VolumeId}}), nil
}
func (liveVolumes) Attach(context.Context, *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	return connect.NewResponse(&volumev1.AttachResponse{}), nil
}
func (liveVolumes) Detach(context.Context, *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}
func (liveVolumes) Delete(ctx context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "-q", "--filter", "label=kild.volume-id="+req.Msg.VolumeId).Output()
	if name := strings.TrimSpace(string(out)); err == nil && strings.HasPrefix(name, liveName) {
		out, err = exec.CommandContext(ctx, "docker", "volume", "rm", name).CombinedOutput()
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("%w: %s", err, out))
	}
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}

// newLive is a single Postgres of the official image with a client that writes.
func newLive(t *testing.T, major int, sync bool, nodes ...string) *live {
	t.Helper()
	image := ""
	pins, err := os.ReadFile(filepath.Join("..", "..", "images", "postgres-ha", "bases"))
	must(t, err)
	for _, line := range strings.Split(string(pins), "\n") {
		if n, ref, _ := strings.Cut(strings.TrimSpace(line), " "); n == strconv.Itoa(major) {
			image = ref
		}
	}
	if image == "" {
		t.Fatalf("images/postgres-ha/bases has no Postgres %d", major)
	}
	clean := func() {
		if ids := strings.Fields(cli(t, "ps", "-aq", "--filter", "name="+liveName)); len(ids) > 0 {
			cli(t, append([]string{"rm", "-fv"}, ids...)...)
		}
		if vs := strings.Fields(cli(t, "volume", "ls", "-q", "--filter", "name="+liveName)); len(vs) > 0 {
			cli(t, append([]string{"volume", "rm", "-f"}, vs...)...)
		}
	}
	clean()
	t.Cleanup(clean)
	for _, img := range []string{image, VoterImage, ProxyImage, "docker.io/library/busybox:1.37"} { // the last is c/docker's portForwardImage
		cli(t, "pull", "-q", img)
	}

	mount, dir := "/var/lib/postgresql/data", "/var/lib/postgresql/data/pgdata" // Kild's template
	if major >= 19 {                                                            // as the newer images have it
		mount, dir = "/var/lib/postgresql", fmt.Sprintf("/var/lib/postgresql/%d/docker", major)
	}
	r := openRig(t, image, mount, dir, nodes...)
	p, err := docker.New(&sdk.Env{InstanceID: "pgha-live", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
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
	mux := http.NewServeMux()
	p.Mount(mux)
	mux.Handle(volumev1connect.NewVolumeServiceHandler(liveVolumes{}))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.CloseClientConnections)

	l := &live{rig: r, c: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL), names: map[string]string{}}
	r.bk = backup.New(backup.Options{Store: r.st, Config: r.cfg, DataDir: t.TempDir(), Keys: backup.StaticKeys(bytes.Repeat([]byte{7}, 32)),
		Components: &liveComps{c: l.c, v: volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL)},
		Primary:    func(ctx context.Context, doc *domain.Document, id string) string { return r.m.Primary(ctx, doc, id) },
		Failover:   func(ctx context.Context, env, id string, at time.Time) bool { return r.m.Failover(ctx, env, id, at) }})
	l.Containers = &Containers{Backups: r.bk, Store: r.st, Grace: func(context.Context, string, string) time.Duration { return time.Minute },
		Node: func(_ context.Context, _, res string) string { return l.nodeOf(res) }} // after going back it can be another machine than the server
	r.side, r.live = l, l
	for k, v := range map[string]any{"pgha.ttl": liveTTL.Milliseconds(), "pgha.loop_wait": 2000, "pgha.retry_timeout": 3000, "pgha.max_lag_on_failover": liveLag, "pgha.synchronous": sync,
		"pgha.poll_interval": 1000, "pgha.image": firstOf(os.Getenv(liveImage), "kild-postgres-ha:{major}")} {
		r.set(k, v)
	}
	r.restart()
	t.Cleanup(func() {
		if t.Failed() {
			l.tell()
		}
	})
	must(t, r.Commit(r.ctx, Change{EnvironmentID: r.env.ID, Deploy: []string{r.db}}))
	l.eventually("the single Postgres answers", 2*time.Minute, func() bool { return l.try("SELECT 1") == "1" })
	if got := l.try("CREATE TABLE t (id bigint PRIMARY KEY, pad text); SELECT 'made'"); got != "made" {
		t.Fatalf("make the table: %q", got)
	}

	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() { defer close(done); r.m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	l.wr = l.write()
	t.Cleanup(l.wr.stop)
	return l
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// tell prints what every container of the group said, for whoever reads the job's log.
func (l *live) tell() {
	s, _ := l.m.Get(l.ctx, l.env.ID, l.db)
	b, _ := json.MarshalIndent(s, "", "  ")
	l.t.Logf("the group as Kild sees it:\n%s", b)
	l.logMu.Lock()
	log := l.log.String()
	l.logMu.Unlock()
	l.t.Logf("Kild's log ends with:\n%s", log[max(0, len(log)-8<<10):])
	l.t.Logf("containers:\n%s", cli(l.t, "ps", "-a", "--filter", "name="+liveName, "--format", "{{.Names}}\t{{.Image}}\t{{.Status}}"))
	host := map[string]string{}
	for id, name := range l.names {
		host[name] = domain.NetworkName(l.doc(), id)
	}
	for _, name := range strings.Fields(cli(l.t, "ps", "-a", "--filter", "name="+liveName, "--format", "{{.Names}}")) {
		out, _ := exec.Command("docker", "logs", "--timestamps", "--tail", "120", name).CombinedOutput()
		l.t.Logf("---- %s (%s) ----\n%s", firstOf(host[name], "a helper, or replaced"), name, out)
	}
}

// ---- the containers (world.live) ----

func (l *live) run(p *proc, r *domain.Resource) error {
	d, err := l.st.GetDeployment(l.ctx, p.dep)
	if err != nil {
		return err
	}
	snap := deploy.ReadSnapshot(d)
	img := &containerv1.Image{Ref: snap.Image}
	if _, digest, ok := strings.Cut(snap.Image, "@"); ok {
		img.Digest = digest
	}
	spec := &containerv1.WorkloadSpec{WorkloadId: p.dep + "-0", Image: img, Env: snap.Env, Network: &containerv1.NetworkJoin{Hostname: snap.Hostname},
		Labels:    map[string]string{deploy.LabelDeployment: p.dep, deploy.LabelResource: p.res, deploy.LabelEnvironment: l.env.ID},
		Resources: &containerv1.Resources{MemoryBytes: uint64(max(memoryLimit(r), 0))},
		Stop:      &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 10_000}} // what core/deploy sends, whatever the image wants
	for _, path := range sortedKeys(p.files) {
		spec.Files = append(spec.Files, &containerv1.FileMount{Path: path, Content: []byte(p.files[path])})
	}
	for _, v := range r.Volumes {
		spec.Mounts = append(spec.Mounts, &containerv1.Mount{VolumeId: deploy.VolumeKey(l.env.ID, v.Volume), Path: v.MountPath, Name: "data"})
	}
	res, err := l.c.Apply(l.ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec}))
	if err != nil {
		return err
	}
	l.names[p.res] = res.Msg.GetWorkload().GetHandle() // c/docker's handle is the container's name
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(100 * time.Millisecond) {
		ws, err := l.c.List(l.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: p.dep}}))
		if err != nil {
			return err
		}
		for _, w := range ws.Msg.Workloads {
			switch w.State {
			case containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
				return nil
			case containerv1.WorkloadState_WORKLOAD_STATE_EXITED, containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
				return fmt.Errorf("it ended with %d: %s", w.ExitCode, w.Message)
			}
		}
		if time.Now().After(end) {
			return errors.New("it does not start")
		}
	}
}

func (l *live) end(p *proc) {
	name := l.names[p.res]
	for _, args := range [][]string{{"stop", "-t", "60", name}, {"rm", name}} { // the grace is pgha.stop_timeout's (World.Gone)
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil && !strings.Contains(string(out), "No such container") {
			l.t.Errorf("docker %s: %v %s", strings.Join(args, " "), err, out)
		}
	}
}

// refile writes files anew and signals, as core/deploy does for a resource that asks for that.
func (l *live) refile(p *proc) {
	signal := "SIGURG"
	if p.part != domain.HAVoter {
		signal = "SIGHUP"
	}
	for path, text := range p.files {
		f := filepath.Join(l.t.TempDir(), "file")
		must(l.t, os.WriteFile(f, []byte(text), 0o644))
		cli(l.t, "cp", f, l.names[p.res]+":"+path)
	}
	cli(l.t, "kill", "-s", signal, l.names[p.res])
}

// on are the running containers of a machine.
func (l *live) on(node string) (names []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, p := range l.procs {
		if p.node == node && p.part != domain.HAProxy && p.part != domain.HAReader { // every machine has a proxy; here there is one for all
			names = append(names, l.names[id])
		}
	}
	return names
}

func (l *live) nodeOf(res string) string { l.mu.Lock(); defer l.mu.Unlock(); return l.procs[res].node }

func (l *live) kill(names ...string) { cli(l.t, append([]string{"kill", "-s", "KILL"}, names...)...) }
func (l *live) start(names ...string) {
	cli(l.t, append([]string{"start"}, names...)...)
}

// ---- the client ----

// addr is where the database's name goes now.
func (l *live) addr(part string) (string, error) {
	id := l.db
	head, err := l.st.GetRevision(l.ctx, l.env.ID, 0)
	if err != nil {
		return "", err
	}
	for _, x := range domain.HAParts(head.Document, l.db) {
		if head.Document.Resources[x].HA.Part == part {
			id = x
		}
	}
	l.mu.Lock()
	name := l.names[id]
	l.mu.Unlock()
	out, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", name).Output()
	if ip := strings.Fields(string(out)); err == nil && len(ip) > 0 {
		return ip[0], nil
	}
	return "", fmt.Errorf("%s has no address: %w", part, err)
}

func (l *live) dial(ctx context.Context, part string) (*pgconn.PgConn, error) {
	ip, err := l.addr(part)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return pgconn.Connect(ctx, "postgres://app:pw@"+ip+":5432/app?sslmode=disable")
}

// ask answers a question through one of the group's addresses.
func (l *live) ask(part, sql string) (string, error) {
	ctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
	defer cancel()
	c, err := l.dial(ctx, part)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close(ctx) }()
	rs, err := c.Exec(ctx, sql).ReadAll()
	if err != nil {
		return "", err
	}
	var out []string
	for _, r := range rs {
		for _, row := range r.Rows {
			out = append(out, string(bytes.Join(row, []byte("|"))))
		}
	}
	return strings.Join(out, "\n"), nil
}

func (l *live) try(sql string) string { out, _ := l.ask(domain.HAProxy, sql); return out }

func (l *live) eventually(what string, limit time.Duration, f func() bool) {
	l.t.Helper()
	for end := time.Now().Add(limit); !f(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			l.t.Fatalf("never happened within %s: %s", limit, what)
		}
	}
}

type ack struct {
	id  int64
	at  time.Time
	lsn uint64
}

type writer struct {
	mu    sync.Mutex
	acked []ack
	last  error
	stop  func()
}

// write inserts rows one after another, each a commit of its own.
func (l *live) write() *writer {
	ctx, cancel := context.WithCancel(l.ctx)
	done := make(chan struct{})
	w := &writer{stop: sync.OnceFunc(func() { cancel(); <-done })}
	go func() {
		defer close(done)
		var c *pgconn.PgConn
		var err error
		for n := int64(1); ctx.Err() == nil; n++ { // a number is never used twice: whether its commit worked may be unknown
			if c == nil {
				if c, err = l.dial(ctx, domain.HAProxy); err != nil {
					w.mu.Lock()
					w.last = err
					w.mu.Unlock()
					pause(ctx, 100*time.Millisecond)
					continue
				}
			}
			ectx, end := context.WithTimeout(ctx, 5*time.Second)
			rs, err := c.Exec(ectx, fmt.Sprintf("INSERT INTO t VALUES (%d, repeat('x', 500)) RETURNING pg_current_wal_insert_lsn()", n)).ReadAll()
			end()
			w.mu.Lock()
			if err == nil {
				w.acked = append(w.acked, ack{n, time.Now(), lsn(string(rs[0].Rows[0][0]))})
			} else {
				w.last = err
			}
			w.mu.Unlock()
			if err != nil {
				_ = c.Close(ctx)
				c = nil
			}
			pause(ctx, 2*time.Millisecond)
		}
	}()
	return w
}

func (w *writer) all() []ack { w.mu.Lock(); defer w.mu.Unlock(); return slices.Clone(w.acked) }

// flows waits for a commit that began after now and returns its moment.
func (l *live) flows(limit time.Duration) time.Time {
	l.t.Helper()
	n := len(l.wr.all())
	var at time.Time
	l.eventually("a write is acknowledged", limit, func() bool {
		if a := l.wr.all(); len(a) > n+1 { // the first may have been on its way
			at = a[n+1].at
			return true
		}
		return false
	})
	return at
}

// stuck checks that nobody acknowledges a write for a while.
func (l *live) stuck(d time.Duration) {
	l.t.Helper()
	n := len(l.wr.all())
	time.Sleep(d)
	if m := len(l.wr.all()); m > n {
		l.t.Fatalf("%d writes were acknowledged and nobody should have taken them", m-n)
	}
}

// missing are acknowledged rows that are not there, and it forgets them.
func (l *live) missing() (lost []ack) {
	l.t.Helper()
	all := l.wr.all()
	out, err := l.ask(domain.HAProxy, "SELECT id FROM t")
	must(l.t, err)
	had := map[int64]bool{}
	for _, x := range strings.Fields(out) {
		id, _ := strconv.ParseInt(x, 10, 64)
		had[id] = true
	}
	for _, a := range all {
		if !had[a.id] {
			lost = append(lost, a)
		}
	}
	l.wr.mu.Lock()
	l.wr.acked = slices.DeleteFunc(l.wr.acked, func(a ack) bool { return slices.Contains(lost, a) })
	l.wr.mu.Unlock()
	return lost
}

func (l *live) complete(after string) {
	l.t.Helper()
	if lost := l.missing(); len(lost) > 0 {
		l.t.Fatalf("%d acknowledged rows are lost after %s, from %d to %d", len(lost), after, lost[0].id, lost[len(lost)-1].id)
	}
	l.t.Logf("after %s: %d acknowledged rows, all there", after, len(l.wr.all()))
}

// ---- the group ----

func (l *live) state() *State {
	l.t.Helper()
	s, err := l.m.Get(l.ctx, l.env.ID, l.db)
	must(l.t, err)
	return s
}

// over waits for the operation that runs and says how long nobody could write.
func (l *live) over(what string) {
	l.t.Helper()
	began, step := time.Now(), ""
	l.eventually(what+" is over", 8*time.Minute, func() bool {
		s := l.state()
		if s.Op == nil {
			if s.Last != nil && s.Last.Error != nil {
				l.t.Fatalf("%s: %+v", what, *s.Last.Error)
			}
			return true
		}
		for _, x := range s.Op.Steps {
			if x.State == "running" && x.Name != step {
				step = x.Name
				l.t.Logf("%s: %s", what, x.Title)
			}
		}
		return false
	})
	gap := time.Duration(0)
	l.flows(time.Minute)
	if a := l.wr.all(); len(a) > 1 {
		for i := range a[1:] {
			if a[i+1].at.After(began) {
				gap = max(gap, a[i+1].at.Sub(a[i].at))
			}
		}
	}
	l.t.Logf("%s took %s; the longest time without a write was %s", what, time.Since(began).Round(time.Second), gap.Round(100*time.Millisecond))
}

func (l *live) convert(edit ...func(*Request)) {
	l.t.Helper()
	p, err := l.m.Plan(l.ctx, l.req(edit...))
	must(l.t, err)
	for _, f := range p.Findings {
		if f.Blocks {
			l.t.Fatalf("%+v", f)
		}
	}
	must(l.t, l.m.Convert(l.ctx, l.req(edit...)))
	l.over("the conversion")
	l.settled()
	l.complete("the conversion")
	for _, x := range l.state().Members { // what core/deploy asks
		cli(l.t, "exec", l.names[x.ID], "kild-ha-health")
	}
	g := l.group()
	for _, id := range []string{g.Proxy, g.Reader} {
		cli(l.t, "exec", l.names[id], "wget", "-q", "-O", "/dev/null", fmt.Sprintf("http://127.0.0.1:%d/health", proxyBeat))
	}
}

// settled waits until the group could lose its primary: everything runs, every
// replica streams on the primary's timeline, and a synchronous one is one by
// Postgres' own word.
func (l *live) settled() {
	l.t.Helper()
	l.eventually("the group is complete", 4*time.Minute, func() bool {
		s := l.state()
		if s.Health != HealthOK || s.Op != nil {
			return false
		}
		tl, sync := 0, 0
		for _, m := range s.Members {
			if m.State != "running" && m.State != "streaming" || tl != 0 && m.Timeline != tl {
				return false
			}
			tl = m.Timeline
			if m.Sync {
				sync++
			}
		}
		if s.Synchronous && sync == 0 {
			return false
		}
		want := "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"
		if s.Synchronous {
			want += " AND sync_state <> 'async'"
		}
		n, _ := strconv.Atoi(l.try(want))
		return n >= len(s.Members)-1 || s.Synchronous && n > 0
	})
}

func (l *live) name(res string) string {
	if p := l.group().member(res); p != nil {
		return p.Name
	}
	return res
}

// kills loses the primary again and again: only its container, or its whole machine with a voter.
func (l *live) kills(sync bool) {
	n, _ := strconv.Atoi(os.Getenv(liveKills))
	if n <= 0 {
		n = 10
	}
	l.convert()
	if l.group().Sync != sync {
		l.t.Fatal("it has the wrong mode")
	}
	var longest time.Duration
	var most int64
	for i := range n {
		l.settled()
		time.Sleep(time.Duration(i%5) * 700 * time.Millisecond)
		old := l.state().Primary
		what := []string{l.names[old]}
		if i%2 == 1 {
			what = l.on(l.nodeOf(old))
		}
		at := time.Now()
		l.kill(what...)
		var now string
		l.eventually("another member takes over", 2*liveTTL+20*time.Second, func() bool {
			now = l.state().Primary
			return now != "" && now != old
		})
		first := l.flows(time.Minute)
		longest = max(longest, first.Sub(at))
		lost := l.missing()
		switch {
		case len(lost) > 0 && sync:
			l.t.Fatalf("kill %d: %d acknowledged rows are lost, from %d to %d", i+1, len(lost), lost[0].id, lost[len(lost)-1].id)
		case len(lost) > 0:
			bytes, may := l.loss(lost, at)
			most = max(most, bytes)
			if bytes > may {
				l.t.Fatalf("kill %d: %d bytes of acknowledged rows are lost, and at most %d may be", i+1, bytes, may)
			}
		}
		l.t.Logf("kill %d of %d: %s after %s, writes again after %s, %d rows lost", i+1, n, l.name(now), l.name(old), first.Sub(at).Round(100*time.Millisecond), len(lost))
		l.start(what...)
	}
	l.settled()
	l.complete("the kills, without what a failover lost")
	l.mu.Lock()
	told := slices.DeleteFunc(slices.Clone(l.said), func(x Notice) bool { return x.Event != "database.failover" })
	l.mu.Unlock()
	if len(told) != n {
		l.t.Fatalf("people heard of %d failovers, and there were %d", len(told), n)
	}
	l.t.Logf("%d kills of the primary: the longest pause was %s, the most lost %d bytes", n, longest.Round(100*time.Millisecond), most)
	l.noSecret()
}

// loss is how much log the lost rows are, and how much they may be: what the
// setting says, and what was written since the primary last told the voters how
// far it was: every pgha.loop_wait, and a round may take pgha.retry_timeout,
// so it told them of whatever was written five seconds before it died.
func (l *live) loss(lost []ack, killed time.Time) (bytes, may int64) {
	first, last := lost[0], lost[len(lost)-1]
	told := ack{}
	for _, a := range append(l.wr.all(), lost...) {
		if a.at.Before(killed.Add(-5*time.Second)) && a.at.After(told.at) {
			told = a
		}
	}
	if told.id == 0 {
		l.t.Fatal("the writer was not at work for five seconds before the kill")
	}
	return int64(last.lsn - first.lsn), liveLag + int64(last.lsn-told.lsn)
}

// tooFarBehind loses the primary while the replica lacks more than the setting
// allows. Nothing takes over, until a person says so.
func (l *live) tooFarBehind() {
	s := l.state()
	old, other := s.Primary, ""
	for _, m := range s.Members {
		if m.ID != old {
			other = m.ID
		}
	}
	cli(l.t, "pause", l.names[other])
	// A frozen receiver still has some megabytes on its way: this is far more.
	if out, err := l.ask(domain.HAProxy, "CREATE TABLE much AS SELECT repeat(md5(g::text), 30) AS x FROM generate_series(1, 200000) g; SELECT count(*) FROM much"); out != "200000" {
		l.t.Fatalf("write a lot: %s %v", out, err)
	}
	time.Sleep(6 * time.Second) // the primary has told the voters
	l.kill(l.names[old])
	cli(l.t, "unpause", l.names[other])
	time.Sleep(5 * time.Second)
	l.stuck(2 * liveTTL)
	if s = l.state(); s.Health != HealthDown || !strings.Contains(s.Detail, "pgha.max_lag_on_failover") {
		l.t.Fatalf("the group says %s: %s", s.Headline, s.Detail)
	}
	must(l.t, l.m.Promote(l.ctx, l.req()))
	l.over("the promotion")
	if p := l.state().Primary; p != other {
		l.t.Fatalf("%s is the primary", l.name(p))
	}
	l.t.Logf("promoted by hand: %d acknowledged rows lost", len(l.missing()))
	l.start(l.names[old])
	l.settled() // it rewinds, or copies everything
	l.complete("the old primary came back")
}

// voters loses voters: one, two, then the replica too.
func (l *live) voters() {
	l.convert()
	g := l.group()
	primary, other := l.state().Primary, ""
	for _, m := range g.Members {
		if m.ID != primary {
			other = m.ID
		}
	}
	var vs []string
	for _, v := range g.Voters {
		vs = append(vs, l.names[v.ID])
	}
	l.kill(vs[0])
	l.eventually("Kild sees that a voter is missing", time.Minute, func() bool { return l.state().Health == HealthPartial })
	l.flows(10 * time.Second)

	l.kill(vs[1], vs[2])
	l.eventually("the primary goes on alone (failsafe)", 2*time.Minute, func() bool { return l.state().Failsafe })
	n := len(l.wr.all())
	time.Sleep(2 * liveTTL)
	if s := l.state(); s.Primary != primary || s.Health != HealthAlone || len(l.wr.all()) < n+100 {
		l.t.Fatalf("without a voter: %s, primary %q, %d writes", s.Headline, l.name(s.Primary), len(l.wr.all())-n)
	}
	l.flows(10 * time.Second)

	l.kill(l.names[other]) // the primary can't know any more whether it is the only one
	l.eventually("the primary stops taking writes", 2*time.Minute, func() bool { return l.state().Primary == "" })
	l.stuck(liveTTL)

	l.start(append(vs, l.names[other])...)
	l.settled()
	l.complete("all voters were gone")

	old := l.state().Primary // a machine with a voter: two of three still agree
	at := time.Now()
	l.kill(l.on(l.nodeOf(old))...)
	l.eventually("another member takes over with two voters", 2*liveTTL+20*time.Second, func() bool { p := l.state().Primary; return p != "" && p != old })
	l.flows(time.Minute)
	if lost := l.missing(); len(lost) > 0 {
		if bytes, may := l.loss(lost, at); bytes > may {
			l.t.Fatalf("%d bytes are lost, and at most %d may be", bytes, may)
		}
	}
}

// moves does what people do with a group that is well.
func (l *live) moves() {
	l.convert()
	l.eventually("the read-only address goes to the replica", time.Minute, func() bool {
		out, err := l.ask(domain.HAReader, "SELECT pg_is_in_recovery()")
		return err == nil && out == "t"
	})
	l.refused(l.m.Promote(l.ctx, l.req()), "primary_answers")

	old := l.state().Primary
	must(l.t, l.m.Switchover(l.ctx, l.req()))
	l.over("the switchover")
	if p := l.state().Primary; p == old || p == "" {
		l.t.Fatalf("%q is the primary", l.name(p))
	}
	l.settled()
	l.complete("a planned switchover")

	// Another password for replication: a replica that starts anew logs in with it.
	was, err := l.m.open(l.ctx, l.st, l.group(), &l.group().Shape)
	must(l.t, err)
	must(l.t, l.st.Tx(l.ctx, func(tx store.Tx) error { return l.m.Rotate(l.ctx, tx, l.db) }))
	l.eventually("the new password is in place", 2*time.Minute, func() bool { return !l.group().Renew })
	k, err := l.m.open(l.ctx, l.st, l.group(), &l.group().Shape)
	must(l.t, err)
	if k.Password == was.Password {
		l.t.Fatal("the password did not change")
	}
	time.Sleep(3 * time.Second) // the members read their files again
	for _, m := range l.state().Members {
		if m.Role == "replica" {
			l.kill(l.names[m.ID])
			l.start(l.names[m.ID])
		}
	}
	l.eventually("the replica is seen as gone or back", 30*time.Second, func() bool { return l.try("SELECT count(*) FROM pg_stat_replication") == "1" })
	l.settled()

	yes := true
	must(l.t, l.m.Convert(l.ctx, l.req(func(q *Request) { q.Synchronous = &yes })))
	l.eventually("commits wait for a replica", time.Minute, func() bool {
		return l.try("SELECT count(*) FROM pg_stat_replication WHERE sync_state <> 'async'") == "1"
	})
	l.settled()

	// Patroni's settings are in the files a backup has too. What a restore does with those (core/pitr) leaves a plain server's.
	lead := l.state().Primary
	cli(l.t, "exec", l.names[lead], "sh", "-euc", `cd "$1"; grep -q "^synchronous_standby_names = '..*'" postgresql.conf; mkdir /tmp/plain; cp postgresql*.conf pg_hba.conf patroni.dynamic.json /tmp/plain; cd /tmp/plain; `+
		pitr.Plain+`if grep "^include\|^synchronous_standby_names\|^hba_file" postgresql.conf || grep kild-ha pg_hba.conf || [ -e patroni.dynamic.json ]; then exit 1; fi`, "sh", l.m.dataDir(l.ctx, l.group(), lead))

	must(l.t, l.m.Revert(l.ctx, l.req()))
	l.over("going back")
	l.complete("going back to a single Postgres")
	if out := l.try("SELECT count(*) FROM pg_roles WHERE rolname = 'kild_ha' UNION ALL SELECT count(*) FROM pg_replication_slots"); out != "0" && out != "0\n0" {
		l.t.Fatalf("something of the group stays in the database: %q", out)
	}
	ps := strings.Fields(cli(l.t, "ps", "-a", "--format", "{{.Names}}", "--filter", "name="+liveName))
	ps = slices.DeleteFunc(ps, func(n string) bool { return strings.Contains(n, "-portfwd") }) // c/docker's own helper, which goes when idle
	if len(ps) != 1 {
		l.t.Fatalf("these containers are left: %v", ps)
	}
	// They go after the change is told as done, and a try that failed is repeated after sweepAgain.
	l.eventually("only the database's own volume is left", 2*sweepAgain, func() bool {
		return len(strings.Fields(cli(l.t, "volume", "ls", "-q", "--filter", "name="+liveName))) == 1
	})
	l.convert() // what the first group left on the volume is not in the way
	l.noSecret()
}

// two has two machines: nothing fails over by itself, and the old primary's return does no harm.
func (l *live) two() {
	l.convert()
	if g := l.group(); g.Level != Manual || len(g.Voters) != 1 {
		l.t.Fatalf("%s with %d voters", g.Level, len(g.Voters))
	}
	must(l.t, l.m.Switchover(l.ctx, l.req()))
	l.over("the switchover")
	l.settled()
	l.complete("a planned switchover")

	old := l.state().Primary
	node := l.nodeOf(old)
	if node == placement.Server {
		l.t.Fatal("the primary did not move")
	}
	gone := l.on(node)
	l.kill(gone...)
	l.power(false, node)
	at := time.Now()
	l.eventually("Kild sees that nobody takes writes", time.Minute, func() bool { return l.state().Primary == "" })
	l.stuck(2 * liveTTL)
	l.refused(l.m.Promote(l.ctx, l.req()), "still_on")
	for _, p := range l.group().Members { // no voter answers, and Promote compares members by this
		if x := l.m.look(l.ctx, l.group()).members[p.ID]; p.ID != old && (x == nil || x.log == 0) {
			l.t.Fatalf("%s does not say how far it has the log: %+v", p.Name, x)
		}
	}
	must(l.t, l.m.Promote(l.ctx, l.req(func(q *Request) { q.Off = true })))
	l.over("the promotion")
	if lost := l.missing(); len(lost) > 0 {
		bytes, _ := l.loss(lost, at)
		l.t.Logf("%d rows are lost, %d bytes of log", len(lost), bytes)
	}

	// It comes back as it was, with its voter, and leads a group that does not
	// exist any more, on a timeline with the number the new primary's has too.
	l.start(gone...)
	there := func(sql string) (string, error) {
		out, err := exec.Command("docker", "exec", l.names[old], "psql", "-h", "/var/run/postgresql", "-U", "app", "-d", "app", "-tAqc", sql).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	l.eventually("the old primary leads on its own", 2*time.Minute, func() bool { _, err := there("CREATE TABLE only_here ()"); return err == nil })
	l.flows(20 * time.Second)
	l.power(true, node)
	l.settled()
	if out, err := there("SELECT to_regclass('only_here') IS NULL"); err != nil || out != "t" {
		l.t.Fatalf("it follows with rows the primary never had: %q %v", out, err)
	}
	l.complete("the old primary came back")
	l.logGone(old)
	l.noSecret()
}

// logGone has a replica away for so long that the primary has deleted the log it needs. It copies everything again.
func (l *live) logGone(replica string) {
	l.set("pgha.stuck_after", 30_000)
	l.kill(l.names[replica])
	for _, sql := range slices.Concat([]string{"ALTER SYSTEM SET max_slot_wal_keep_size = '32MB'", "ALTER SYSTEM SET wal_keep_size = 0", "SELECT pg_reload_conf()"},
		slices.Repeat([]string{"SELECT pg_logical_emit_message(false, 'kild', 'x')", "SELECT pg_switch_wal()"}, 8), []string{"CHECKPOINT", "ALTER SYSTEM RESET ALL", "SELECT pg_reload_conf()"}) {
		if _, err := l.ask(domain.HAProxy, sql); err != nil {
			l.t.Fatalf("%s: %v", sql, err)
		}
	}
	l.start(l.names[replica])
	l.eventually("Kild has it copy everything again", 3*time.Minute, func() bool {
		l.logMu.Lock()
		defer l.logMu.Unlock()
		return strings.Contains(l.log.String(), "copies everything again")
	})
	l.settled()
	l.complete("a replica lost its place in the log")
}

// archive keeps the continuous archive (core/pitr) going across a failover.
func (l *live) archive() {
	l.convert()
	for k, v := range map[string]any{"pitr.flush_interval": 1000, "pitr.check_interval": 1000, "pitr.status_interval": 1000, "pitr.max_retained": 256 << 20, "pitr.base.retry": 10_000, "pitr.retry.max_backoff": 1000} {
		l.set(k, v)
	}
	a := pitr.New(pitr.Options{Store: l.st, Config: l.cfg, Backups: l.bk, DataDir: l.t.TempDir(), KeepSlot: l.m.KeepSlot, Logger: slog.New(slog.NewTextHandler(l.rig, nil))})
	ctx, cancel := context.WithCancel(l.ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.Run(ctx) }()
	bases := make(chan struct{})
	go func() { // the job runner's part: base backups that wait
		defer close(bases)
		for pause(ctx, time.Second) {
			q, _ := l.st.ListBackups(ctx, store.BackupFilter{States: []store.BackupState{store.BackupQueued}}, store.Page{Limit: 100})
			for _, b := range q.Items {
				if err := l.bk.Run(ctx, b); err != nil {
					l.t.Logf("a base backup: %v", err)
				}
			}
		}
	}()
	defer func() { cancel(); <-done; <-bases }()
	must(l.t, a.Set(l.ctx, l.env.ID, l.db, pitr.Change{Enabled: true}))
	covers := func(what string, at time.Time) *pitr.Status {
		l.t.Helper()
		var s *pitr.Status
		l.eventually(what, 4*time.Minute, func() bool {
			var err error
			s, err = a.Status(l.ctx, l.env.ID, l.db, false)
			must(l.t, err)
			return s.State == pitr.StateProtected && s.CoveredAt != nil && s.CoveredAt.After(at)
		})
		return s
	}
	first := covers("the archive covers the group", time.Now())
	l.eventually("the slot is on both members", time.Minute, func() bool {
		for _, m := range l.group().Members {
			if out, err := l.SQL(l.ctx, l.env.ID, m.ID, "SELECT count(*) FROM pg_replication_slots WHERE slot_name LIKE 'kild\\_pitr%';"); err != nil || out != "1" {
				return false
			}
		}
		return true
	})
	for range 2 {
		l.settled()
		old := l.state().Primary
		l.kill(l.names[old])
		l.eventually("another member takes over", 2*liveTTL+20*time.Second, func() bool { p := l.state().Primary; return p != "" && p != old })
		at := l.flows(time.Minute)
		if s := covers("the archive goes on at the new primary", at.Add(5*time.Second)); s.ChainID != first.ChainID {
			l.t.Fatal("the archive began anew: what is before the failover and after it are two windows")
		}
		l.start(l.names[old])
	}
	tl, err := a.Timeline(l.ctx, l.env.ID, l.db, time.Time{}, time.Time{})
	must(l.t, err)
	for _, x := range tl.Gaps { // an asynchronous failover may lose something, and the archive has to say so
		l.t.Logf("a gap from %s to %s (%+v)", x.From, x.To, x)
		if x.To.Sub(x.From) > 2*liveTTL+time.Minute {
			l.t.Fatal("it is too long for a failover")
		}
	}
	if len(tl.Windows) == 0 {
		l.t.Fatal("nothing can be restored")
	}
}

// noSecret looks for the group's password in everything that was logged.
func (l *live) noSecret() {
	l.t.Helper()
	g := l.group()
	k, err := l.m.open(l.ctx, l.st, g, &g.Shape)
	must(l.t, err)
	l.logMu.Lock()
	said := l.log.String()
	l.logMu.Unlock()
	for id, name := range l.names {
		if out, err := exec.Command("docker", "logs", name).CombinedOutput(); err == nil && bytes.Contains(out, []byte(k.Password)) {
			l.t.Errorf("%s logs the replication password", l.name(id))
		}
	}
	if strings.Contains(said, k.Password) {
		l.t.Error("Kild logs the replication password")
	}
}
