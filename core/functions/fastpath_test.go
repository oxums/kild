package functions

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// fnEnv is a store with one environment holding function res_fn.
func fnEnv(t *testing.T) (context.Context, *Service, store.Store, *domain.Environment, func(rev int)) {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_t")
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	p := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	r := &domain.Resource{Kind: domain.KindFunction, Name: "fn"}
	if err := Put(r, Starter("fn", true, "", false, "")); err != nil {
		t.Fatal(err)
	}
	doc := domain.NewDocument()
	doc.Resources["res_fn"] = r
	e := &domain.Environment{ProjectID: p.ID, Name: "production"}
	if err := st.CreateEnvironment(ctx, e, doc); err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Config: cfg, Log: slog.New(slog.DiscardHandler)}
	st.AfterCommit(s.onCommit)
	deployRev := func(rev int) {
		rr := *r
		rr.Name = "fn-" + strconv.Itoa(rev)
		raw, _ := json.Marshal(deploy.Snapshot{Resource: &rr, ProjectID: p.ID})
		if err := st.CreateDeployment(ctx, &domain.Deployment{EnvironmentID: e.ID, ResourceID: "res_fn", Revision: int64(rev), State: domain.DeployActive, Snapshot: raw}); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, s, st, e, deployRev
}

// TestServingCache (D168): the serving deployment is read once and reused,
// a deploy on this server is seen at once (not after the TTL), and with
// deploys racing reads the newest always wins once they settle.
func TestServingCache(t *testing.T) {
	ctx, s, _, e, deployRev := fnEnv(t)
	if err := s.Config.Set(config.Ref{Scope: config.ScopeInstance}, SetServingCacheTTL.Key, 60_000, ""); err != nil {
		t.Fatal(err)
	}
	deployRev(1)
	d1, snap1, err := s.Serving(ctx, e.ID, "res_fn")
	if err != nil || snap1.Resource.Name != "fn-1" {
		t.Fatalf("first read: %v %v", snap1, err)
	}
	if d, _, _ := s.Serving(ctx, e.ID, "res_fn"); d != d1 {
		t.Error("a second read within the TTL went to the database")
	}
	deployRev(2)
	if _, snap, err := s.Serving(ctx, e.ID, "res_fn"); err != nil || snap.Resource.Name != "fn-2" {
		t.Fatalf("after a deploy: %v %v, want fn-2 at once", snap, err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := s.Serving(ctx, e.ID, "res_fn"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for rev := 3; rev <= 12; rev++ {
		deployRev(rev)
	}
	close(stop)
	wg.Wait()
	if _, snap, err := s.Serving(ctx, e.ID, "res_fn"); err != nil || snap.Resource.Name != "fn-12" {
		t.Fatalf("after racing deploys: %v %v, want fn-12", snap, err)
	}

	if err := s.Config.Set(config.Ref{Scope: config.ScopeInstance}, SetServingCacheTTL.Key, 0, ""); err != nil {
		t.Fatal(err)
	}
	a, _, _ := s.Serving(ctx, e.ID, "res_fn")
	if b, _, _ := s.Serving(ctx, e.ID, "res_fn"); a == b {
		t.Error("with the cache off, two reads shared one answer")
	}
}

// TestServingCacheStaleRead (D168): a read that began before a deploy was
// committed (its generation is older than the clear) is not stored.
func TestServingCacheStaleRead(t *testing.T) {
	var c servingCache
	_, gen, _ := c.get("e/f", time.Minute)
	c.clear() // a deploy committed while the read ran
	c.put("e/f", gen, servingEntry{at: time.Now()}, time.Minute)
	if _, _, ok := c.get("e/f", time.Minute); ok {
		t.Fatal("a read from before the deploy was kept")
	}
	_, gen, _ = c.get("e/f", time.Minute)
	c.put("e/f", gen, servingEntry{at: time.Now()}, time.Minute)
	if _, _, ok := c.get("e/f", time.Minute); !ok {
		t.Fatal("a current read was not kept")
	}
}

// failStore fails every record write, noting which.
type failStore struct {
	store.Store
	mu   sync.Mutex
	puts []string
}

func (f *failStore) PutRecord(_ context.Context, r *store.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, r.ID)
	return errors.New("disk full")
}

func (f *failStore) stored() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.puts...)
}

// TestRecordWriter (D168): records are stored after the answer, in order; a
// full queue stores them before the answer rather than dropping them; a
// failed write does not stop the writer; a flush waits for every queued one.
func TestRecordWriter(t *testing.T) {
	ctx, s, st, _, _ := fnEnv(t)
	fs := &failStore{Store: st}
	s.Store = fs
	s.recw.once.Do(func() { s.recw.ch = make(chan recordJob, 2) }) // a queue of 2 with its writer not started yet
	for i := range 3 {
		s.keep(ctx, &store.Record{Kind: RecordKind, ID: "inv_" + strconv.Itoa(i), ScopeID: "res_fn"}, false)
	}
	if got := fs.stored(); !slices.Equal(got, []string{"inv_2"}) || !s.recw.full.Load() {
		t.Fatalf("with the queue full: stored %v (full noted: %v), want inv_2 written inline", got, s.recw.full.Load())
	}
	go s.drain(s.recw.ch)
	s.keep(ctx, &store.Record{Kind: RecordKind, ID: "inv_test", ScopeID: "res_fn"}, true)
	s.FlushRecords(ctx)
	got := fs.stored()
	if len(got) != 4 || got[0] != "inv_2" || !slices.Contains(got, "inv_test") || slices.Index(got, "inv_0") > slices.Index(got, "inv_1") || slices.Index(got, "inv_0") < 0 {
		t.Fatalf("stored %v, want every record, inv_0 before inv_1", got)
	}
	if s.recw.full.Load() {
		t.Error("the queue drained but still counts as full")
	}
}
