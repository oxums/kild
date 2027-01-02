package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

// oneByOne is a builder with a slot for one build. Like the real ones it keeps
// what it was asked for while nobody listens, and it ends a build when it is told.
type oneByOne struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	mu    sync.Mutex
	queue []string // the first is the one that is built
	built []string
	ends  int // how many more may end
	life  int // which start of the builder this is
	open  int // how many listen
}

func (q *oneByOne) Build(ctx context.Context, r *connect.Request[builderv1.BuildRequest], s *connect.ServerStream[builderv1.BuildResponse]) error {
	id, said := r.Msg.BuildId, 0
	q.mu.Lock()
	life := q.life
	q.open++
	defer func() { q.mu.Lock(); q.open--; q.mu.Unlock() }()
	if !slices.Contains(q.queue, id) {
		q.queue = append(q.queue, id)
	}
	q.mu.Unlock()
	for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
		q.mu.Lock()
		at, over := slices.Index(q.queue, id), q.life != life
		end := !over && at == 0 && q.ends > 0
		if end {
			q.ends--
			q.queue, q.built = q.queue[1:], append(q.built, id)
		}
		q.mu.Unlock()
		switch {
		case over:
			return connect.NewError(connect.CodeUnavailable, errors.New("the builder stops"))
		case end:
			return s.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: &builderv1.BuildResult{ImageRef: r.Msg.ImageRef, Digest: "sha256:" + strings.Repeat("1", 64)}}})
		case at < 0:
			return connect.NewError(connect.CodeCanceled, errors.New("cancelled"))
		case at != said:
			said = at
			if err := s.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Waiting{Waiting: &builderv1.Waiting{Place: uint32(at)}}}); err != nil { //nolint:gosec // a handful
				return err
			}
		}
	}
	return ctx.Err()
}

func (q *oneByOne) Cancel(_ context.Context, r *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.queue = slices.DeleteFunc(q.queue, func(id string) bool { return id == r.Msg.BuildId })
	return connect.NewResponse(&builderv1.CancelResponse{}), nil
}

func (q *oneByOne) end(n int) { q.mu.Lock(); q.ends += n; q.mu.Unlock() }

// restart ends every build there is, as the stop of a builder does.
func (q *oneByOne) restart() { q.mu.Lock(); q.life++; q.queue = nil; q.mu.Unlock() }

func (q *oneByOne) has(ds ...*domain.Deployment) func() bool {
	return func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return slices.EqualFunc(q.queue, ds, func(id string, d *domain.Deployment) bool { return id == d.ID })
	}
}

// builtBy is the world with another builder.
type builtBy struct {
	*spy
	c builderv1connect.BuilderServiceClient
}

func (b builtBy) Builder(string) (builderv1connect.BuilderServiceClient, error) { return b.c, nil }

func (w *world) oneByOne() (*oneByOne, builtBy) {
	q, mux := &oneByOne{}, http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(q))
	srv := httptest.NewServer(mux)
	w.t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() }) // a build's stream stays open
	return q, builtBy{w.spy, builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL)}
}

// service deploys one more service.
func (w *world) service(name, source string) *domain.Deployment {
	w.t.Helper()
	id := domain.NewID("res")
	w.doc.Resources[id] = &domain.Resource{Kind: domain.KindService, Name: name, Hostname: name, Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"},
		Spec: json.RawMessage(`{"source":` + source + `,"config":{"replicas":1}}`)}
	var d *domain.Deployment
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		d, err = w.engine().Create(w.ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: id, Title: name})
		return err
	}))
	return d
}

func (w *world) inQueue(d *domain.Deployment) func() bool {
	return func() bool {
		d, err := w.st.GetDeployment(w.ctx, d.ID)
		must(w.t, err)
		on := deploy.ReadSnapshot(d).BuiltOn
		return on != nil && on.Wait != ""
	}
}

// Builds that wait for each other take no worker, so with one worker for more of
// them everything else goes on. A cancel in the middle and a restart of the server
// leave the rest in their order, and nothing is built twice.
func TestBuildsWaitWithoutAWorker(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("jobs.workers", 1)
	q, comps := w.oneByOne()
	w.bootWith(comps, nil)
	const repo = `{"repo":"github.com/acme/web","branch":"main"}`
	a := w.service("a", repo)
	w.eventually("the first is built", q.has(a))
	b := w.service("b", repo)
	w.eventually("the second waits", q.has(a, b))
	c := w.service("c", repo)
	w.eventually("the third waits", q.has(a, b, c))
	w.eventually("their pages say so", func() bool { return !w.inQueue(a)() && w.inQueue(b)() && w.inQueue(c)() })
	w.waitState(w.service("other", `{"image":"alpine"}`).ID, domain.DeployActive, 15*time.Second)

	_, err := w.engine().Abort(w.ctx, w.waitState(b.ID, domain.DeployBuilding, time.Second), "somebody")
	must(t, err)
	w.eventually("the cancelled one left the queue", q.has(a, c))

	w.kill()
	w.eventually("the builder knows that nobody listens", func() bool { q.mu.Lock(); defer q.mu.Unlock(); return q.open == 0 }) // or the end of a build goes to the server that is gone
	if !q.has(a, c)() {
		t.Fatal("a stop of the server changed the queue")
	}
	w.bootWith(comps, nil)
	q.end(1)
	w.waitState(a.ID, domain.DeployActive, 15*time.Second)
	w.eventually("the third is built and says no more that it waits", func() bool { return q.has(c)() && !w.inQueue(c)() })
	q.end(1)
	w.waitState(c.ID, domain.DeployActive, 15*time.Second)
	w.waitState(b.ID, domain.DeployCancelled, time.Second)
	q.mu.Lock()
	defer q.mu.Unlock()
	if !slices.Equal(q.built, []string{a.ID, c.ID}) {
		t.Errorf("built %v, want each of %s and %s once", q.built, a.ID, c.ID)
	}
}

// The builder restarts while a build has waited longer than Kild tries again for:
// it goes on, and its page no longer says that it waits.
func TestBuilderRestartsUnderAWait(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.component.retry_interval", 100)
	w.set("deploy.component.retry_budget", 1000)
	q, comps := w.oneByOne()
	q.queue = []string{"somebody's"}
	w.bootWith(comps, nil)
	d := w.deploy("v1")
	w.eventually("it waits", w.inQueue(d))
	time.Sleep(1200 * time.Millisecond)
	q.restart()
	w.eventually("it is built, and no longer waits", func() bool { return q.has(d)() && !w.inQueue(d)() })
	q.end(1)
	w.waitState(d.ID, domain.DeployActive, 15*time.Second)
}
