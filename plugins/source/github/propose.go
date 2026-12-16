package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

// ProposeChange commits files on a new branch and opens a pull request,
// all through GitHub's Git Data API with the installation token: nothing is
// pushed from where the change was made (coding sandboxes never hold a
// write credential). Needs the App permissions contents: write and
// pull_requests: write.
func (s *source) ProposeChange(ctx context.Context, req *connect.Request[sourcev1.ProposeChangeRequest]) (*connect.Response[sourcev1.ProposeChangeResponse], error) {
	st := s.st()
	m := req.Msg
	rr, err := parseRepo(m.Repository)
	if err != nil {
		return nil, err
	}
	if m.Branch == "" || m.Title == "" || len(m.Files) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a proposed change needs a branch, a title and at least one file"))
	}
	do := func(method, path string, body, out any, what, perm string) error {
		_, err := st.repoDo(ctx, rr, call{method: method, path: rr.path(path), body: body, out: out, what: what + " on " + rr.full(), perm: perm})
		return err
	}
	base := m.BaseBranch
	if base == "" {
		var repo ghRepository
		if err := do(http.MethodGet, "", nil, &repo, "read the repository", "metadata: read"); err != nil {
			return nil, err
		}
		base = repo.DefaultBranch
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := do(http.MethodGet, "/git/ref/"+escapePath(refPath(base)), nil, &ref, "read branch "+base, "contents: read"); err != nil {
		return nil, err
	}
	var parent struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := do(http.MethodGet, "/git/commits/"+ref.Object.SHA, nil, &parent, "read the head commit of "+base, "contents: read"); err != nil {
		return nil, err
	}
	tree := make([]map[string]any, 0, len(m.Files))
	for _, f := range m.Files {
		p := strings.TrimPrefix(f.Path, "/")
		if p == "" || strings.Contains("/"+p+"/", "/../") || strings.HasPrefix(p, ".git/") {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("file path %q is not inside the repository", f.Path))
		}
		mode := "100644"
		if f.Executable {
			mode = "100755"
		}
		entry := map[string]any{"path": p, "mode": mode, "type": "blob", "sha": nil} // sha null deletes
		if !f.Deleted {
			var blob struct {
				SHA string `json:"sha"`
			}
			if err := do(http.MethodPost, "/git/blobs", map[string]string{"content": base64.StdEncoding.EncodeToString(f.Content), "encoding": "base64"},
				&blob, "upload "+p, "contents: write"); err != nil {
				return nil, err
			}
			entry["sha"] = blob.SHA
		}
		tree = append(tree, entry)
	}
	var newTree, commit struct {
		SHA string `json:"sha"`
	}
	if err := do(http.MethodPost, "/git/trees", map[string]any{"base_tree": parent.Tree.SHA, "tree": tree}, &newTree, "build the tree", "contents: write"); err != nil {
		return nil, err
	}
	body := map[string]any{"message": firstSet(m.CommitMessage, m.Title), "tree": newTree.SHA, "parents": []string{ref.Object.SHA}}
	if m.AuthorName != "" && m.AuthorEmail != "" {
		body["author"] = map[string]string{"name": m.AuthorName, "email": m.AuthorEmail}
	}
	if err := do(http.MethodPost, "/git/commits", body, &commit, "commit the change", "contents: write"); err != nil {
		return nil, err
	}
	if err := do(http.MethodPost, "/git/refs", map[string]string{"ref": "refs/heads/" + m.Branch, "sha": commit.SHA}, nil, "create branch "+m.Branch, "contents: write"); err != nil {
		if connect.CodeOf(err) == connect.CodeInvalidArgument || connect.CodeOf(err) == connect.CodeAlreadyExists {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("branch %s already exists on %s (%v): delete it on GitHub, or start the task again for a new branch name", m.Branch, rr.full(), err))
		}
		return nil, err
	}
	var pr struct {
		Number  uint32 `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := do(http.MethodPost, "/pulls", map[string]any{"title": m.Title, "head": m.Branch, "base": base, "body": m.Body, "draft": m.Draft}, &pr,
		"open the pull request", "pull_requests: write"); err != nil {
		return nil, err
	}
	return connect.NewResponse(&sourcev1.ProposeChangeResponse{Commit: commit.SHA, PrNumber: pr.Number, PrUrl: pr.HTMLURL, BaseCommit: ref.Object.SHA}), nil
}
