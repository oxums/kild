package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge"
)

// lsRemote lists a remote's branches and tags (peeled tags resolve to their commit).
func (s *source) lsRemote(ctx context.Context, c Config, r remote) (map[string]string, error) {
	out, err := s.git(ctx, c, r, "", "ls-remote", "--heads", "--tags", "--", r.URL)
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		if strings.HasSuffix(ref, "^{}") { // annotated tag: the commit it points at wins
			heads[strings.TrimSuffix(ref, "^{}")] = sha
			continue
		}
		if _, set := heads[ref]; !set {
			heads[ref] = sha
		}
	}
	return heads, nil
}

// heads returns the remote's refs, at most once per pollIntervalSeconds.
func (s *source) heads(ctx context.Context, c Config, r remote, fresh bool) (map[string]string, error) {
	s.mu.Lock()
	m, ok := s.polls[r.URL]
	s.mu.Unlock()
	if ok && !fresh && time.Since(m.at) < time.Duration(c.PollIntervalSeconds)*time.Second {
		return m.heads, nil
	}
	h, err := s.lsRemote(ctx, c, r)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.polls[r.URL] = pollMemo{at: time.Now(), heads: h}
	s.mu.Unlock()
	return h, nil
}

// defaultBranch reads HEAD's target from the remote.
func (s *source) defaultBranch(ctx context.Context, c Config, r remote) string {
	out, err := s.git(ctx, c, r, "", "ls-remote", "--symref", "--", r.URL, "HEAD")
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
				if b, _, ok := strings.Cut(rest, "\t"); ok {
					return b
				}
			}
		}
	}
	return "main"
}

func (s *source) GetCapabilities(context.Context, *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{Polling: true}}), nil
}

func (s *source) Validate(ctx context.Context, req *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	d := &componentv1.Diagnostics{}
	res := connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d})
	r, err := s.find(req.Msg.Repository)
	if err != nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/repository", Code: "not_found", Message: forge.ConnectMessage(err)})
		return res, nil
	}
	ref := strings.TrimSpace(req.Msg.Ref)
	if ref == "" {
		return res, nil
	}
	c, _ := s.state()
	heads, err := s.heads(ctx, c, r, false)
	if err != nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/repository", Code: "unreachable", Message: forge.ConnectMessage(err)})
		return res, nil
	}
	if _, ok := heads[forge.FullRef(ref)]; !ok {
		name := strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ref", Code: "not_found", Message: fmt.Sprintf(
			"%s does not exist in %s. Fix: push it (`git push origin %s`), or pick an existing branch", name, redact(r.URL), name)})
	}
	return res, nil
}

func (s *source) ListRepositories(_ context.Context, req *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	_, rs := s.state()
	q := strings.ToLower(strings.TrimSpace(req.Msg.Query))
	out := &sourcev1.ListRepositoriesResponse{}
	for _, r := range rs {
		if q != "" && !strings.Contains(strings.ToLower(r.full()), q) {
			continue
		}
		if req.Msg.Limit > 0 && len(out.Repositories) >= int(req.Msg.Limit) {
			break
		}
		out.Repositories = append(out.Repositories, &sourcev1.Repository{Id: r.full(), FullName: r.full(), CloneUrl: redact(r.URL), Private: true})
	}
	return connect.NewResponse(out), nil
}

func (s *source) ListBranches(ctx context.Context, req *connect.Request[sourcev1.ListBranchesRequest]) (*connect.Response[sourcev1.ListBranchesResponse], error) {
	r, err := s.find(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	c, _ := s.state()
	heads, err := s.heads(ctx, c, r, false)
	if err != nil {
		return nil, err
	}
	m := forge.NewMatcher(req.Msg)
	for _, ref := range slices.Sorted(maps.Keys(heads)) {
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok && !m.Add(name) {
			break
		}
	}
	return connect.NewResponse(&sourcev1.ListBranchesResponse{Names: m.Names, DefaultBranch: s.defaultBranch(ctx, c, r), More: m.More}), nil
}

// mirror fetches the remote into a blobless bare mirror (trees and commits only, enough for diffs).
func (s *source) mirror(ctx context.Context, c Config, r remote) (string, error) {
	dir := s.mirrorDir(r)
	m, _ := s.fetch.LoadOrStore(dir, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", err
		}
		if _, err := s.git(ctx, c, r, dir, "init", "-q", "--bare"); err != nil {
			return "", err
		}
	}
	_, err := s.git(ctx, c, r, dir, "fetch", "-q", "--filter=blob:none", "--no-tags", "--prune", "--", r.URL, "+refs/heads/*:refs/heads/*")
	return dir, err
}

func (s *source) ListChangedFiles(ctx context.Context, req *connect.Request[sourcev1.ListChangedFilesRequest]) (*connect.Response[sourcev1.ListChangedFilesResponse], error) {
	r, err := s.find(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	res := &sourcev1.ListChangedFilesResponse{}
	if req.Msg.Base == req.Msg.Head {
		return connect.NewResponse(res), nil
	}
	if req.Msg.Base == "" || req.Msg.Head == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("base and head are both required"))
	}
	c, _ := s.state()
	for _, sha := range []string{req.Msg.Base, req.Msg.Head} {
		if strings.HasPrefix(sha, "-") || strings.ContainsAny(sha, " \t\n.:") {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a commit", sha))
		}
	}
	dir, err := s.mirror(ctx, c, r)
	if err == nil {
		var out string
		out, err = s.git(ctx, c, r, dir, "diff", "--name-only", "--no-renames", req.Msg.Base, req.Msg.Head, "--")
		if err == nil {
			for _, p := range strings.Split(out, "\n") {
				if p = strings.TrimSpace(p); p != "" {
					res.Paths = append(res.Paths, p)
				}
			}
			slices.Sort(res.Paths)
			if len(res.Paths) > c.MaxChangedFiles {
				res.Paths, res.Truncated = res.Paths[:c.MaxChangedFiles], true
			}
			return connect.NewResponse(res), nil
		}
	}
	// A commit the mirror cannot see (force push, unknown range): everything counts as changed.
	s.log().Debug("changed files unavailable; treating everything as changed", "repository", r.full(), "err", err)
	res.Truncated = true
	return connect.NewResponse(res), nil
}

func (s *source) IssueCloneCredentials(ctx context.Context, req *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	r, err := s.find(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	c, _ := s.state()
	out := &sourcev1.IssueCloneCredentialsResponse{CloneUrl: r.URL, ExpiresAtMs: time.Now().Add(time.Duration(c.CredentialTTL) * time.Second).UnixMilli()}
	if r.SSH {
		kh, err := s.knownHosts(ctx, c, r)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		out.SshPrivateKey, out.SshKnownHosts = c.SSHPrivateKey, kh
		return connect.NewResponse(out), nil
	}
	out.Username, out.Password = c.Username, c.Password
	if out.Username == "" && out.Password != "" {
		out.Username = "git"
	}
	return connect.NewResponse(out), nil
}

func (s *source) GetCIState(_ context.Context, req *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	if _, err := s.find(req.Msg.Repository); err != nil {
		return nil, err
	}
	// Plain git has no CI to ask: never block (wait-for-CI passes at once).
	return connect.NewResponse(&sourcev1.GetCIStateResponse{State: sourcev1.CIState_CI_STATE_NONE}), nil
}

// ReportStatus has nowhere to report: plain git has no statuses. It answers
// with a stable id so callers treat repeated reports as one, and drops them.
func (s *source) ReportStatus(_ context.Context, req *connect.Request[sourcev1.ReportStatusRequest]) (*connect.Response[sourcev1.ReportStatusResponse], error) {
	r := req.Msg
	if _, err := s.find(r.Repository); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(r.Repository + "|" + r.Commit + "|" + r.Kind.String() + "|" + r.Environment + "|" + fmt.Sprint(r.PrNumber)))
	return connect.NewResponse(&sourcev1.ReportStatusResponse{Id: "local_" + hex.EncodeToString(sum[:10])}), nil
}

func (s *source) Poll(ctx context.Context, req *connect.Request[sourcev1.PollRequest]) (*connect.Response[sourcev1.PollResponse], error) {
	r, err := s.find(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	c, _ := s.state()
	cur, first := forge.ReadCursor(req.Msg.Cursor, s.log())
	heads, err := s.heads(ctx, c, r, false)
	if err != nil {
		return nil, err
	}
	refs := req.Msg.Refs
	if len(refs) == 0 {
		if cur.DefaultBranch == "" {
			cur.DefaultBranch = s.defaultBranch(ctx, c, r)
		}
		refs = []string{"refs/heads/" + cur.DefaultBranch}
	}
	res := &sourcev1.PollResponse{}
	for _, ref := range refs {
		full := forge.FullRef(ref)
		old, known := cur.Refs[full]
		sha, ok := heads[full]
		if !ok {
			if known && old.SHA != "" && !first {
				res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_REF_DELETED, Repository: r.full(), Ref: full, Before: old.SHA})
			}
			cur.Refs[full] = forge.Ref{}
			continue
		}
		cur.Refs[full] = forge.Ref{SHA: sha}
		if first || !known || old.SHA == sha {
			continue
		}
		ev := &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: r.full(), Ref: full, Commit: sha, Before: old.SHA, Created: old.SHA == ""}
		if dir, err := s.mirror(ctx, c, r); err == nil {
			if out, err := s.git(ctx, c, r, dir, "log", "-1", "--format=%an%x00%B", sha, "--"); err == nil {
				ev.Author, ev.Message, _ = strings.Cut(strings.TrimSpace(out), "\x00")
			}
		}
		res.Events = append(res.Events, ev)
	}
	res.Cursor, _ = json.Marshal(cur)
	return connect.NewResponse(res), nil
}
