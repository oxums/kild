package api_test

// The proof on real file systems (docs/36-p4b-build.md, "timetravel"): `just
// test-timetravel`, in CI the job timetravel. Postgres with a recovery archive
// and a service with two volumes run in containerd, on btrfs and on ZFS, beside
// a key-value store. A writer puts the same number into all of them, one after
// the other, as fast as it can, and notes when. Then:
//
//   - nothing but the switch itself ever refuses it a write
//   - after going back, each place has a number of the moment the plan promises,
//     and they are no further apart than the point says; on ZFS not at all
//   - after the undo, everything is there that was ever acknowledged
//   - a run that is prepared and stopped leaves nothing, and takes nothing with it
//   - when the undo is over and the points are gone, so is every old volume
//
// Not proven: large data, real disks, how long a switch takes there.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

func TestTravelLive(t *testing.T) {
	bin, socket := os.Getenv("KILD_TEST_TRAVEL"), os.Getenv("KILD_TEST_CONTAINERD")
	if bin == "" || socket == "" {
		t.Skip("`just test-timetravel` runs it, as root on Linux, with containerd, btrfs and ZFS")
	}
	for _, fs := range []struct {
		driver, root string
		config       map[string]any
	}{
		{"btrfs", os.Getenv("KILD_TEST_BTRFS_ROOT"), nil},
		{"zfs", os.Getenv("KILD_TEST_ZFS_ROOT"), map[string]any{"parentDataset": os.Getenv("KILD_TEST_ZFS_PARENT"), "createParent": true}},
	} {
		t.Run(fs.driver, func(t *testing.T) {
			if fs.root == "" {
				t.Skip("this kernel does not have it")
			}
			h := newHarness(t)
			h.fakes("c", "v", "net") // without a network a container has a loopback of its own, which is all that is needed
			for k, v := range map[string]any{"deploy.stop.grace": 30_000, "deploy.health.poll_interval": 200, "deploy.supervise.interval": 1_000,
				"pitr.flush_interval": 1_000, "pitr.check_interval": 1_000, "pitr.min_free": 64 << 20, // the volumes have 1 GiB
				"timetravel.check_interval": 1_000, "timetravel.undo.keep": 60_000} {
				h.set(k, v)
			}
			volumes := map[string]any{"root": fs.root, "usageCacheSeconds": 0}
			maps.Copy(volumes, fs.config)
			v := h.real("v/"+fs.driver, filepath.Join(bin, "v-"+fs.driver), volumes)
			c := h.real("c/container", filepath.Join(bin, "c-container"), map[string]any{"containerdAddress": socket, "namespace": "kild-runtime-test",
				"cgroupParent": "/kild-runtime-test", "volumeRoot": fs.root, "logPollMs": 50})
			l := &live{travels: travelsOf(t, h, 3*time.Minute), atomic: fs.driver == "zfs", line: map[int]bool{},
				volumes: volumev1connect.NewVolumeServiceClient(v.HTTPClient, v.BaseURL), containers: containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)}
			l.h.set("timetravel.poll_interval", 200)
			t.Cleanup(l.restores)
			l.prove(fs.driver)
		})
	}
}

// real runs a component as a process of its own, as the agent does, and makes it the default of its kind.
func (h *harness) real(id, binary string, change map[string]any) component.Conn {
	h.t.Helper()
	ctx := h.t.Context()
	h.host.Register(component.Definition{ID: id, Mode: component.ModeProcess, Binary: binary})
	info, err := h.host.Describe(ctx, id)
	if err != nil {
		h.t.Fatal(id, err)
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(info.Defaults, &cfg); err != nil {
		h.t.Fatal(id, err)
	}
	maps.Copy(cfg, change)
	raw, _ := json.Marshal(cfg)
	sn, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: id, Name: id, Config: raw})
	if err != nil {
		h.t.Fatal(id, err)
	}
	kind, _, _ := strings.Cut(id, "/")
	if err := h.st.SetDefaultComponentInstance(ctx, kind, sn.ID); err != nil {
		h.t.Fatal(id, err)
	}
	h.t.Cleanup(func() {
		if lines, _ := h.host.Logs(sn.ID); h.t.Failed() {
			for _, x := range lines[max(0, len(lines)-80):] {
				h.t.Log(id, x.Level, x.Msg, x.Attrs)
			}
		}
	})
	for end := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		s, _ := h.host.Get(sn.ID)
		if c, err := h.host.Conn(sn.ID); err == nil && s.State == component.StateServing {
			return c
		}
		if time.Now().After(end) || s.State == component.StateDegraded {
			h.t.Fatalf("%s does not serve: %s %s", id, s.State, s.Reason)
		}
	}
}

// restores prints what every restore said, when the test failed.
func (l *live) restores() {
	if !l.Failed() {
		return
	}
	var list struct{ Items []struct{ ID, State string } }
	l.owner.do("GET", "/v1/restores?purpose=travel&environmentId="+l.id, nil, &list)
	for _, r := range list.Items {
		said, _ := io.ReadAll(l.owner.do("GET", "/v1/restores/"+r.ID+"/logs", nil, nil).Body)
		l.Logf("the restore %s is %s:\n%s", r.ID, r.State, said)
	}
}

// places are where the writer puts a number, in this order: a table, a file in each of two volumes, a key.
var places = []string{"db", "a", "b", "key"}

// mark is when a number was written to a place. Without acked nobody was told that it is there.
type mark struct{ began, acked time.Time }

// span is the moment something is of: what was acknowledged by from is there, what began after to is not.
type span struct{ from, to time.Time }

// live is an environment with real data and somebody who writes it.
type live struct {
	*travels
	volumes    volumev1connect.VolumeServiceClient
	containers containerv1connect.ContainerServiceClient
	atomic     bool // the snapshots of a point are of one moment

	mu     sync.Mutex
	rounds []map[string]mark // of the number i+1, by place
	line   map[int]bool      // what the table was told, in the history it has now
	quit   bool
	halted chan struct{} // closed when the writer has stopped, because of err, at
	err    error
	at     time.Time
}

// sh runs a command in the container that serves a resource.
func (l *live) sh(env, name, script string) (string, error) {
	on, err := l.h.st.ServingDeployments(l.ctx, env)
	if err != nil {
		return "", err
	}
	rev, err := l.h.st.GetRevision(l.ctx, env, 0)
	if err != nil {
		return "", err
	}
	for id, d := range on {
		if r := rev.Document.Resources[id]; r == nil || r.Name != name || d.State != domain.DeployActive {
			continue
		}
		res, err := l.containers.List(l.ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelDeployment: d.ID}}))
		if err != nil {
			return "", err
		}
		for _, w := range res.Msg.Workloads {
			if w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
				continue
			}
			out, code, stderr, err := (&backup.Workload{Client: l.containers, Handle: w.Handle}).Output(l.ctx, script, nil)
			if err == nil && code != 0 {
				err = fmt.Errorf("exit code %d: %s", code, stderr)
			}
			return strings.TrimSpace(out), err
		}
	}
	return "", errors.New(name + " does not run")
}

// sql asks over the loopback, as Kild does: the server that only sets up new data listens on the socket alone.
func (l *live) sql(env, q string) (string, error) {
	return l.sh(env, "db", `psql -X -h 127.0.0.1 -U postgres -qAt -v ON_ERROR_STOP=1 -c "`+q+`"`)
}

// write puts the next number everywhere.
func (l *live) write(key string) error {
	l.mu.Lock()
	round := map[string]mark{}
	l.rounds = append(l.rounds, round)
	n := len(l.rounds)
	l.mu.Unlock()
	put := func(do func() error, places ...string) error {
		m := mark{began: time.Now()}
		err := do()
		if err == nil {
			m.acked = time.Now()
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, p := range places {
			round[p] = m
		}
		if err == nil && places[0] == "db" {
			l.line[n] = true
		}
		return err
	}
	if err := put(func() error { _, err := l.sql(l.id, fmt.Sprintf("INSERT INTO t VALUES (%d)", n)); return err }, "db"); err != nil {
		return err
	}
	if err := put(func() error { // a file is replaced in one step: nobody sees half of one
		_, err := l.sh(l.id, "files", fmt.Sprintf("for v in a b; do echo %d >/$v/new && mv /$v/new /$v/n || exit 1; done", n))
		return err
	}, "a", "b"); err != nil {
		return err
	}
	return put(func() error {
		if res := l.owner.do("PUT", key, map[string]any{"key": "n", "text": strconv.Itoa(n), "contentType": "text/plain"}, nil); res.StatusCode >= 300 {
			return fmt.Errorf("the key-value store answers %d", res.StatusCode)
		}
		return nil
	}, "key")
}

// writes goes on writing until something refuses it.
func (l *live) writes() {
	id, _ := named(l.T, l.doc(l.id), "sessions")
	halted := make(chan struct{})
	l.halted = halted
	go func() {
		defer close(halted)
		for {
			err := l.write("/v1/kv/" + id + "/value")
			l.mu.Lock()
			l.err, l.at = err, time.Now()
			over := err != nil || l.quit
			l.mu.Unlock()
			if over {
				return
			}
		}
	}()
}

// undisturbed fails when something refused a write.
func (l *live) undisturbed(what string) {
	l.Helper()
	select {
	case <-l.halted:
		l.Fatalf("%s: a write was refused: %v", what, l.err)
	default:
	}
}

// has compares the data of env with what it should be of. apart: how far from
// each other the places may be at most. line: what the table was told in the
// history it comes from.
func (l *live) has(what, env string, want map[string]span, apart time.Duration, line map[int]bool) map[int]bool {
	l.Helper()
	l.wait(what+": the database to answer", func() bool { _, err := l.sql(env, "SELECT 1"); return err == nil })
	at, rows := map[string]int{}, map[int]bool{}
	out, err := l.sql(env, "SELECT n FROM t ORDER BY n")
	for _, s := range strings.Fields(out) {
		at["db"], _ = strconv.Atoi(s)
		rows[at["db"]] = true
	}
	if err != nil || at["db"] == 0 {
		l.Fatalf("%s: the table has %q: %v", what, out, err)
	}
	for _, v := range []string{"a", "b"} {
		out, err := l.sh(env, "files", "cat /"+v+"/n")
		if at[v], _ = strconv.Atoi(out); err != nil || at[v] == 0 {
			l.Fatalf("%s: the file in %s has %q: %v", what, v, out, err)
		}
	}
	id, _ := named(l.T, l.doc(env), "sessions")
	var v struct{ Text string }
	l.owner.ok("GET", "/v1/kv/"+id+"/value?key=n", nil, &v)
	if at["key"], _ = strconv.Atoi(v.Text); at["key"] == 0 {
		l.Fatalf("%s: the key has %q", what, v.Text)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	var last, first time.Time // of what is there the last that began, and of what is missing the first that was acknowledged
	for _, p := range places {
		least, most := 0, 0
		for i, r := range l.rounds {
			if m := r[p]; !m.acked.IsZero() && !m.acked.After(want[p].from) {
				least = i + 1
			}
			if m := r[p]; !m.began.IsZero() && !m.began.After(want[p].to) {
				most = i + 1
			}
		}
		if at[p] < least || at[p] > most {
			l.Errorf("%s: %s has %d, and it should have %d to %d", what, p, at[p], least, most)
		}
		if m := l.rounds[at[p]-1][p]; m.began.After(last) {
			last = m.began
		}
		if at[p] < len(l.rounds) {
			if m := l.rounds[at[p]][p]; !m.acked.IsZero() && (first.IsZero() || m.acked.Before(first)) {
				first = m.acked
			}
		}
	}
	if d := last.Sub(first); !first.IsZero() && d > apart+time.Millisecond {
		l.Errorf("%s: %v are at least %s apart, and %s were promised", what, at, d, apart)
	}
	if l.atomic && apart < time.Hour && (at["a"] > at["db"] || at["b"] > at["a"] || at["b"] < at["db"]-1) {
		l.Errorf("%s: %v are not of one moment", what, at)
	}
	for n := range line {
		if !l.rounds[n-1]["db"].acked.After(want["db"].from) && !rows[n] {
			l.Errorf("%s: the table lost %d, which was acknowledged", what, n)
		}
	}
	for n := range rows {
		if l.rounds[n-1]["db"].began.After(want["db"].to) {
			l.Errorf("%s: the table has %d, which came later", what, n)
		}
	}
	l.Logf("%s: %v, %d rows", what, at, len(rows))
	return rows
}

// promised is what a plan says of when everything will be. asked: when the
// points it uses were asked for; what was acknowledged before that is in them.
func (l *live) promised(p travelPlan, asked time.Time) map[string]span {
	l.Helper()
	want := map[string]span{}
	for name, in := range map[string][]string{"db": {"db"}, "files": {"a", "b"}, "sessions": {"key"}} {
		r := p.row(name)
		if r.Does != "returns" || r.At == nil {
			l.Fatalf("%s: %+v", name, r)
		}
		s := span{from: asked, to: r.At.Add(time.Millisecond)} // the API rounds down
		if r.Source == "moment" {
			s = span{*r.At, *r.At}
		}
		for _, x := range in {
			want[x] = s
		}
	}
	return want
}

// back goes back in place while the writer writes, and looks at what is there
// then. It answers with what an undo has to bring back.
func (l *live) back(what string, ask map[string]any, asked time.Time, apart time.Duration) (travelRun, map[int]bool, span) {
	l.Helper()
	want, before := l.promised(l.plan(ask), asked), l.line
	r := l.until(l.goes("back", ask).ID, "done")
	l.settle(l.id)
	was := l.refused(r, what)
	l.line = l.has(what, l.id, want, apart, before)
	fmt.Printf("::notice title=timetravel::%s: prepared in %s, down for %s\n", what, r.ReadyAt.Sub(*r.CreatedAt).Round(time.Millisecond), r.DownTo.Sub(*r.DownFrom).Round(time.Millisecond))
	l.writes()
	return r, before, was
}

// halt waits for the writer to stop.
func (l *live) halt(what string) {
	l.Helper()
	select {
	case <-l.halted:
	case <-time.After(time.Minute):
		l.Fatalf("%s: the environment stopped, and nobody was refused a write", what)
	}
}

// refused waits for the writer to stop, and it was the switch that stopped it. What it wrote is all there was.
func (l *live) refused(r travelRun, what string) span {
	l.Helper()
	l.halt(what)
	if l.at.Before(r.DownFrom.Add(-time.Millisecond)) {
		l.Fatalf("%s: a write was refused %s before anything was stopped: %v", what, r.DownFrom.Sub(l.at), l.err)
	}
	return span{l.at, l.at}
}

func (l *live) undo(what string, r travelRun, line map[int]bool, at span) {
	l.Helper()
	l.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	l.until(r.ID, "undone")
	l.settle(l.id)
	l.halt(what)
	l.has(what, l.id, map[string]span{"db": at, "a": at, "b": at, "key": at}, time.Hour, line)
	l.line = line
	l.writes()
}

// kept are the volumes the driver has.
func (l *live) kept() (out []string) {
	l.Helper()
	res, err := l.volumes.List(l.ctx, connect.NewRequest(&volumev1.ListRequest{}))
	if err != nil {
		l.Fatal(err)
	}
	for _, v := range res.Msg.Volumes {
		out = append(out, v.VolumeId)
	}
	slices.Sort(out)
	return out
}

// used are the volumes of the settings of an environment.
func (l *live) used(envs ...string) (out []string) {
	for _, env := range envs {
		for id, r := range l.doc(env).Resources {
			if r.Kind == domain.KindVolume {
				out = append(out, deploy.VolumeKey(env, id))
			}
		}
	}
	slices.Sort(out)
	return out
}

func (l *live) prove(driver string) {
	volume := func(name string) string { return l.create(name, "volume", map[string]any{"sizeBytes": 1 << 30}) }
	db, rows := l.create("db", "database", nil), volume("rows")
	l.change(map[string]any{"op": "update", "resourceId": db, "patch": map[string]any{"source": map[string]any{"image": "docker.io/library/postgres:17-alpine"},
		"variables": map[string]any{"POSTGRES_PASSWORD": "pw"}, "volumes": []map[string]any{{"volume": rows, "mountPath": "/var/lib/postgresql/data"}}}})
	files, a, b := l.create("files", "service", map[string]any{"startCommand": "trap 'exit 0' TERM; while :; do sleep 0.2; done"}), volume("a"), volume("b")
	l.change(map[string]any{"op": "update", "resourceId": files, "patch": map[string]any{"source": map[string]any{"image": "docker.io/library/alpine:3.20"},
		"volumes": []map[string]any{{"volume": a, "mountPath": "/a"}, {"volume": b, "mountPath": "/b"}}}})
	l.create("sessions", "kv", nil)
	l.apply()
	l.wait("the table", func() bool {
		_, err := l.sql(l.id, "CREATE TABLE IF NOT EXISTS t (n int PRIMARY KEY)")
		return err == nil
	})
	l.owner.ok("PUT", l.env+"/resources/"+db+"/pitr", map[string]any{"enabled": true}, nil)
	l.wait("the first base backup", func() bool {
		var s struct{ State string }
		l.owner.ok("GET", l.env+"/resources/"+db+"/pitr", nil, &s)
		return s.State == "protected"
	})

	l.writes()
	time.Sleep(2 * time.Second)
	take := func() (travelPoint, time.Time) {
		asked := time.Now()
		p := l.point("")
		fmt.Printf("::notice title=timetravel::%s: the parts of a point are %d ms apart\n", driver, p.SpreadMs)
		return p, asked
	}
	apart := func(p travelPoint) time.Duration { return time.Duration(p.SpreadMs) * time.Millisecond }
	first, asked := take()
	time.Sleep(2 * time.Second)
	moment := time.Now().UTC().Truncate(time.Millisecond)
	time.Sleep(2 * time.Second)
	second, askedSecond := take()
	time.Sleep(time.Second)
	l.undisturbed("taking points")

	// Prepared and stopped: nobody noticed, nothing is left, and every point still works.
	l.wait("the archive to reach the moment", func() bool { return l.plan(map[string]any{"at": moment}).row("db").Source == "moment" })
	r := l.goes("back", map[string]any{"at": moment, "auto": false})
	l.until(r.ID, "ready")
	if ready := l.kept(); len(ready) <= len(l.used(l.id)) {
		l.Fatalf("a run that is ready has %v", ready)
	}
	l.owner.ok("POST", "/v1/time-travel/"+r.ID+"/abort", nil, nil)
	l.until(r.ID, "aborted")
	l.wait("its copies to be deleted", func() bool { return slices.Equal(l.kept(), l.used(l.id)) })
	l.undisturbed("a run that was stopped")

	// To a point: everything of the same moment. And as it was.
	r, history, was := l.back(driver+", to a point", map[string]any{"point": first.ID}, asked, apart(first))
	time.Sleep(time.Second)
	l.undo(driver+", undone", r, history, was)

	// To a moment between two points: the rows of exactly then, everything else of the point before it.
	l.back(driver+", to a moment", map[string]any{"at": moment}, asked, time.Hour)

	// A copy of what would be the future now, while this one goes on.
	want := l.promised(l.plan(map[string]any{"point": second.ID}), askedSecond)
	r = l.until(l.goes("copy", map[string]any{"point": second.ID, "name": "beside"}).ID, "done")
	l.settle(r.IntoEnvironmentID)
	l.has(driver+", a copy", r.IntoEnvironmentID, want, apart(second), history)
	l.undisturbed("a copy")
	l.mu.Lock()
	l.quit = true
	l.mu.Unlock()
	<-l.halted

	// When nothing needs the old volumes any more they go, and what was made from them stays.
	l.wait("the old volumes to be deleted", func() bool {
		var s struct{ Points []travelPoint }
		l.owner.ok("GET", l.env+"/time-travel", nil, &s)
		for _, p := range s.Points { // refused while the undo needs it
			l.owner.do("DELETE", l.env+"/time-travel/points/"+p.ID+"?confirm=true", nil, nil)
		}
		time.Sleep(time.Second)
		return slices.Equal(l.kept(), l.used(l.id, r.IntoEnvironmentID))
	})
	for _, env := range []string{l.id, r.IntoEnvironmentID} {
		if out, err := l.sql(env, "SELECT count(*) FROM t"); err != nil || out == "0" {
			l.Fatalf("%s: %q %v", env, out, err)
		}
	}
}
