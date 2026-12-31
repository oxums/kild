package gitea

import (
	"cmp"
	"context"
	"crypto/sha1" //nolint:gosec // git's own names
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge"
)

// ListBranches lists a repository's branches. Gitea has no search for them.
func (s *source) ListBranches(ctx context.Context, req *connect.Request[sourcev1.ListBranchesRequest]) (*connect.Response[sourcev1.ListBranchesResponse], error) {
	st := s.st()
	full, err := st.repoPath(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	r, err := st.repo(ctx, full)
	if err != nil {
		return nil, err
	}
	m := forge.NewMatcher(req.Msg)
	err = forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: rp(full, "/branches"), What: "list the branches of " + full}, func(page *[]struct {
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
	return connect.NewResponse(&sourcev1.ListBranchesResponse{Names: m.Names, DefaultBranch: r.DefaultBranch, More: m.More}), nil
}

// ProposeChange commits files on a new branch and opens a pull request, all
// through the API: nothing is pushed from where the change was made. The
// branch is made at the commit the files were changed on, and the change is
// one commit there (POST /repos/{owner}/{repo}/contents, Gitea 1.21 and every
// Forgejo). A branch without it is deleted again, so there is never half a change.
func (s *source) ProposeChange(ctx context.Context, req *connect.Request[sourcev1.ProposeChangeRequest]) (*connect.Response[sourcev1.ProposeChangeResponse], error) {
	st := s.st()
	m := req.Msg
	full, err := st.repoPath(m.Repository)
	if err != nil {
		return nil, err
	}
	paths, err := forge.ProposedFiles(m)
	if err != nil {
		return nil, err
	}
	base := m.BaseBranch
	if base == "" {
		r, err := st.repo(ctx, full)
		if err != nil {
			return nil, err
		}
		base = r.DefaultBranch
	}
	from := m.BaseCommit
	if from == "" {
		head, err := st.head(ctx, full, "refs/heads/"+base)
		if err != nil {
			return nil, err
		}
		from = head.ID
	}
	_, err = st.head(ctx, full, "refs/heads/"+m.Branch)
	if err := forge.BranchTaken(err, m.Branch, full, "Gitea"); err != nil {
		return nil, err
	}
	was := st.dirs(ctx, full, from)
	var files []map[string]any
	var modes []string // git commands for what the API cannot say
	for i, f := range m.Files {
		p := paths[i]
		old, there, err := was.At(p)
		if err != nil {
			return nil, err
		}
		if f.Deleted {
			if there {
				files = append(files, map[string]any{"operation": "delete", "path": p, "sha": old.SHA})
			}
			continue
		}
		if swap, err := swaps(was, p, old, there); err != nil {
			return nil, err
		} else if swap != "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the change %s, which the API of Gitea and Forgejo cannot do. Nothing was committed. Give the new file or folder another name, or make this change by hand and push it", swap))
		}
		if f.Executable != old.Executable() {
			modes = append(modes, "git update-index --chmod="+map[bool]string{true: "+x", false: "-x"}[f.Executable]+" -- "+p)
		}
		op := map[string]any{"operation": "create", "path": p, "content": base64.StdEncoding.EncodeToString(f.Content)}
		if there {
			if old.SHA == blobID(f.Content) { // only its mode changed
				continue
			}
			op["operation"], op["sha"] = "update", old.SHA
		}
		files = append(files, op)
	}
	switch {
	case len(files) == 0 && len(modes) > 0:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the change only makes files executable or not, which the API of Gitea and Forgejo cannot do. Run this in a checkout of %s, then commit and push: %s", base, strings.Join(modes, "; ")))
	case len(files) == 0:
		return nil, connect.NewError(connect.CodeFailedPrecondition, forge.NothingLeft(base))
	}
	var made struct {
		Commit gtCommit `json:"commit"`
	}
	branch := rp(full, "/branches/"+forge.EscapePath(m.Branch))
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: rp(full, "/branches"), Out: &made, What: "create branch " + m.Branch + " of " + full,
		Body: map[string]any{"new_branch_name": m.Branch, "old_ref_name": from}}); err != nil {
		return nil, err
	}
	undo := func(err error) error {
		_, derr := st.api.Do(context.WithoutCancel(ctx), forge.Call{Method: http.MethodDelete, Path: branch, What: "delete branch " + m.Branch + " of " + full})
		if derr != nil {
			return connect.NewError(connect.CodeOf(err), fmt.Errorf("%s. Branch %s of %s was made and is empty: delete it before you try again", forge.ConnectMessage(err), m.Branch, full))
		}
		return err
	}
	if made.Commit.ID != from { // it does not know old_ref_name
		return nil, undo(connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s made the branch at another commit than the one the change was made on, so others' work could get lost. Why: it is older than Gitea 1.21. Fix: update it", st.api.Name)))
	}
	body := map[string]any{"branch": m.Branch, "message": cmp.Or(m.CommitMessage, m.Title), "files": files}
	if m.AuthorName != "" && m.AuthorEmail != "" {
		body["author"] = map[string]string{"name": m.AuthorName, "email": m.AuthorEmail}
	}
	var done struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: rp(full, "/contents"), Body: body, Out: &done, What: "commit the change on branch " + m.Branch + " of " + full}); err != nil {
		return nil, undo(err)
	}
	title, text := m.Title, m.Body
	if m.Draft {
		title = "WIP: " + title // the default of repository.pull-request WORK_IN_PROGRESS_PREFIXES
	}
	if len(modes) > 0 {
		text += "\n\nThe API of Gitea and Forgejo cannot say which files are executable. Before you merge, run this on the branch, commit and push:\n\n```\n" + strings.Join(modes, "\n") + "\n```"
	}
	var pr struct {
		Number  uint32 `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: rp(full, "/pulls"), Out: &pr, What: "open the pull request on " + full,
		Body: map[string]any{"head": m.Branch, "base": base, "title": title, "body": text}}); err != nil {
		return nil, forge.NoPull(err, "pull request", m.Branch, full)
	}
	return connect.NewResponse(&sourcev1.ProposeChangeResponse{Commit: done.Commit.SHA, PrNumber: pr.Number, PrUrl: pr.HTMLURL, BaseCommit: from}), nil
}

// swaps says how p, a new or changed file, would take the place of something of another kind; "": it does not.
func swaps(was *forge.Dirs, p string, old forge.Entry, there bool) (string, error) {
	switch {
	case there && old.Link():
		return "replaces the link " + p + " with a file", nil
	case there && old.Mode == "160000":
		return "replaces the submodule " + p + " with a file", nil
	case there && old.Mode == "040000":
		return "replaces the folder " + p + " with a file", nil
	case there:
		return "", nil
	}
	for i := range p {
		if p[i] != '/' {
			continue
		}
		if e, ok, err := was.At(p[:i]); err != nil || !ok {
			return "", err
		} else if e.Mode != "040000" {
			return "replaces the file " + p[:i] + " with a folder", nil
		}
	}
	return "", nil
}

// blobID is git's name for a file's content.
func blobID(b []byte) string {
	h := sha1.New() //nolint:gosec // git's own
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(b))
	_, _ = h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// dirs reads the folders of a commit (GET /repos/{owner}/{repo}/git/trees/{sha}).
func (st *state) dirs(ctx context.Context, full, commit string) *forge.Dirs {
	d := &forge.Dirs{}
	d.List = func(dir string) (map[string]forge.Entry, error) {
		tree, in := commit, map[string]forge.Entry{}
		if dir != "" {
			e, ok, err := d.At(dir)
			if err != nil || !ok || e.Mode != "040000" {
				return in, err
			}
			tree = e.SHA
		}
		for page := 1; ; page++ {
			var out struct {
				Tree []struct {
					forge.Entry
					Path string `json:"path"`
				} `json:"tree"`
				Truncated bool `json:"truncated"`
			}
			if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: rp(full, "/git/trees/"+tree+"?page="+strconv.Itoa(page)), Out: &out, What: "read the folder /" + dir + " of " + full}); err != nil {
				return nil, err
			}
			for _, e := range out.Tree {
				in[e.Path] = e.Entry
			}
			if !out.Truncated || len(out.Tree) == 0 {
				return in, nil
			}
		}
	}
	return d
}
