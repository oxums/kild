package gitlab

import (
	"cmp"
	"context"
	"encoding/base64"
	"net/http"
	"net/url"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge"
)

// ListBranches lists a project's branches by name.
// https://docs.gitlab.com/api/branches/#list-all-repository-branches
func (s *source) ListBranches(ctx context.Context, req *connect.Request[sourcev1.ListBranchesRequest]) (*connect.Response[sourcev1.ListBranchesResponse], error) {
	st := s.st()
	path, err := st.repo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	p, err := st.project(ctx, path)
	if err != nil {
		return nil, err
	}
	m, q := forge.NewMatcher(req.Msg), ""
	if req.Msg.Query != "" {
		q = "?" + url.Values{"search": {req.Msg.Query}}.Encode()
	}
	err = forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: pp(path, "/repository/branches"+q), What: "list the branches of " + path}, func(page *[]struct {
		Name string `json:"name"`
	}) bool {
		for _, b := range *page {
			if !m.Add(b.Name) {
				return false
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&sourcev1.ListBranchesResponse{Names: m.Names, DefaultBranch: p.DefaultBranch, More: m.More}), nil
}

// ProposeChange commits files on a new branch and opens a merge request, all
// through GitLab's API: nothing is pushed from where the change was made.
// The commit is one request (https://docs.gitlab.com/api/commits/#create-a-commit),
// so there is never half a change.
func (s *source) ProposeChange(ctx context.Context, req *connect.Request[sourcev1.ProposeChangeRequest]) (*connect.Response[sourcev1.ProposeChangeResponse], error) {
	st := s.st()
	m := req.Msg
	path, err := st.repo(m.Repository)
	if err != nil {
		return nil, err
	}
	paths, err := forge.ProposedFiles(m)
	if err != nil {
		return nil, err
	}
	base := m.BaseBranch
	if base == "" {
		p, err := st.project(ctx, path)
		if err != nil {
			return nil, err
		}
		base = p.DefaultBranch
	}
	from := m.BaseCommit
	if from == "" {
		head, err := st.head(ctx, path, "refs/heads/"+base)
		if err != nil {
			return nil, err
		}
		from = head.ID
	}
	_, err = st.head(ctx, path, "refs/heads/"+m.Branch)
	if err := forge.BranchTaken(err, m.Branch, path, "GitLab"); err != nil {
		return nil, err
	}
	was := st.dirs(ctx, path, from)
	var gone, actions []map[string]any // what goes comes first: a folder may become a file of its name
	for i, f := range m.Files {
		p := paths[i]
		old, there, err := was.At(p)
		if err != nil {
			return nil, err
		}
		if there && (f.Deleted || old.Link()) { // "update" would write the file's text into the link
			gone, there = append(gone, map[string]any{"action": "delete", "file_path": p}), false
			old = forge.Entry{}
		}
		if f.Deleted {
			continue
		}
		action := "create"
		if there && old.Mode != "040000" {
			action = "update"
		}
		actions = append(actions, map[string]any{"action": action, "file_path": p, "encoding": "base64", "content": base64.StdEncoding.EncodeToString(f.Content)})
		if f.Executable != old.Executable() { // an action of its own: with "create" older servers ignore it
			actions = append(actions, map[string]any{"action": "chmod", "file_path": p, "execute_filemode": f.Executable})
		}
	}
	if actions = append(gone, actions...); len(actions) == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, forge.NothingLeft(base))
	}
	body := map[string]any{"branch": m.Branch, "start_sha": from, "commit_message": cmp.Or(m.CommitMessage, m.Title), "actions": actions, "stats": false}
	if m.AuthorName != "" && m.AuthorEmail != "" {
		body["author_name"], body["author_email"] = m.AuthorName, m.AuthorEmail
	}
	var commit glCommit
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: pp(path, "/repository/commits"), Body: body, Out: &commit, What: "commit the change on branch " + m.Branch + " of " + path}); err != nil {
		return nil, err
	}
	title := m.Title
	if m.Draft {
		title = "Draft: " + title // https://docs.gitlab.com/user/project/merge_requests/drafts/
	}
	var mr struct {
		IID    uint32 `json:"iid"`
		WebURL string `json:"web_url"`
	}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: pp(path, "/merge_requests"), Out: &mr, What: "open the merge request on " + path,
		Body: map[string]any{"source_branch": m.Branch, "target_branch": base, "title": title, "description": m.Body}}); err != nil {
		return nil, forge.NoPull(err, "merge request", m.Branch, path)
	}
	return connect.NewResponse(&sourcev1.ProposeChangeResponse{Commit: commit.ID, PrNumber: mr.IID, PrUrl: mr.WebURL, BaseCommit: from}), nil
}

// dirs reads the folders of a commit.
// https://docs.gitlab.com/api/repositories/#list-repository-tree
func (st *state) dirs(ctx context.Context, path, commit string) *forge.Dirs {
	return &forge.Dirs{List: func(dir string) (map[string]forge.Entry, error) {
		in := map[string]forge.Entry{}
		err := forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: pp(path, "/repository/tree?"+url.Values{"ref": {commit}, "path": {dir}}.Encode()), What: "read the folder /" + dir + " of " + path}, func(page *[]struct {
			forge.Entry
			Name string `json:"name"`
		}) bool {
			for _, e := range *page {
				in[e.Name] = e.Entry
			}
			return true
		})
		if connect.CodeOf(err) == connect.CodeNotFound && dir != "" { // no such folder
			err = nil
		}
		return in, err
	}}
}
