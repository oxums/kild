package gitea

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge/forgetest"
	"github.com/lu2000luk/kild/plugins/source/gitea/gtest"
)

func TestProposeChange(t *testing.T) {
	f := gtest.New()
	defer f.Close()
	for name, mode := range map[string]string{"src/main.go": "100644", "src/run.sh": "100755", "old.txt": "100644", "link": "120000", "a.txt": "100644"} {
		f.Files["acme/web:"+name] = mode
	}
	s := newSrc(t, f)
	req := &sourcev1.ProposeChangeRequest{Repository: "acme/web", Branch: "kild/fix-1", Title: "Fix it", Body: "Why", Draft: true, Files: []*sourcev1.ChangedFile{
		{Path: "new.sh", Content: []byte("new"), Executable: true}, {Path: "src/main.go", Content: []byte("main")}, {Path: "src/run.sh", Content: []byte("run")}, {Path: "old.txt", Deleted: true}, {Path: "gone.txt", Deleted: true}}, BaseCommit: "ba5e"}
	res, err := s.ProposeChange(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.PrNumber != 1 || !strings.HasSuffix(res.Msg.PrUrl, "/acme/web/pulls/1") || res.Msg.Commit == "" || res.Msg.BaseCommit != "ba5e" {
		t.Fatalf("got %v", res.Msg)
	}
	var did []string
	for _, a := range f.Commits[0]["files"].([]any) {
		m := a.(map[string]any)
		sha, _ := m["sha"].(string)
		did = append(did, m["operation"].(string)+" "+m["path"].(string)+" "+sha)
	}
	if got := strings.Join(did, ", "); got != "create new.sh , update src/main.go "+forgetest.ID("src/main.go")+", update src/run.sh "+forgetest.ID("src/run.sh")+", delete old.txt "+forgetest.ID("old.txt") {
		t.Errorf("files: %s", got)
	}
	if c := f.Commits[0]; c["branch"] != "kild/fix-1" || c["parent"] != "ba5e" {
		t.Errorf("commit %v", c)
	}
	pr := f.PRs[0]
	if body, _ := pr["body"].(string); pr["title"] != "WIP: Fix it" || pr["base"] != "main" || pr["head"] != "kild/fix-1" || !strings.Contains(body, "chmod=+x -- new.sh\ngit update-index --chmod=-x -- src/run.sh\n") {
		t.Errorf("pull request %v", pr)
	}
	if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("the same branch twice: %v", err)
	}
	// What its API cannot do is said before anything is written.
	for path, want := range map[string]string{"link": "the link link", "src": "the folder src", "a.txt/b": "the file a.txt with a folder"} {
		req.Branch, req.Files = "kild/fix-2", []*sourcev1.ChangedFile{{Path: path, Content: []byte("x")}}
		if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); err == nil || !strings.Contains(err.Error(), want) || len(f.Commits) != 1 {
			t.Errorf("%s: %v", path, err)
		}
	}
	// A commit that fails, and a server that makes the branch elsewhere, leave no branch.
	req.Files = []*sourcev1.ChangedFile{{Path: "x", Content: []byte("x")}}
	for _, broken := range []*bool{&f.Refuse, &f.Old} {
		*broken = true
		for range 2 {
			if _, err := s.ProposeChange(context.Background(), connect.NewRequest(req)); err == nil || connect.CodeOf(err) == connect.CodeAlreadyExists {
				t.Errorf("a branch was left: %v", err)
			}
		}
		*broken = false
	}
}

func TestBlobID(t *testing.T) {
	if got := blobID([]byte("hello\n")); got != "ce013625030ba8dba906f756967f9e9ca394464a" { // echo hello | git hash-object --stdin
		t.Error(got)
	}
}
