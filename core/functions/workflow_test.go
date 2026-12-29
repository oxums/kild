package functions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/workflows"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// stepPost is a request for one step. It counts how often it was made, how
// often the runner had all of it, and how often Kild was told that it runs.
type stepPost struct {
	workflows.Post
	made, arrived, begun atomic.Int32
}

func newStepPost() *stepPost {
	p := &stepPost{Post: workflows.Post{What: "signup greet", Header: http.Header{"Webhook-Id": {"m1"}}, Timeout: 3 * time.Second, Doing: func(string) {}}}
	p.Open = func() (http.Header, *workflows.Body, error) {
		return http.Header{"Webhook-Signature": {fmt.Sprintf("v%d", p.made.Add(1))}}, workflows.NewBody([]byte(`{"n":1}`), func() { p.arrived.Add(1) }), nil
	}
	p.Begun = func() { p.begun.Add(1) }
	return p
}

func headersOf(r *functionv1.InvokeRequest, name string) (vs []string) {
	for _, h := range r.Request.Headers {
		if strings.EqualFold(h.Name, name) {
			vs = append(vs, h.Value)
		}
	}
	return vs
}

// TestWorkflowStep: a step reaches a function word for word and is recorded
// like every call. Only an answer that says the function never ran is told as
// "not reached", which costs a run no try.
func TestWorkflowStep(t *testing.T) {
	w := newWorld(t)
	d := w.deployment(function(&Spec{}), domain.DeployActive)
	snap := deploy.ReadSnapshot(d)
	var got *functionv1.InvokeRequest
	step := func(res *functionv1.InvokeResponse, err error) (*workflows.Raw, error) {
		w.r.invoke = func(_ context.Context, r *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
			got = r
			return res, err
		}
		return w.s.Workflow(w.ctx, d, &snap, newStepPost().Post, nil)
	}

	raw, err := step(&functionv1.InvokeResponse{Status: 206, Body: []byte(`{"ok":1}`), Headers: []*functionv1.Header{{Name: workflows.Mark, Value: "1"}}}, nil)
	if err != nil || raw.Status != 206 || string(raw.Body) != `{"ok":1}` || raw.Header.Get(workflows.Mark) != "1" {
		t.Fatalf("answered %+v, %v", raw, err)
	}
	signed := slices.Equal(headersOf(got, "webhook-id"), []string{"m1"}) && slices.Equal(headersOf(got, "webhook-signature"), []string{"v1"})
	if q := got.Request; q.Method != http.MethodPost || q.Path != workflows.Path || string(q.Body) != `{"n":1}` || got.TimeoutMs != 3000 || !signed {
		t.Fatalf("the function got %v", got)
	}
	var seen *Invocation
	w.eventually("it is recorded", func() bool {
		list, err := w.s.Invocations(w.ctx, fnID, store.Page{Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Items) > 0 {
			seen = list.Items[0]
		}
		return seen != nil
	})
	if seen.Trigger != TriggerWorkflow || seen.Detail != "signup greet" || seen.DeploymentID != d.ID || seen.Status != 206 {
		t.Errorf("recorded as %+v", seen)
	}

	var never *workflows.Unreached
	for _, code := range []connect.Code{connect.CodeUnavailable, connect.CodeNotFound, connect.CodeFailedPrecondition} {
		if _, err := step(nil, connect.NewError(code, errors.New("no runner"))); !errors.As(err, &never) {
			t.Errorf("%s: %v, want: not reached", code, err)
		}
	}
	// It may have run: the step is tried again, and that counts.
	for says, res := range map[string]*functionv1.InvokeResponse{
		"boom":                             {Status: 500, Error: "boom"},
		"after 3s. Whatever time the code": {Status: 504, Error: "Timed out after 3s"},
		"maxTimeoutMs":                     {Status: 504, Error: "Timed out after 3s"},
	} {
		if _, err := step(res, nil); err == nil || errors.As(err, &never) || !strings.Contains(err.Error(), says) {
			t.Errorf("%d: %v, want something with %q", res.Status, err, says)
		}
	}
	if _, err := step(nil, connect.NewError(connect.CodeInternal, errors.New("the runner broke"))); err == nil || errors.As(err, &never) {
		t.Errorf("a runner that broke in the middle: %v", err)
	}
	if raw, err := step(&functionv1.InvokeResponse{Status: 503, Error: "all slots are taken", RetryAfterMs: 1500}, nil); err != nil || raw.Status != 503 || raw.Header.Get("Retry-After") != "2" {
		t.Errorf("a full runner: %+v, %v", raw, err)
	}
}

// TestWorkflowRequestMadeLate: a request is made when the runner is about to get
// it, and again for a runner that had lost the function. One that is not wanted any
// more is no invocation. While the function runs, Kild knows that it has begun.
func TestWorkflowRequestMadeLate(t *testing.T) {
	w := newWorld(t)
	d := w.deployment(function(&Spec{Artifact: w.upload(fnID, "app")}), domain.DeployActive)
	w.put(d)
	snap := deploy.ReadSnapshot(d)
	done := &functionv1.InvokeResponse{Status: 206, Body: []byte(`{}`)}
	var got []*functionv1.InvokeRequest

	paused, p := errors.New("nothing to ask"), newStepPost()
	p.Open = func() (http.Header, *workflows.Body, error) { return nil, nil, paused }
	w.r.invoke = func(_ context.Context, r *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
		if got = append(got, r); len(got) == 1 {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("no such function"))
		}
		return done, nil
	}
	if _, err := w.s.Workflow(w.ctx, d, &snap, p.Post, nil); !errors.Is(err, paused) || len(got) != 0 {
		t.Fatalf("paused while it waited: %v, and the runner was asked %d times", err, len(got))
	}
	p = newStepPost()
	raw, err := w.s.Workflow(w.ctx, d, &snap, p.Post, nil)
	if err != nil || raw.Status != 206 || len(got) != 2 {
		t.Fatalf("a runner that lost the function: %+v, %v, asked %d times", raw, err, len(got))
	}
	for i, r := range got {
		if id, sig := headersOf(r, "webhook-id"), headersOf(r, "webhook-signature"); !slices.Equal(id, []string{"m1"}) || !slices.Equal(sig, []string{fmt.Sprintf("v%d", i+1)}) || string(r.Request.Body) != `{"n":1}` {
			t.Errorf("request %d has the ids %v, the signatures %v and the body %s", i+1, id, sig, r.Request.Body)
		}
	}

	mustSet(t, w.cfg, workflows.SetConnect.Key, 500)
	p = newStepPost()
	w.r.invoke = func(_ context.Context, r *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
		if time.Sleep(time.Duration(r.WaitMs) * time.Millisecond); r.WaitMs != 500 || p.arrived.Load() > 0 {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("it may begin until %d ms have passed, so a pause of the environment has to wait too", r.WaitMs))
		}
		for end := time.Now().Add(6 * time.Second); p.arrived.Load() == 0 || p.begun.Load() == 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				return nil, connect.NewError(connect.CodeInternal, errors.New("nobody was told"))
			}
		}
		return done, nil
	}
	if _, err := w.s.Workflow(w.ctx, d, &snap, p.Post, nil); err != nil {
		t.Errorf("while the function runs: it has the request %d times, it began %d times: %v", p.arrived.Load(), p.begun.Load(), err)
	}
	p = newStepPost()
	w.r.invoke = func(context.Context, *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("it is starting"))
	}
	if _, err := w.s.Workflow(w.ctx, d, &snap, p.Post, nil); !errors.As(err, new(*workflows.Unreached)) {
		t.Errorf("a runner that starts: %v", err)
	}
	if time.Sleep(1200 * time.Millisecond); p.begun.Load() != 0 {
		t.Error("a function that never ran has begun, because time went by")
	}
	var kept store.List[*Invocation]
	w.eventually("the three that were sent are recorded", func() bool {
		var err error
		if kept, err = w.s.Invocations(w.ctx, fnID, store.Page{Limit: 5}); err != nil {
			t.Fatal(err)
		}
		return len(kept.Items) >= 3
	})
	if len(kept.Items) != 3 || slices.ContainsFunc(kept.Items, func(i *Invocation) bool { return strings.Contains(i.Error, paused.Error()) }) {
		t.Errorf("recorded: %+v", kept.Items)
	}
}

// TestWorkflowWaitIsNotTheFunctionsTime: a request that waits before it is made, for memory or for the end of a pause, leaves
// the function all of its time.
func TestWorkflowWaitIsNotTheFunctionsTime(t *testing.T) {
	w := newWorld(t)
	d := w.deployment(function(&Spec{}), domain.DeployActive)
	snap := deploy.ReadSnapshot(d)
	var left time.Duration
	w.r.invoke = func(ctx context.Context, _ *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
		until, ok := ctx.Deadline()
		if left = time.Until(until); !ok {
			t.Error("a call without an end")
		}
		return &functionv1.InvokeResponse{Status: 206, Body: []byte(`{}`)}, nil
	}
	call := func(wait time.Duration) time.Duration {
		p := newStepPost()
		open := p.Open
		p.Open = func() (http.Header, *workflows.Body, error) { time.Sleep(wait); return open() }
		if _, err := w.s.Workflow(w.ctx, d, &snap, p.Post, nil); err != nil {
			t.Fatal(err)
		}
		return left
	}
	if at, after := call(0), call(time.Second); after < at-500*time.Millisecond {
		t.Errorf("the function has %s, and %s after a wait of a second", at, after)
	}
}

// TestWorkflowPathOfFunctions: nobody calls a function's workflows through
// Kild's gateway, its triggers or its test page, and only an isolate that has
// them turned on is told the key.
func TestWorkflowPathOfFunctions(t *testing.T) {
	for _, p := range []string{workflows.Path, "/.KILD//workflows/", ".kild/workflows"} {
		rec := httptest.NewRecorder()
		(&Service{}).ServeTrigger(rec, httptest.NewRequest(http.MethodPost, "http://fn.example.com/", nil), "env_1", "res_fn", HTTPCall{Path: p, OwnOrigin: true})
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	w := newWorld(t)
	w.s.WorkflowEnv = func(_, _, resID, depID string, r *domain.Resource) map[string]string {
		if r.Name != "fn" {
			return nil
		}
		return map[string]string{"KILD_WORKFLOW_KEY": resID + "/" + depID, "A": "Kild's"}
	}
	d := w.deployment(function(&Spec{Artifact: w.upload(fnID, "app")}), domain.DeployActive)
	w.put(d)
	if env := w.r.has(fnID).Env; env["KILD_WORKFLOW_KEY"] != fnID+"/"+d.ID || env["A"] != "Kild's" {
		t.Errorf("the function's variables are %v", env)
	}
}

// TestOldVersionsOnTheirRunner: an old version that is awake for its workflow
// runs is on the runner beside the one that serves, under an id of its own. It
// gets back there when the runner lost it, and leaves when it rests.
func TestOldVersionsOnTheirRunner(t *testing.T) {
	w := newDataWorld(t)
	told := map[string]string{} // deployment → the function it was told to be
	w.s.WorkflowEnv = func(_, _, resID, depID string, _ *domain.Resource) map[string]string {
		told[depID] = resID
		return nil
	}
	component := w.upload(fnID, "old")
	old := w.deployment(function(&Spec{Artifact: component}), domain.DeployActive)
	w.put(old)
	w.move(old, domain.DeployActive, domain.DeployDraining)
	now := w.deployment(function(&Spec{Artifact: w.upload(fnID, "new")}), domain.DeployActive)
	w.put(now)
	at := func(step string) *domain.Deployment {
		t.Helper()
		err := w.st.Tx(w.ctx, func(tx store.Tx) error {
			d, err := tx.GetDeployment(w.ctx, old.ID)
			if err != nil {
				return err
			}
			d.Step = step
			old = d
			return tx.UpdateDeploymentProgress(w.ctx, d)
		})
		if err != nil {
			t.Fatal(err)
		}
		return old
	}
	on := func() string {
		w.r.mu.Lock()
		defer w.r.mu.Unlock()
		var l []string
		for id, m := range w.r.fns {
			l = append(l, id+" is "+m.Version)
		}
		slices.Sort(l)
		return strings.Join(l, ", ")
	}
	own := fnID + "-" + old.ID
	serves, both := fnID+" is "+now.ID, fnID+" is "+now.ID+", "+own+" is "+old.ID
	for _, step := range []string{"overlap", "finishing", "held"} {
		at(step)
		if w.reconcile(); on() != serves {
			t.Errorf("%s: on the runner: %s", step, on())
		}
	}

	w.put(at("awake"))
	w.reconcile()
	if on() != both || told[old.ID] != fnID {
		t.Fatalf("awake: on the runner: %s, and it was told to be %q", on(), told[old.ID])
	}
	if m := w.r.has(own); m.TriggerToken != w.r.has(fnID).TriggerToken || !strings.HasPrefix(m.Artifact.Ref, artifactRepo(fnID)+"@") || m.Artifact.Digest != component.Digest {
		t.Errorf("it is another function there: %v", m.Artifact)
	}
	if a, b := w.r.token(own), w.r.token(fnID); a.GetToken() == "" || b.GetToken() == "" {
		t.Errorf("tokens for the data API: %v and %v", a, b)
	}
	var got []string
	w.r.invoke = func(_ context.Context, r *functionv1.InvokeRequest) (*functionv1.InvokeResponse, error) {
		got = append(got, r.FunctionId)
		return &functionv1.InvokeResponse{Status: 206, Body: []byte(`{}`)}, nil
	}
	for _, d := range []*domain.Deployment{old, now} {
		snap := deploy.ReadSnapshot(d)
		if _, err := w.s.Workflow(w.ctx, d, &snap, newStepPost().Post, nil); err != nil {
			t.Error(err)
		}
	}
	if !slices.Equal(got, []string{own, fnID}) {
		t.Errorf("asked were %v", got)
	}

	w.r.mu.Lock()
	clear(w.r.fns)
	w.r.mu.Unlock()
	if w.reconcile(); on() != both {
		t.Errorf("after the runner lost everything it has: %s", on())
	}
	at("held")
	if w.reconcile(); on() != serves {
		t.Errorf("at rest: on the runner: %s", on())
	}
	w.put(at("awake"))
	w.move(old, domain.DeployDraining, domain.DeployRemoved)
	if w.reconcile(); on() != serves {
		t.Errorf("after its end: on the runner: %s", on())
	}
}
