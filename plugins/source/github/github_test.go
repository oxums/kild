package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

const vectorSecret = "It's a Secret to Everybody"

func testConfig(t *testing.T, f *fakeGH, extra map[string]any) json.RawMessage {
	_, p := key(t)
	c := map[string]any{"apiUrl": f.srv.URL, "webUrl": "https://github.test", "appId": f.appID, "appSlug": "kild-test",
		"privateKey": p, "webhookSecret": vectorSecret}
	for k, v := range extra {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return b
}

func newTestSource(t *testing.T, f *fakeGH, extra map[string]any) *source {
	t.Helper()
	s, err := newSource(&sdk.Env{Logger: sdk.NewLogger(io.Discard, "error")})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.configure(testConfig(t, f, extra)); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	f := newFakeGH(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "source", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: testConfig(t, f, nil)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestSignatureVector(t *testing.T) {
	// https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries#testing-the-webhook-payload-validation
	want := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if got := signature(vectorSecret, []byte("Hello, World!")); got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}

func hook(s *source, event string, body string, sig string) (*sourcev1.ParseWebhookResponse, error) {
	h := map[string]string{"X-GitHub-Event": event, "x-github-delivery": "d-1"}
	if sig != "" {
		h["x-hub-signature-256"] = sig
	}
	res, err := s.ParseWebhook(context.Background(), connect.NewRequest(&sourcev1.ParseWebhookRequest{Headers: h, Body: []byte(body)}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func TestWebhookSignatureGate(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	body := `{"zen":"Keep it logically awesome."}`
	if res, err := hook(s, "ping", body, signature(vectorSecret, []byte(body))); err != nil || len(res.Events) != 0 {
		t.Fatalf("signed ping: %v %v", res, err)
	}
	for name, sig := range map[string]string{"missing": "", "wrong": "sha256=00", "other secret": signature("nope", []byte(body))} {
		if _, err := hook(s, "ping", body, sig); connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "Fix") && !strings.Contains(err.Error(), "set") {
			t.Errorf("%s signature: %v, want unauthenticated with a fix", name, err)
		}
	}
	s2 := newTestSource(t, f, map[string]any{"webhookSecret": ""})
	if _, err := hook(s2, "ping", body, signature(vectorSecret, []byte(body))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("no secret configured: %v, want failed precondition", err)
	}
}

func TestWebhookEvents(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	E := sourcev1.EventType_EVENT_TYPE_PUSH
	cases := []struct {
		name, event, body string
		want              *sourcev1.SourceEvent // nil: no events
	}{
		{"push", "push", `{"ref":"refs/heads/main","before":"b1","after":"a1","created":false,"deleted":false,"forced":true,
			"head_commit":{"message":"Fix it","author":{"name":"Ada L","username":"ada"}},"repository":{"full_name":"acme/web"},"sender":{"login":"ada"}}`,
			&sourcev1.SourceEvent{Type: E, Repository: "acme/web", Ref: "refs/heads/main", Commit: "a1", Before: "b1", Message: "Fix it", Author: "ada", Forced: true, DeliveryId: "d-1"}},
		{"new tag", "push", `{"ref":"refs/tags/v1","before":"0000000000000000000000000000000000000000","after":"a2","created":true,"repository":{"full_name":"acme/web"},"sender":{"login":"bob"}}`,
			&sourcev1.SourceEvent{Type: E, Repository: "acme/web", Ref: "refs/tags/v1", Commit: "a2", Before: "0000000000000000000000000000000000000000", Author: "bob", Created: true, DeliveryId: "d-1"}},
		{"branch deleted", "push", `{"ref":"refs/heads/old","before":"b3","after":"0000000000000000000000000000000000000000","deleted":true,"repository":{"full_name":"acme/web"},"sender":{"login":"bob"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_REF_DELETED, Repository: "acme/web", Ref: "refs/heads/old", Before: "b3", Author: "bob", DeliveryId: "d-1"}},
		{"pr opened from fork", "pull_request", `{"action":"opened","number":7,"pull_request":{"title":"Add x","user":{"login":"eve"},
			"head":{"ref":"feature","sha":"h7","repo":{"full_name":"eve/web"}},"base":{"repo":{"full_name":"acme/web"}}},"repository":{"full_name":"acme/web"},"sender":{"login":"eve"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PR_OPENED, Repository: "acme/web", Ref: "feature", Commit: "h7", PrNumber: 7, PrFromFork: true, Message: "Add x", Author: "eve", DeliveryId: "d-1"}},
		{"pr synchronize", "pull_request", `{"action":"synchronize","number":8,"before":"o8","after":"h8","pull_request":{"title":"T","user":{"login":"ada"},
			"head":{"ref":"f","sha":"h8","repo":{"full_name":"acme/web"}},"base":{"repo":{"full_name":"acme/web"}}},"repository":{"full_name":"acme/web"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PR_UPDATED, Repository: "acme/web", Ref: "f", Commit: "h8", Before: "o8", PrNumber: 8, Message: "T", Author: "ada", DeliveryId: "d-1"}},
		{"pr closed, fork deleted", "pull_request", `{"action":"closed","number":9,"pull_request":{"title":"T","user":{"login":"ada"},
			"head":{"ref":"f","sha":"h9","repo":null},"base":{"repo":{"full_name":"acme/web"}}},"repository":{"full_name":"acme/web"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PR_CLOSED, Repository: "acme/web", Ref: "f", Commit: "h9", PrNumber: 9, PrFromFork: true, Message: "T", Author: "ada", DeliveryId: "d-1"}},
		{"pr labeled", "pull_request", `{"action":"labeled","number":9,"pull_request":{"head":{},"base":{}},"repository":{"full_name":"acme/web"}}`, nil},
		{"check suite failed", "check_suite", `{"action":"completed","check_suite":{"head_sha":"c1","head_branch":"main","status":"completed","conclusion":"failure"},"repository":{"full_name":"acme/web"},"sender":{"login":"x"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_CI_FINISHED, Repository: "acme/web", Ref: "refs/heads/main", Commit: "c1", CiState: sourcev1.CIState_CI_STATE_FAILURE, Author: "x", DeliveryId: "d-1"}},
		{"check suite requested", "check_suite", `{"action":"requested","check_suite":{"head_sha":"c1"},"repository":{"full_name":"acme/web"}}`, nil},
		{"workflow run ok", "workflow_run", `{"action":"completed","workflow_run":{"head_sha":"c2","head_branch":"dev","status":"completed","conclusion":"success"},"repository":{"full_name":"acme/web"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_CI_FINISHED, Repository: "acme/web", Ref: "refs/heads/dev", Commit: "c2", CiState: sourcev1.CIState_CI_STATE_SUCCESS, DeliveryId: "d-1"}},
		{"status error", "status", `{"sha":"c3","state":"error","context":"ci/jenkins","repository":{"full_name":"acme/web"}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_CI_FINISHED, Repository: "acme/web", Commit: "c3", CiState: sourcev1.CIState_CI_STATE_FAILURE, DeliveryId: "d-1"}},
		{"status pending", "status", `{"sha":"c3","state":"pending","context":"ci/jenkins","repository":{"full_name":"acme/web"}}`, nil},
		{"own status echo", "status", `{"sha":"c3","state":"success","context":"kild/production","repository":{"full_name":"acme/web"}}`, nil},
		{"star", "star", `{"action":"created"}`, nil},
		{"installation change", "installation_repositories", `{"action":"added"}`, nil},
		{"permissions accepted", "installation", `{"action":"new_permissions_accepted","installation":{"id":1}}`,
			&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_ACCESS_CHANGED, DeliveryId: "d-1"}},
	}
	for _, c := range cases {
		res, err := hook(s, c.event, c.body, signature(vectorSecret, []byte(c.body)))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.want == nil {
			if len(res.Events) != 0 {
				t.Errorf("%s: got %v, want no events", c.name, res.Events)
			}
			continue
		}
		if len(res.Events) != 1 {
			t.Errorf("%s: got %d events", c.name, len(res.Events))
			continue
		}
		got, _ := json.Marshal(res.Events[0])
		want, _ := json.Marshal(c.want)
		if string(got) != string(want) {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, want)
		}
	}
	if _, err := hook(s, "push", "{", signature(vectorSecret, []byte("{"))); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("bad JSON: %v", err)
	}
}

func TestAggregateCI(t *testing.T) {
	const (
		N = sourcev1.CIState_CI_STATE_NONE
		P = sourcev1.CIState_CI_STATE_PENDING
		S = sourcev1.CIState_CI_STATE_SUCCESS
		F = sourcev1.CIState_CI_STATE_FAILURE
	)
	run := func(name, status, conclusion, app string) ghCheckRun {
		r := ghCheckRun{Name: name, Status: status, Conclusion: conclusion, HTMLURL: "https://x/" + name}
		r.App.Slug = app
		return r
	}
	st := func(ctx, state string) ghStatus { return ghStatus{Context: ctx, State: state} }
	cases := []struct {
		name     string
		runs     []ghCheckRun
		statuses []ghStatus
		f        ciFilter
		want     sourcev1.CIState
		checks   int
	}{
		{"nothing", nil, nil, ciFilter{}, N, 0},
		{"all green", []ghCheckRun{run("build", "completed", "success", "github-actions")}, []ghStatus{st("ci/x", "success")}, ciFilter{}, S, 2},
		{"queued", []ghCheckRun{run("build", "queued", "", "github-actions"), run("lint", "completed", "success", "x")}, nil, ciFilter{}, P, 2},
		{"failure beats pending", []ghCheckRun{run("build", "in_progress", "", "a"), run("test", "completed", "timed_out", "a")}, nil, ciFilter{}, F, 2},
		{"status error", nil, []ghStatus{st("ci/x", "error")}, ciFilter{}, F, 1},
		{"status pending", nil, []ghStatus{st("ci/x", "pending")}, ciFilter{}, P, 1},
		{"skipped and neutral never block", []ghCheckRun{run("a", "completed", "skipped", "x"), run("b", "completed", "neutral", "x"), run("c", "completed", "success", "x")}, nil, ciFilter{}, S, 3},
		{"only skipped", []ghCheckRun{run("a", "completed", "skipped", "x")}, nil, ciFilter{}, N, 1},
		{"actions only drops others", []ghCheckRun{run("build", "completed", "success", "github-actions"), run("ext", "completed", "failure", "circleci")},
			[]ghStatus{st("ci/x", "failure")}, ciFilter{actionsOnly: true, actionsSlug: "github-actions"}, S, 1},
		{"only named", []ghCheckRun{run("build", "completed", "success", "a"), run("flaky", "completed", "failure", "a")}, nil, ciFilter{only: []string{"build"}}, S, 1},
		{"named not reported yet", []ghCheckRun{run("build", "completed", "success", "a")}, nil, ciFilter{only: []string{"build", "e2e"}}, P, 2},
		{"own statuses ignored", nil, []ghStatus{st("kild/production", "pending"), st("kild", "pending")}, ciFilter{ownContext: "kild"}, N, 0},
		{"action_required fails", []ghCheckRun{run("a", "completed", "action_required", "x")}, nil, ciFilter{}, F, 1},
	}
	for _, c := range cases {
		if c.f.ownContext == "" {
			c.f.ownContext = "kild"
		}
		got, checks := aggregateCI(c.runs, c.statuses, c.f)
		if got != c.want || len(checks) != c.checks {
			t.Errorf("%s: %v with %d checks, want %v with %d", c.name, got, len(checks), c.want, c.checks)
		}
	}
}

func TestGetCIStateAgainstFake(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, map[string]any{"perPage": 1}) // forces pagination
	f.checkRuns["c1"] = []map[string]any{
		{"name": "build", "status": "completed", "conclusion": "success", "html_url": "https://github.test/run/1", "app": map[string]any{"slug": "github-actions"}},
		{"name": "test", "status": "in_progress", "conclusion": nil, "html_url": "https://github.test/run/2", "app": map[string]any{"slug": "github-actions"}},
	}
	f.statuses["c1"] = []map[string]any{{"context": "kild/production", "state": "pending"}, {"context": "ci/ext", "state": "success", "target_url": "https://ci.test/1"}}
	res, err := s.GetCIState(context.Background(), connect.NewRequest(&sourcev1.GetCIStateRequest{Repository: "acme/web", Commit: "c1"}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.State != sourcev1.CIState_CI_STATE_PENDING || len(res.Msg.Checks) != 3 || res.Msg.Checks[2].Url != "https://ci.test/1" {
		t.Fatalf("got %v", res.Msg)
	}
	res, err = s.GetCIState(context.Background(), connect.NewRequest(&sourcev1.GetCIStateRequest{Repository: "acme/web", Commit: "c1", OnlyChecks: []string{"build"}}))
	if err != nil || res.Msg.State != sourcev1.CIState_CI_STATE_SUCCESS {
		t.Fatalf("only build: %v %v", res, err)
	}
	res, err = s.GetCIState(context.Background(), connect.NewRequest(&sourcev1.GetCIStateRequest{Repository: "acme/web", Commit: "none"}))
	if err != nil || res.Msg.State != sourcev1.CIState_CI_STATE_NONE {
		t.Fatalf("no CI: %v %v", res, err)
	}
}

func poll(t *testing.T, s *source, cursor []byte, refs ...string) *sourcev1.PollResponse {
	t.Helper()
	res, err := s.Poll(context.Background(), connect.NewRequest(&sourcev1.PollRequest{Repository: "acme/web", Refs: refs, Cursor: cursor}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func TestPoll(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	r := f.repos["acme/web"]

	first := poll(t, s, nil)
	if len(first.Events) != 0 || len(first.Cursor) == 0 {
		t.Fatalf("first poll: %v", first)
	}
	same := poll(t, s, first.Cursor)
	if len(same.Events) != 0 || f.notModified != 2 { // repo + ref both 304
		t.Fatalf("unchanged poll: events %v, 304s %d", same.Events, f.notModified)
	}
	old := r.refs["heads/main"]
	r.refs["heads/main"] = "aaaa000000000000000000000000000000000002"
	pushed := poll(t, s, same.Cursor)
	if len(pushed.Events) != 1 {
		t.Fatalf("after push: %v", pushed.Events)
	}
	ev := pushed.Events[0]
	if ev.Type != sourcev1.EventType_EVENT_TYPE_PUSH || ev.Ref != "refs/heads/main" || ev.Before != old || ev.Commit != r.refs["heads/main"] ||
		ev.Message != "Polled change" || ev.Author != "ada" || ev.DeliveryId != "" {
		t.Fatalf("push event: %v", ev)
	}

	// An explicit branch list: record, delete, recreate.
	r.refs["heads/feature"] = "f1"
	c := poll(t, s, pushed.Cursor, "refs/heads/feature", "main").Cursor
	delete(r.refs, "heads/feature")
	del := poll(t, s, c, "refs/heads/feature", "main")
	if len(del.Events) != 1 || del.Events[0].Type != sourcev1.EventType_EVENT_TYPE_REF_DELETED || del.Events[0].Before != "f1" {
		t.Fatalf("deleted: %v", del.Events)
	}
	if again := poll(t, s, del.Cursor, "refs/heads/feature", "main"); len(again.Events) != 0 {
		t.Fatalf("deleted twice: %v", again.Events)
	}
	r.refs["heads/feature"] = "f2"
	back := poll(t, s, del.Cursor, "refs/heads/feature")
	if len(back.Events) != 1 || !back.Events[0].Created || back.Events[0].Commit != "f2" {
		t.Fatalf("recreated: %v", back.Events)
	}

	// Annotated tags resolve to their commit.
	f.tagObjects["tagobj"] = "commit9"
	r.refs["tags/v1"] = "tagobj"
	tc := poll(t, s, nil, "refs/tags/v1").Cursor
	var cur pollCursor
	_ = json.Unmarshal(tc, &cur)
	if cur.Refs["refs/tags/v1"].SHA != "commit9" {
		t.Fatalf("annotated tag: %+v", cur)
	}

	// A garbage cursor starts over quietly.
	if res := poll(t, s, []byte("not json")); len(res.Events) != 0 {
		t.Fatalf("garbage cursor: %v", res.Events)
	}
}

func TestTokenCaching(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	ctx := context.Background()
	list := func() {
		if _, err := s.ListChangedFiles(ctx, connect.NewRequest(&sourcev1.ListChangedFilesRequest{Repository: "acme/web", Base: "a", Head: "b"})); err != nil {
			t.Fatal(err)
		}
	}
	list()
	list()
	if f.mints != 1 {
		t.Fatalf("mints = %d, want 1 (cached)", f.mints)
	}
	// Tokens inside the refresh margin are renewed.
	f.tokenTTL = time.Minute
	s.st().forgetInstallations()
	list()
	list()
	if f.mints != 3 {
		t.Fatalf("mints = %d, want 3 (renewed inside the margin)", f.mints)
	}
	// A token GitHub revoked early (401) is replaced once.
	f.tokenTTL = time.Hour
	list()
	f.mu.Lock()
	clear(f.tokens)
	f.mu.Unlock()
	list()
	if f.mints != 5 {
		t.Fatalf("mints = %d, want 5 (a revoked token is replaced once)", f.mints)
	}
	// Clone credentials are always fresh and scoped to one repository.
	before := f.mints
	cc, err := s.IssueCloneCredentials(ctx, connect.NewRequest(&sourcev1.IssueCloneCredentialsRequest{Repository: "https://github.com/acme/web.git"}))
	if err != nil {
		t.Fatal(err)
	}
	if f.mints != before+1 || cc.Msg.Username != "x-access-token" || cc.Msg.CloneUrl != "https://github.test/acme/web.git" || cc.Msg.ExpiresAtMs <= time.Now().UnixMilli() {
		t.Fatalf("clone credentials: %v (mints %d)", cc.Msg, f.mints)
	}
	if ti := f.tokens[cc.Msg.Password]; len(ti.repos) != 1 || ti.repos[0] != "web" {
		t.Fatalf("clone token scope: %+v", ti)
	}
}

func TestReportStatus(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	ctx := context.Background()
	report := func(r *sourcev1.ReportStatusRequest) string {
		t.Helper()
		res, err := s.ReportStatus(ctx, connect.NewRequest(r))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Id
	}
	long := strings.Repeat("x", 200)
	st := &sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: "c1", Kind: sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS, State: "pending", Environment: "production", Description: long, Url: "https://kild.test/d/1"}
	a := report(st)
	st.State = "success"
	if b := report(st); a == "" || a != b {
		t.Fatalf("status ids %q %q", a, b)
	}
	if p := f.posted[0]; p["context"] != "kild/production" || len([]rune(p["description"].(string))) != 140 || p["target_url"] != "https://kild.test/d/1" {
		t.Fatalf("posted status %v", p)
	}

	dep := &sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: "c1", Kind: sourcev1.ReportKind_REPORT_KIND_DEPLOYMENT, State: "in_progress", Environment: "production", Url: "https://web.test"}
	d1 := report(dep)
	dep.State = "success"
	if d2 := report(dep); d1 != d2 || len(f.deployments) != 1 || len(f.depStatuses[d1]) != 2 {
		t.Fatalf("deployments %q %q, %d created, statuses %v", d1, d2, len(f.deployments), f.depStatuses)
	}

	// Someone quoting our marker is not our comment.
	f.comments["acme/web#7"] = []map[string]any{{"id": int64(5), "body": commentMarker + " quoted", "user": map[string]any{"login": "mallory"}}}
	pr := &sourcev1.ReportStatusRequest{Repository: "acme/web", Kind: sourcev1.ReportKind_REPORT_KIND_PR_COMMENT, PrNumber: 7, Body: "Preview: building"}
	c1 := report(pr)
	pr.Body = "Preview: https://pr-7.test"
	if c2 := report(pr); c1 != c2 || c1 == "5" || len(f.comments["acme/web#7"]) != 2 {
		t.Fatalf("comment ids %q %q, comments %v", c1, c2, f.comments)
	}
	if body := f.comments["acme/web#7"][1]["body"].(string); !strings.HasSuffix(body, "https://pr-7.test") || !strings.HasPrefix(body, commentMarker) {
		t.Fatalf("comment body %q", body)
	}

	if _, err := s.ReportStatus(ctx, connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: "c", Kind: sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS, State: "weird"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad state: %v", err)
	}
}

func TestPermissionAndRateLimitErrors(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	ctx := context.Background()
	st := &sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: "c1", Kind: sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS, State: "pending", Environment: "prod"}
	f.forbid = "/statuses/"
	_, err := s.ReportStatus(ctx, connect.NewRequest(st))
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), `"statuses=write"`) ||
		!strings.Contains(err.Error(), "https://github.test/settings/apps/kild-test/permissions") || !strings.Contains(err.Error(), "ABCD:1234") {
		t.Fatalf("403: %v", err)
	}
	f.forbid = ""

	f.rateLimit = "403"
	_, err = s.ReportStatus(ctx, connect.NewRequest(st))
	if connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "resets at") {
		t.Fatalf("primary rate limit: %v", err)
	}
	f.rateLimit = "429"
	_, err = s.ReportStatus(ctx, connect.NewRequest(st))
	if connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), "in 30s") {
		t.Fatalf("secondary rate limit: %v", err)
	}
	f.rateLimit = ""

	f.suspended[1] = true
	s.st().forgetInstallations()
	if _, err = s.ReportStatus(ctx, connect.NewRequest(st)); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("suspended: %v", err)
	}
	f.suspended[1] = false

	// A wrong key is a 401 that names the settings page.
	other := newTestSource(t, f, map[string]any{"appId": "999"})
	if _, err = other.ListRepositories(ctx, connect.NewRequest(&sourcev1.ListRepositoriesRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "settings/apps/kild-test") {
		t.Fatalf("401: %v", err)
	}
}

func TestValidateAndList(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, map[string]any{"perPage": 1})
	ctx := context.Background()
	val := func(repo, ref string) *componentv1.Diagnostics {
		res, err := s.Validate(ctx, connect.NewRequest(&sourcev1.ValidateRequest{Repository: repo, Ref: ref}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Diagnostics
	}
	if d := val("git@github.com:acme/web.git", "main"); len(d.Errors)+len(d.Warnings) != 0 {
		t.Fatalf("good repo: %v", d)
	}
	if d := val("acme/web", ""); len(d.Warnings) != 1 || d.Warnings[0].Path != "/ref" || !strings.Contains(d.Warnings[0].Message, "main") {
		t.Fatalf("empty ref: %v", d)
	}
	if d := val("acme/web", "refs/heads/nope"); len(d.Errors) != 1 || d.Errors[0].Path != "/ref" {
		t.Fatalf("missing branch: %v", d)
	}
	if d := val("acme/missing", "main"); len(d.Errors) != 1 || d.Errors[0].Path != "/repository" || !strings.Contains(d.Errors[0].Message, "https://github.test/apps/kild-test/installations/new") {
		t.Fatalf("not installed: %v", d)
	}
	if d := val("https://git.example.com/acme/web", ""); len(d.Errors) != 1 || d.Errors[0].Code != "format" {
		t.Fatalf("another host: %v", d)
	}
	if d := val("https://github.test/acme/web.git", "main"); len(d.Errors) != 0 {
		t.Fatalf("its own URL: %v", d)
	}
	if d := val("not a repo", ""); len(d.Errors) != 1 || d.Errors[0].Code != "format" {
		t.Fatalf("garbage: %v", d)
	}

	res, err := s.ListRepositories(ctx, connect.NewRequest(&sourcev1.ListRepositoriesRequest{}))
	if err != nil || len(res.Msg.Repositories) != 3 {
		t.Fatalf("list all: %v %v", res, err)
	}
	res, err = s.ListRepositories(ctx, connect.NewRequest(&sourcev1.ListRepositoriesRequest{Query: "LIB"}))
	if err != nil || len(res.Msg.Repositories) != 1 || res.Msg.Repositories[0].FullName != "other/lib" || !res.Msg.Repositories[0].Private {
		t.Fatalf("query: %v %v", res, err)
	}
	res, err = s.ListRepositories(ctx, connect.NewRequest(&sourcev1.ListRepositoriesRequest{Limit: 2}))
	if err != nil || len(res.Msg.Repositories) != 2 {
		t.Fatalf("limit: %v %v", res, err)
	}
}

func TestChangedFiles(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, map[string]any{"maxChangedFiles": 5})
	ctx := context.Background()
	get := func(base, head string) *sourcev1.ListChangedFilesResponse {
		res, err := s.ListChangedFiles(ctx, connect.NewRequest(&sourcev1.ListChangedFilesRequest{Repository: "acme/web", Base: base, Head: head}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	if r := get("a", "renamed"); strings.Join(r.Paths, ",") != "new/name.go,old/name.go" || r.Truncated {
		t.Fatalf("renames: %v", r)
	}
	if r := get("a", "big"); len(r.Paths) != 5 || !r.Truncated {
		t.Fatalf("big: %d %v", len(r.Paths), r.Truncated)
	}
	if r := get("a", "a"); len(r.Paths) != 0 {
		t.Fatalf("same: %v", r)
	}
}

func TestParseRepo(t *testing.T) {
	ok := map[string]string{
		"acme/web": "acme/web", "github.com/acme/web": "acme/web", "https://github.com/acme/web": "acme/web", "https://github.com/acme/web.git": "acme/web",
		"git@github.com:acme/web.git": "acme/web", "ssh://git@github.com/acme/web.git": "acme/web", " acme/web.js/ ": "acme/web.js",
		"https://ghe.example.com/team/svc.git": "team/svc",
	}
	for in, want := range ok {
		r, err := parseRepo(in)
		if err != nil || r.full() != want {
			t.Errorf("parseRepo(%q) = %q, %v; want %q", in, r.full(), err, want)
		}
	}
	for _, in := range []string{"", "web", "a/b/c/d", "-x/web", "acme/..", "acme/we b"} {
		if _, err := parseRepo(in); err == nil {
			t.Errorf("parseRepo(%q) accepted", in)
		}
	}
}

func TestManifest(t *testing.T) {
	b, err := Manifest(ManifestOptions{Name: "Kild acme", HomepageURL: "https://kild.acme.test", WebhookURL: "https://hooks.acme.test/webhooks/g/github",
		RedirectURL: "https://kild.acme.test/setup/github/callback", SetupURL: "https://kild.acme.test/setup/github/installed",
		CallbackURLs: []string{"https://kild.acme.test/v1/sso/github/callback", "https://tunnel.acme.test/v1/sso/github/callback"}})
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Name        string            `json:"name"`
		URL         string            `json:"url"`
		Redirect    string            `json:"redirect_url"`
		Public      bool              `json:"public"`
		Hook        map[string]any    `json:"hook_attributes"`
		Perms       map[string]string `json:"default_permissions"`
		Events      []string          `json:"default_events"`
		SetupURL    string            `json:"setup_url"`
		SetupUpdate bool              `json:"setup_on_update"`
		Callbacks   []string          `json:"callback_urls"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "Kild acme" || m.Hook["url"] != "https://hooks.acme.test/webhooks/g/github" || m.Perms["statuses"] != "write" || m.Perms["contents"] != "write" ||
		m.Perms["actions"] != "read" || len(m.Perms) != 8 || m.Perms["packages"] != "read" || m.Perms["email_addresses"] != "" || strings.Join(m.Events, ",") != "push,pull_request,check_suite,check_run,status,workflow_run" || !m.SetupUpdate ||
		len(m.Callbacks) != 2 || m.Callbacks[1] != "https://tunnel.acme.test/v1/sso/github/callback" {
		t.Fatalf("manifest %s", b)
	}
	if _, err := Manifest(ManifestOptions{Name: "K", HomepageURL: "https://a", RedirectURL: "https://a", CallbackURLs: []string{"ftp://a"}}); err == nil {
		t.Fatal("non-http callback accepted")
	}
	noHook, _ := Manifest(ManifestOptions{Name: "K", HomepageURL: "http://localhost:8080", RedirectURL: "http://localhost:8080/cb"})
	if strings.Contains(string(noHook), "hook_attributes") || strings.Contains(string(noHook), "default_events") {
		t.Fatalf("manifest without webhook: %s", noHook)
	}
	if _, err := Manifest(ManifestOptions{Name: strings.Repeat("n", 35), HomepageURL: "https://a", RedirectURL: "https://a"}); err == nil {
		t.Fatal("long name accepted")
	}
	if _, err := Manifest(ManifestOptions{Name: "K", HomepageURL: "/relative", RedirectURL: "https://a"}); err == nil {
		t.Fatal("relative homepage accepted")
	}

	if got := NewAppURL("https://github.com/", "", "s t"); got != "https://github.com/settings/apps/new?state=s+t" {
		t.Errorf("personal URL %s", got)
	}
	if got := NewAppURL("https://ghe.test", "acme", "x"); got != "https://ghe.test/organizations/acme/settings/apps/new?state=x" {
		t.Errorf("org URL %s", got)
	}

	f := newFakeGH(t)
	creds, err := ConvertManifest(context.Background(), f.srv.Client(), f.srv.URL+"/", "good-code")
	if err != nil {
		t.Fatal(err)
	}
	if creds.ID != 777 || creds.Slug != "kild-acme" || creds.Owner != "acme" || creds.PEM == "" || creds.WebhookSecret != "whs" {
		t.Fatalf("creds %+v", creds)
	}
	c, err := decode(creds.Config())
	if err != nil {
		t.Fatal(err)
	}
	if c.APIURL != f.srv.URL || c.WebURL != "https://github.test" || c.AppID != "777" || c.ClientID != "Iv1.abc" || c.PrivateKey != testPEM || c.MaxChangedFiles != 300 {
		t.Fatalf("config %+v", c)
	}
	if d := validateConfig(creds.Config()); len(d.Errors) != 0 {
		t.Fatalf("converted config invalid: %v", d.Errors)
	}
	if _, err := ConvertManifest(context.Background(), f.srv.Client(), f.srv.URL, "used-code"); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "start the GitHub App setup again") {
		t.Fatalf("expired code: %v", err)
	}
	if got := webFromAPI("https://ghe.test/api/v3"); got != "https://ghe.test" {
		t.Errorf("webFromAPI GHES %s", got)
	}
}

// The App's webhook URL is read and changed with the App JWT (PATCH /app/hook/config, content type json).
func TestHook(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	ctx := context.Background()
	h, err := s.hook(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.URL != "" || h.HomepageURL != "https://old.acme.test" || len(h.Events) != 0 || !strings.HasSuffix(h.SettingsURL, "/organizations/acme/settings/apps/kild-test") {
		t.Fatalf("no webhook yet: %+v", h)
	}
	f.appEvents = []string{"push"}
	if h, err = s.setHook(ctx, "https://hooks.acme.test/webhooks/g-github-1"); err != nil {
		t.Fatal(err)
	}
	if h.URL != "https://hooks.acme.test/webhooks/g-github-1" || f.hook["content_type"] != "json" || len(h.Events) != 1 {
		t.Fatalf("after update: %+v, fake %v", h, f.hook)
	}
	if _, err := s.setHook(ctx, "/webhooks/x"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("relative URL: %v", err)
	}
}

func TestConfigChecks(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	res := s.test(context.Background(), testConfig(t, f, nil))
	if !res.Ok || len(res.Steps) != 4 {
		t.Fatalf("test connection: %v", res)
	}
	res = s.test(context.Background(), testConfig(t, f, map[string]any{"privateKey": "garbage"}))
	if res.Ok || len(res.Steps) != 1 || !strings.Contains(res.Message, "BEGIN") {
		t.Fatalf("bad key: %v", res)
	}
	if d := validateConfig(testConfig(t, f, map[string]any{"privateKey": "garbage"})); len(d.Errors) != 1 || d.Errors[0].Path != "/privateKey" {
		t.Fatalf("validate bad key: %v", d)
	}
	if err := s.configure(testConfig(t, f, map[string]any{"privateKey": "garbage"})); err == nil {
		t.Fatal("configure accepted a bad key")
	}
	// A key pasted into a single-line field keeps working.
	_, p := key(t)
	if _, err := parseKey(strings.ReplaceAll(p, "\n", `\n`)); err != nil {
		t.Fatal(err)
	}
	if got := connectMessage(connect.NewError(connect.CodeNotFound, http.ErrNoCookie)); got != http.ErrNoCookie.Error() {
		t.Fatalf("connectMessage %q", got)
	}
}

func TestApprovalChecksAccess(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	access := func() *sourcev1.ApprovalChecksAccess {
		t.Helper()
		res, err := s.GetCapabilities(context.Background(), connect.NewRequest(&sourcev1.GetCapabilitiesRequest{IncludeAccess: true}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.ApprovalChecksAccess
	}
	if res, _ := s.GetCapabilities(context.Background(), connect.NewRequest(&sourcev1.GetCapabilitiesRequest{})); res.Msg.ApprovalChecksAccess != nil {
		t.Errorf("access reported without include_access: GitHub was asked for nothing")
	}
	a := access()
	if a.Error != "" || !a.AppGranted || len(a.Installations) != 2 || !a.Installations[0].Granted || !a.Installations[1].Granted {
		t.Fatalf("all granted: %v", a)
	}
	if a.AppSettingsUrl != "https://github.test/organizations/acme/settings/apps/kild-test/permissions" || a.Permission != "checks: write" {
		t.Errorf("org-owned App settings %q, permission %q", a.AppSettingsUrl, a.Permission)
	}

	// An App made before approval checks: neither it nor its installations have checks: write.
	f.mu.Lock()
	delete(f.appPerms, "checks")
	delete(f.instPerms[1], "checks")
	delete(f.instPerms[2], "checks")
	f.mu.Unlock()
	a = access()
	if a.AppGranted || a.Installations[0].Granted || !a.Installations[0].Organization || a.Installations[1].Organization ||
		a.Installations[0].SettingsUrl != "https://github.test/organizations/acme/settings/installations/1" {
		t.Fatalf("nothing granted: %v", a)
	}
	_, err := s.ReportStatus(context.Background(), connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: "aaaa000000000000000000000000000000000001",
		Kind: sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK, State: "pending", ExternalId: "crq_1"}))
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "checks") {
		t.Errorf("approval check without the permission: %v, want PermissionDenied naming checks", err)
	}

	// Step 1 done (the owner added it); installation 1 accepted, 2 not yet.
	f.mu.Lock()
	f.appPerms["checks"] = "write"
	f.instPerms[1]["checks"] = "write"
	f.mu.Unlock()
	a = access()
	if !a.AppGranted || !a.Installations[0].Granted || a.Installations[1].Granted {
		t.Errorf("half accepted: %v", a)
	}

	// GitHub unreachable: the error says so; nothing is claimed.
	f.mu.Lock()
	f.rateLimit = "429"
	f.mu.Unlock()
	if a = access(); a.Error == "" || a.AppGranted {
		t.Errorf("rate limited: %v, want an error and no grants", a)
	}
}

// The App's login for ghcr.io: only for that host, only where the App is
// installed and may read packages, and for nothing but packages.
func TestIssueRegistryCredentials(t *testing.T) {
	f := newFakeGH(t)
	ask := func(s *source, host, owner string) (*sourcev1.IssueRegistryCredentialsResponse, connect.Code) {
		r, err := s.IssueRegistryCredentials(t.Context(), connect.NewRequest(&sourcev1.IssueRegistryCredentialsRequest{Host: host, Owner: owner}))
		if err != nil {
			return nil, connect.CodeOf(err)
		}
		return r.Msg, 0
	}
	if _, c := ask(newTestSource(t, f, nil), "ghcr.io", "acme"); c != connect.CodeUnimplemented {
		t.Errorf("an App of another GitHub: %v", c)
	}
	s := newTestSource(t, f, map[string]any{"webUrl": "https://github.com"})
	if _, c := ask(s, "ghcr.io.evil.example", "acme"); c != connect.CodeUnimplemented {
		t.Errorf("a look-alike host: %v", c)
	}
	for owner, want := range map[string]connect.Code{"acme": connect.CodeFailedPrecondition, "stranger": connect.CodeNotFound} { // no permission, not installed
		if _, c := ask(s, "ghcr.io", owner); c != want {
			t.Errorf("%s: %v", owner, c)
		}
	}
	if f.mints != 0 {
		t.Errorf("%d tokens were made for nothing", f.mints)
	}
	f.mu.Lock()
	f.instPerms[1]["packages"] = "read"
	f.mu.Unlock()
	s.st().forgetInstallations()
	if m, c := ask(s, "ghcr.io", "ACME"); c != 0 || m.Username != "x-access-token" || m.Password == "" || m.ExpiresAtMs <= time.Now().UnixMilli() {
		t.Errorf("%v %v", m, c)
	}
	if manifestPermissions["packages"] != "read" {
		t.Error("a new App does not ask for packages: read")
	}
}
