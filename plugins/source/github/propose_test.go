package github

import (
	"context"
	"encoding/base64"
	"testing"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

func TestProposeChangeAgainstFake(t *testing.T) {
	f := newFakeGH(t)
	s := newTestSource(t, f, nil)
	req := &sourcev1.ProposeChangeRequest{Repository: "acme/web", Branch: "kild/health-abc123", Title: "Add a health endpoint", Body: "Adds /health.",
		Files: []*sourcev1.ChangedFile{{Path: "health.js", Content: []byte("ok")}, {Path: "old.txt", Deleted: true}}}
	res, err := s.ProposeChange(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.PrNumber != 42 || res.Msg.PrUrl != "https://github.test/acme/web/pull/42" || res.Msg.BaseCommit != "aaaa000000000000000000000000000000000001" {
		t.Fatalf("got %v", res.Msg)
	}
	if got := f.repos["acme/web"].refs["heads/kild/health-abc123"]; got != res.Msg.Commit {
		t.Fatalf("branch at %q, want %q", got, res.Msg.Commit)
	}
	if pr := f.pulls[0]; pr["base"] != "main" || pr["head"] != "kild/health-abc123" || pr["title"] != "Add a health endpoint" {
		t.Fatalf("pull request %v", pr)
	}
	var tree []any
	for _, v := range f.trees {
		tree = v
	}
	if len(tree) != 2 || tree[1].(map[string]any)["sha"] != nil {
		t.Fatalf("tree %v: the deleted file needs sha null", tree)
	}
	sha := tree[0].(map[string]any)["sha"].(string)
	if f.blobs[sha] != base64.StdEncoding.EncodeToString([]byte("ok")) {
		t.Fatalf("blob %q", f.blobs[sha])
	}
	// The same branch again is refused with a fix, not overwritten.
	if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("second proposal: %v", err)
	}
	// A path outside the repository is refused before anything is written.
	req.Branch, req.Files = "kild/x", []*sourcev1.ChangedFile{{Path: "../etc/passwd", Content: []byte("x")}}
	if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("escaping path: %v", err)
	}
}
