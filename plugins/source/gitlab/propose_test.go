package gitlab

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/source/gitlab/gltest"
)

func TestProposeChange(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	for name, mode := range map[string]string{"src/run.sh": "100755", "old.txt": "100644", "link": "120000", "dir/a.txt": "100644"} {
		f.Files["group/sub/lib:"+name] = mode
	}
	s := newSrc(t, f, nil)
	req := &sourcev1.ProposeChangeRequest{Repository: "group/sub/lib", Branch: "kild/fix-1", Title: "Fix it", Body: "Why", Draft: true, Files: []*sourcev1.ChangedFile{
		{Path: "new.sh", Content: []byte("new"), Executable: true}, {Path: "src/run.sh", Content: []byte("run"), Executable: true},
		{Path: "link", Content: []byte("new")}, {Path: "dir", Content: []byte("new")}, {Path: "dir/a.txt", Deleted: true},
		{Path: "old.txt", Deleted: true}, {Path: "gone.txt", Deleted: true}}, BaseCommit: "ba5e"}
	res, err := s.ProposeChange(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.PrNumber != 1 || !strings.HasSuffix(res.Msg.PrUrl, "/group/sub/lib/-/merge_requests/1") || res.Msg.Commit == "" || res.Msg.BaseCommit != "ba5e" {
		t.Fatalf("got %v", res.Msg)
	}
	c := f.Commits[0]
	var did []string
	for _, a := range c["actions"].([]any) {
		m := a.(map[string]any)
		did = append(did, m["action"].(string)+" "+m["file_path"].(string))
		if m["action"] == "create" && m["content"] != base64.StdEncoding.EncodeToString([]byte("new")) {
			t.Errorf("content %v", m["content"])
		}
	}
	if got := strings.Join(did, ", "); got != "delete link, delete dir/a.txt, delete old.txt, create new.sh, chmod new.sh, update src/run.sh, create link, create dir" {
		t.Errorf("actions: %s", got)
	}
	if c["branch"] != "kild/fix-1" || c["start_sha"] != res.Msg.BaseCommit {
		t.Errorf("commit %v", c)
	}
	if mr := f.MRs[0]; mr["title"] != "Draft: Fix it" || mr["target_branch"] != "main" || mr["source_branch"] != "kild/fix-1" {
		t.Errorf("merge request %v", mr)
	}
	if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("the same branch twice: %v", err)
	}
	req.Branch, req.Files, req.BaseCommit = "kild/fix-2", req.Files[6:], ""
	if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeFailedPrecondition || len(f.Commits) != 1 {
		t.Errorf("nothing left to change: %v", err)
	}
}

func TestCloneToken(t *testing.T) {
	f := gltest.New()
	defer f.Close()
	for want, extra := range map[string]map[string]any{gltest.Token: nil, "glpat-read": {"cloneToken": "glpat-read"}} {
		res, err := newSrc(t, f, extra).IssueCloneCredentials(context.Background(), connect.NewRequest(&sourcev1.IssueCloneCredentialsRequest{Repository: "acme/web"}))
		if err != nil || res.Msg.Password != want {
			t.Errorf("want %s: %v %v", want, res, err)
		}
	}
}
