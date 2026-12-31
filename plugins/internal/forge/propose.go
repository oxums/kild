package forge

import (
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

// ProposedFiles checks a proposed change and returns the paths of its files,
// relative to the repository, in the order of its files.
func ProposedFiles(m *sourcev1.ProposeChangeRequest) ([]string, error) {
	bad := func(err error) ([]string, error) { return nil, connect.NewError(connect.CodeInvalidArgument, err) }
	if m.Branch == "" || m.Title == "" || len(m.Files) == 0 {
		return bad(errors.New("a proposed change needs a branch, a title and at least one file"))
	}
	paths := make([]string, len(m.Files))
	for i, f := range m.Files {
		p := strings.TrimPrefix(f.Path, "/")
		if p == "" || strings.Contains("/"+p+"/", "/../") || p == ".git" || strings.HasPrefix(p, ".git/") {
			return bad(fmt.Errorf("file path %q is not inside the repository", f.Path))
		}
		paths[i] = p
	}
	return paths, nil
}

// BranchTaken refuses a new branch that exists. found is the error of looking it up.
func BranchTaken(found error, branch, repo, forge string) error {
	if found == nil {
		return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("branch %s already exists on %s: delete it on %s, or start the task again for a new branch name", branch, repo, forge))
	}
	if connect.CodeOf(found) == connect.CodeNotFound {
		return nil
	}
	return found
}

// NoPull says where the work is when only the pull request could not be opened.
func NoPull(err error, word, branch, repo string) error {
	return connect.NewError(connect.CodeOf(err), fmt.Errorf("the change is on branch %s of %s, but its %s could not be opened: %s. Open it there by hand, or delete the branch and try again", branch, repo, word, ConnectMessage(err)))
}

// Entry is a file or folder in a commit, as git has it.
type Entry struct {
	Mode string `json:"mode"` // 100644, 100755 (executable), 120000 (link), 040000 (folder), 160000 (submodule)
	SHA  string `json:"sha"`
}

// Executable reports a file that can be run.
func (e Entry) Executable() bool { return e.Mode == "100755" }

// Link reports a symbolic link.
func (e Entry) Link() bool { return e.Mode == "120000" }

// Dirs looks files up in one commit, and reads each folder once.
type Dirs struct {
	// List names what is directly in dir ("": the root); nothing for one that does not exist.
	List func(dir string) (map[string]Entry, error)
	seen map[string]map[string]Entry
}

// At finds path; ok: it is there.
func (d *Dirs) At(path string) (e Entry, ok bool, err error) {
	dir, name := "", path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		dir, name = path[:i], path[i+1:]
	}
	in, read := d.seen[dir]
	if !read {
		if in, err = d.List(dir); err != nil {
			return Entry{}, false, err
		}
		if d.seen == nil {
			d.seen = map[string]map[string]Entry{}
		}
		d.seen[dir] = in
	}
	e, ok = in[name]
	return e, ok, nil
}

// Matcher keeps the branches whose names contain query, at most limit of them (0: all).
type Matcher struct {
	query string
	limit int
	Names []string
	More  bool // there are more than limit
}

// NewMatcher is for one ListBranches.
func NewMatcher(m *sourcev1.ListBranchesRequest) *Matcher {
	return &Matcher{query: strings.ToLower(strings.TrimSpace(m.Query)), limit: int(m.Limit)}
}

// Add takes a name when it fits, and reports whether to go on.
func (b *Matcher) Add(name string) bool {
	if !strings.Contains(strings.ToLower(name), b.query) {
		return true
	}
	if b.limit > 0 && len(b.Names) >= b.limit {
		b.More = true
		return false
	}
	b.Names = append(b.Names, name)
	return true
}

// NothingLeft is for a change that only deletes what base does not have any more.
func NothingLeft(base string) error {
	return fmt.Errorf("there is nothing to propose: %s changed meanwhile and does not have the files this change deletes. Start the task again on today's %s", base, base)
}
