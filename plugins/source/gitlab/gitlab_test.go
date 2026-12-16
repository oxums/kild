package gitlab

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/source/gitlab/gltest"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

func cfg(f *gltest.Fake, extra map[string]any) json.RawMessage {
	c := map[string]any{"url": f.Srv.URL, "token": gltest.Token, "webhookSecret": "s3cret"}
	for k, v := range extra {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return b
}

func newSrc(t *testing.T, f *gltest.Fake, extra map[string]any) *source {
	t.Helper()
	s := &source{env: &sdk.Env{Logger: sdk.NewLogger(io.Discard, "error"), StateDir: t.TempDir()}}
	if err := s.configure(cfg(f, extra)); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "source", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg(f, nil)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func hook(t *testing.T, s *source, event string, h map[string]string, body string) ([]*sourcev1.SourceEvent, error) {
	t.Helper()
	if h == nil {
		h = map[string]string{}
	}
	h["X-Gitlab-Event"] = event
	res, err := s.ParseWebhook(context.Background(), connect.NewRequest(&sourcev1.ParseWebhookRequest{Headers: h, Body: []byte(body)}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Events, nil
}

func TestWebhookSecretToken(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	s := newSrc(t, f, nil)
	push := `{"object_kind":"push","ref":"refs/heads/main","before":"` + zeroSHA + `","after":"abc","user_username":"ada","project":{"path_with_namespace":"acme/web"},"commits":[{"id":"abc","message":"hi"}]}`
	if _, err := hook(t, s, "Push Hook", map[string]string{"X-Gitlab-Token": "wrong"}, push); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("wrong token: %v", err)
	}
	evs, err := hook(t, s, "Push Hook", map[string]string{"X-Gitlab-Token": "s3cret", "Idempotency-Key": "d1"}, push)
	if err != nil || len(evs) != 1 {
		t.Fatalf("push: %v %v", evs, err)
	}
	e := evs[0]
	if e.Type != sourcev1.EventType_EVENT_TYPE_PUSH || e.Commit != "abc" || !e.Created || e.Message != "hi" || e.Repository != "acme/web" || e.DeliveryId != "d1" {
		t.Fatalf("push event %v", e)
	}
	del := strings.Replace(strings.Replace(push, `"after":"abc"`, `"after":"`+zeroSHA+`"`, 1), `"before":"`+zeroSHA+`"`, `"before":"abc"`, 1)
	if evs, _ := hook(t, s, "Push Hook", map[string]string{"X-Gitlab-Token": "s3cret"}, del); len(evs) != 1 || evs[0].Type != sourcev1.EventType_EVENT_TYPE_REF_DELETED {
		t.Fatalf("delete: %v", evs)
	}
}

func TestWebhookSigningToken(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	tok := "whsec_c2VjcmV0LWtleS0xMjM0NTY="
	s := newSrc(t, f, map[string]any{"signingToken": tok})
	body := `{"object_kind":"merge_request","user":{"username":"bob"},"project":{"path_with_namespace":"fork/web"},"object_attributes":{"iid":7,"action":"open","title":"Add x","source_branch":"feat","source_project_id":9,"target_project_id":1,"last_commit":{"id":"def"},"target":{"path_with_namespace":"acme/web"}}}`
	sig, err := SignStandard(tok, "msg_1", "1700000000", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	h := map[string]string{"webhook-id": "msg_1", "webhook-timestamp": "1700000000", "webhook-signature": "v1,bogus " + sig}
	evs, err := hook(t, s, "Merge Request Hook", h, body)
	if err != nil || len(evs) != 1 {
		t.Fatalf("mr: %v %v", evs, err)
	}
	e := evs[0]
	if e.Type != sourcev1.EventType_EVENT_TYPE_PR_OPENED || e.PrNumber != 7 || !e.PrFromFork || e.Repository != "acme/web" || e.Commit != "def" || e.Ref != "feat" {
		t.Fatalf("mr event %v", e)
	}
	h["webhook-signature"] = "v1,AAAA"
	if _, err := hook(t, s, "Merge Request Hook", h, body); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("bad signature accepted: %v", err)
	}
	// Edits without new code are not updates.
	upd := strings.Replace(body, `"action":"open"`, `"action":"update"`, 1)
	sig, _ = SignStandard(tok, "msg_2", "1", []byte(upd))
	if evs, _ := hook(t, s, "Merge Request Hook", map[string]string{"webhook-id": "msg_2", "webhook-timestamp": "1", "webhook-signature": sig}, upd); len(evs) != 0 {
		t.Fatalf("title edit became %v", evs)
	}
}

func TestPipelineAndCI(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	s := newSrc(t, f, nil)
	sha := f.Push("acme/web", "main", "ci")
	f.AddPipeline("acme/web", sha, "running")
	ci := func(only bool) sourcev1.CIState {
		res, err := s.GetCIState(context.Background(), connect.NewRequest(&sourcev1.GetCIStateRequest{Repository: "acme/web", Commit: sha, ActionsOnly: only}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.State
	}
	if got := ci(true); got != sourcev1.CIState_CI_STATE_PENDING {
		t.Fatalf("running pipeline: %v", got)
	}
	// Kild's own status never counts as CI.
	if _, err := s.ReportStatus(context.Background(), connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: sha,
		Kind: sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS, State: "failure", Environment: "production"})); err != nil {
		t.Fatal(err)
	}
	if got := ci(false); got != sourcev1.CIState_CI_STATE_PENDING {
		t.Fatalf("statuses with Kild's own failure: %v", got)
	}
	evs, err := hook(t, s, "Pipeline Hook", map[string]string{"X-Gitlab-Token": "s3cret"},
		`{"object_kind":"pipeline","project":{"path_with_namespace":"acme/web"},"object_attributes":{"status":"failed","sha":"`+sha+`","ref":"main"}}`)
	if err != nil || len(evs) != 1 || evs[0].CiState != sourcev1.CIState_CI_STATE_FAILURE || evs[0].Ref != "refs/heads/main" {
		t.Fatalf("pipeline hook: %v %v", evs, err)
	}
}

func TestReportsAndPoll(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	s := newSrc(t, f, nil)
	ctx := context.Background()
	note := func(body string) string {
		res, err := s.ReportStatus(ctx, connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: "acme/web", PrNumber: 3, Kind: sourcev1.ReportKind_REPORT_KIND_PR_COMMENT, Body: body}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Id
	}
	if a, b := note("one"), note("two"); a != b || len(f.Notes("acme/web", 3)) != 1 {
		t.Fatalf("note not edited in place: %s %s %v", a, b, f.Notes("acme/web", 3))
	}
	dep := func(state string) string {
		res, err := s.ReportStatus(ctx, connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: "acme/web", Commit: "abc", Environment: "production",
			Kind: sourcev1.ReportKind_REPORT_KIND_DEPLOYMENT, State: state}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Id
	}
	if a, b := dep("in_progress"), dep("success"); a != b || len(f.Deployments()) != 1 || f.Deployments()[0]["status"] != "success" {
		t.Fatalf("deployment not reused: %s %s %v", a, b, f.Deployments())
	}
	poll := func(cur []byte) *sourcev1.PollResponse {
		res, err := s.Poll(ctx, connect.NewRequest(&sourcev1.PollRequest{Repository: "acme/web", Refs: []string{"refs/heads/main"}, Cursor: cur}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	first := poll(nil)
	sha := f.Push("acme/web", "main", "two")
	second := poll(first.Cursor)
	if len(second.Events) != 1 || second.Events[0].Commit != sha {
		t.Fatalf("poll after push: %v", second.Events)
	}
	f.DeleteBranch("acme/web", "main")
	if third := poll(second.Cursor); len(third.Events) != 1 || third.Events[0].Type != sourcev1.EventType_EVENT_TYPE_REF_DELETED {
		t.Fatalf("poll after delete: %v", third.Events)
	}
}

func TestOtherHostRefused(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	s := newSrc(t, f, map[string]any{"url": "https://gitlab.example.com"})
	res, err := s.Validate(context.Background(), connect.NewRequest(&sourcev1.ValidateRequest{Repository: "https://github.com/acme/web.git"}))
	if err != nil || len(res.Msg.Diagnostics.GetErrors()) == 0 || !strings.Contains(res.Msg.Diagnostics.Errors[0].Message, "github.com") {
		t.Fatalf("another forge's repository: %v %v", res.Msg.Diagnostics, err)
	}
}

func TestOAuthRotates(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	s := newSrc(t, f, map[string]any{"token": "", "oauthClientId": "app", "oauthClientSecret": "secret", "refreshMarginSeconds": 3000})
	o := s.st().oauth
	if !strings.Contains(o.AuthURL("https://kild.test/cb", "st"), "/oauth/authorize?client_id=app") {
		t.Fatalf("auth url %s", o.AuthURL("x", "y"))
	}
	if err := o.Exchange(context.Background(), "code", "https://kild.test/cb", "kild-bot"); err != nil {
		t.Fatal(err)
	}
	// expires_in 7200 s minus a 3000 s margin: not yet renewed.
	if _, err := s.ListRepositories(context.Background(), connect.NewRequest(&sourcev1.ListRepositoriesRequest{})); err != nil {
		t.Fatalf("with the OAuth token: %v", err)
	}
	// A new state reads the stored pair back (the token survives a restart).
	s2 := newSrc(t, f, map[string]any{"token": "", "oauthClientId": "app", "oauthClientSecret": "secret"})
	s2.env.StateDir = s.env.StateDir
	_ = s2.configure(cfg(f, map[string]any{"token": "", "oauthClientId": "app", "oauthClientSecret": "secret"}))
	if ok, login := s2.st().oauth.Connected(); !ok || login != "kild-bot" {
		t.Fatalf("stored sign-in lost: %v %q", ok, login)
	}
}
