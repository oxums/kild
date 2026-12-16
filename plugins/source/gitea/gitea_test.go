package gitea

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	"github.com/lu2000luk/kild/plugins/source/gitea/gtest"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

func cfg(f *gtest.Fake) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"url": f.Srv.URL, "token": gtest.Token, "webhookSecret": "s3cret"})
	return b
}

func newSrc(t *testing.T, f *gtest.Fake) *source {
	s := &source{env: &sdk.Env{Logger: sdk.NewLogger(io.Discard, "error"), StateDir: t.TempDir()}}
	if err := s.configure(cfg(f)); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	for _, forgejo := range []bool{false, true} {
		f := gtest.New()
		f.Forgejo = forgejo
		results, err := conformance.Run(context.Background(), conformance.Options{
			Kind: "source", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg(f)})
		if err != nil {
			t.Fatal(err)
		}
		conformance.Report(t, results)
		f.Close()
	}
}

func hook(s *source, event, sigHeader, sig, body string) ([]*sourcev1.SourceEvent, error) {
	h := map[string]string{"X-Gitea-Event": event, "X-Gitea-Delivery": "d-1"}
	if sig != "" {
		h[sigHeader] = sig
	}
	res, err := s.ParseWebhook(context.Background(), connect.NewRequest(&sourcev1.ParseWebhookRequest{Headers: h, Body: []byte(body)}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Events, nil
}

func TestWebhooks(t *testing.T) {
	f := gtest.New()
	defer f.Close()
	s := newSrc(t, f)
	push := `{"ref":"refs/heads/main","before":"` + zeroSHA + `","after":"abc","repository":{"full_name":"acme/web"},"sender":{"login":"ada"},"head_commit":{"message":"hi","author":{"username":"ada"}}}`
	if _, err := hook(s, "push", "X-Gitea-Signature", "00", push); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("bad signature: %v", err)
	}
	evs, err := hook(s, "push", "X-Forgejo-Signature", Signature("s3cret", []byte(push)), push)
	if err != nil || len(evs) != 1 || evs[0].Type != sourcev1.EventType_EVENT_TYPE_PUSH || !evs[0].Created || evs[0].Commit != "abc" || evs[0].DeliveryId != "d-1" {
		t.Fatalf("push: %v %v", evs, err)
	}
	pr := `{"action":"synchronized","number":4,"repository":{"full_name":"acme/web"},"pull_request":{"title":"T","user":{"login":"eve"},"head":{"ref":"x","sha":"def","repo":{"full_name":"eve/web"}},"base":{"repo":{"full_name":"acme/web"}}}}`
	evs, err = hook(s, "pull_request", "X-Gitea-Signature", Signature("s3cret", []byte(pr)), pr)
	if err != nil || len(evs) != 1 || evs[0].Type != sourcev1.EventType_EVENT_TYPE_PR_UPDATED || !evs[0].PrFromFork || evs[0].PrNumber != 4 {
		t.Fatalf("pr: %v %v", evs, err)
	}
	del := `{"ref":"feat","ref_type":"branch","repository":{"full_name":"acme/web"}}`
	if evs, _ := hook(s, "delete", "X-Gitea-Signature", Signature("s3cret", []byte(del)), del); len(evs) != 1 || evs[0].Ref != "refs/heads/feat" {
		t.Fatalf("delete: %v", evs)
	}
}

func TestChangedFilesAndComment(t *testing.T) {
	f := gtest.New()
	defer f.Close()
	s := newSrc(t, f)
	ctx := context.Background()
	res, err := s.ListChangedFiles(ctx, connect.NewRequest(&sourcev1.ListChangedFilesRequest{Repository: "acme/web", Base: "a", Head: "b"}))
	if err != nil || res.Msg.Truncated || !slices.Contains(res.Msg.Paths, "README.md") {
		t.Fatalf("changed files: %v %v", res, err)
	}
	for _, body := range []string{"one", "two"} {
		if _, err := s.ReportStatus(ctx, connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: "acme/web", PrNumber: 2, Kind: sourcev1.ReportKind_REPORT_KIND_PR_COMMENT, Body: body})); err != nil {
			t.Fatal(err)
		}
	}
	if c := f.Comments("acme/web", 2); len(c) != 1 {
		t.Fatalf("comment not edited in place: %v", c)
	}
	// Kild's own status never counts; a failed CI status does.
	sha := f.Push("acme/web", "main", "x")
	for _, st := range []struct{ ctx, state string }{{"kild/production", "failure"}, {"ci / test (push)", "success"}} {
		if _, err := s.st().api.Do(ctx, postStatus(sha, st.ctx, st.state)); err != nil {
			t.Fatal(err)
		}
	}
	ci, err := s.GetCIState(ctx, connect.NewRequest(&sourcev1.GetCIStateRequest{Repository: "acme/web", Commit: sha, ActionsOnly: true}))
	if err != nil || ci.Msg.State != sourcev1.CIState_CI_STATE_SUCCESS {
		t.Fatalf("ci: %v %v", ci, err)
	}
}

func postStatus(sha, context, state string) forge.Call {
	return forge.Call{Method: "POST", Path: rp("acme/web", "/statuses/"+sha), Body: map[string]string{"context": context, "state": state}, What: "test"}
}
