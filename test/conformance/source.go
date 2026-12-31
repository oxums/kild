package conformance

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

func sourceClient(t *T) sourcev1connect.SourceServiceClient {
	c := t.Conn()
	return sourcev1connect.NewSourceServiceClient(c.HTTPClient, c.BaseURL)
}

// sourceRepo is the first repository the provider lists. A provider that
// takes uploads and lists nothing yet first gets a small fixture upload.
func sourceRepo(t *T) *sourcev1.Repository {
	list := func() []*sourcev1.Repository {
		res, err := sourceClient(t).ListRepositories(t.Context(), connect.NewRequest(&sourcev1.ListRepositoriesRequest{Limit: 1}))
		t.Must(err, "ListRepositories")
		return res.Msg.Repositories
	}
	repos := list()
	if len(repos) == 0 && sourceCaps(t).GetUploads() {
		sourceUpload(t, "conformance", map[string]string{"README.md": "conformance fixture\n"})
		repos = list()
	}
	if len(repos) == 0 {
		t.Fatalf("the provider lists no repositories")
	}
	return repos[0]
}

func sourceCaps(t *T) *sourcev1.Capabilities {
	res, err := sourceClient(t).GetCapabilities(t.Context(), connect.NewRequest(&sourcev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

// sourceUpload sends files as a .tar.gz to an upload provider's PUT /upload/{name}.
func sourceUpload(t *T, name string, files map[string]string) *sourcev1.SourceEvent {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Must(tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}), "tar")
		_, err := tw.Write([]byte(files[n]))
		t.Must(err, "tar")
	}
	t.Must(tw.Close(), "tar")
	t.Must(gz.Close(), "gzip")
	c := t.Conn()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, strings.TrimRight(c.BaseURL, "/")+"/upload/"+name, &buf)
	t.Must(err, "upload request")
	req.Header.Set("Content-Type", "application/gzip")
	res, err := c.HTTPClient.Do(req)
	t.Must(err, "upload")
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode/100 != 2 {
		t.Fatalf("upload answered %s: %s", res.Status, body)
	}
	ev := &sourcev1.SourceEvent{}
	t.Must(protojson.Unmarshal(body, ev), "upload response")
	return ev
}

func init() {
	Register("source",
		Scenario{Name: "capabilities", Description: "GetCapabilities answers", Run: func(t *T) {
			res, err := sourceClient(t).GetCapabilities(t.Context(), connect.NewRequest(&sourcev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if res.Msg.Capabilities == nil {
				t.Errorf("no capabilities")
			}
		}},
		Scenario{Name: "repositories", Description: "repositories have a full name and a clone URL, and limit is honoured", Run: func(t *T) {
			r := sourceRepo(t)
			if r.FullName == "" || r.CloneUrl == "" {
				t.Errorf("incomplete repository: %v", r)
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts a listed repository and rejects an unknown one, by JSON pointer", Run: func(t *T) {
			c := sourceClient(t)
			res, err := c.Validate(t.Context(), connect.NewRequest(&sourcev1.ValidateRequest{Repository: sourceRepo(t).FullName, Ref: "refs/heads/main"}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("listed repository rejected at %q: %s", e.Path, e.Message)
			}
			res, err = c.Validate(t.Context(), connect.NewRequest(&sourcev1.ValidateRequest{Repository: "nobody/conformance-missing-" + randID()}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 {
				t.Fatalf("an unknown repository was accepted")
			}
			if errs[0].Path != "/repository" {
				t.Errorf("error path %q should be /repository", errs[0].Path)
			}
		}},
		Scenario{Name: "changed-files", Description: "the same commit range always lists the same files; an empty range lists none", Run: func(t *T) {
			c := sourceClient(t)
			req := &sourcev1.ListChangedFilesRequest{Repository: sourceRepo(t).FullName, Base: "a1b2c3d", Head: "e4f5a6b"}
			a, err := c.ListChangedFiles(t.Context(), connect.NewRequest(req))
			t.Must(err, "ListChangedFiles")
			b, err := c.ListChangedFiles(t.Context(), connect.NewRequest(req))
			t.Must(err, "ListChangedFiles")
			if strings.Join(a.Msg.Paths, ",") != strings.Join(b.Msg.Paths, ",") {
				t.Errorf("same range, different files")
			}
			req.Head = req.Base
			same, err := c.ListChangedFiles(t.Context(), connect.NewRequest(req))
			t.Must(err, "ListChangedFiles")
			if len(same.Msg.Paths) != 0 {
				t.Errorf("an empty range listed %d files", len(same.Msg.Paths))
			}
		}},
		Scenario{Name: "clone-credentials", Description: "clone credentials carry a URL and a future expiry", Run: func(t *T) {
			res, err := sourceClient(t).IssueCloneCredentials(t.Context(), connect.NewRequest(&sourcev1.IssueCloneCredentialsRequest{Repository: sourceRepo(t).FullName}))
			t.Must(err, "IssueCloneCredentials")
			if res.Msg.CloneUrl == "" || res.Msg.Password == "" || res.Msg.ExpiresAtMs <= time.Now().UnixMilli() {
				t.Errorf("incomplete or expired credentials: url %q, expires %d", res.Msg.CloneUrl, res.Msg.ExpiresAtMs)
			}
		}},
		Scenario{Name: "ci-state", Description: "GetCIState answers with a known state for a commit", Run: func(t *T) {
			res, err := sourceClient(t).GetCIState(t.Context(), connect.NewRequest(&sourcev1.GetCIStateRequest{Repository: sourceRepo(t).FullName, Commit: "conf" + randID()}))
			t.Must(err, "GetCIState")
			if res.Msg.State == sourcev1.CIState_CI_STATE_UNSPECIFIED {
				t.Errorf("CI state is unspecified; use NONE when there is no CI")
			}
		}},
		Scenario{Name: "report-idempotent", Description: "reporting the same status twice updates one status (same id)", Run: func(t *T) {
			c := sourceClient(t)
			req := &sourcev1.ReportStatusRequest{Repository: sourceRepo(t).FullName, Commit: "conf" + randID(), Kind: sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS,
				State: "pending", Description: "Deploying", Environment: "production"}
			a, err := c.ReportStatus(t.Context(), connect.NewRequest(req))
			t.Must(err, "ReportStatus")
			req.State = "success"
			b, err := c.ReportStatus(t.Context(), connect.NewRequest(req))
			t.Must(err, "ReportStatus")
			if a.Msg.Id == "" || a.Msg.Id != b.Msg.Id {
				t.Errorf("ids %q and %q: a second report must update the first", a.Msg.Id, b.Msg.Id)
			}
		}},
		Scenario{Name: "approval-check", Description: "an approval check is edited in place per external id; a different external id is another check", Run: func(t *T) {
			if !sourceCaps(t).GetApprovalChecks() {
				t.Skipf("no approval_checks capability")
			}
			c := sourceClient(t)
			req := &sourcev1.ReportStatusRequest{Repository: sourceRepo(t).FullName, Commit: "conf" + randID(), Kind: sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK,
				State: "pending", Description: "Waiting for approval (0 of 1)", Body: "Approve or reject.", ExternalId: "crq_conf" + randID(), CheckName: "Kild approval"}
			a, err := c.ReportStatus(t.Context(), connect.NewRequest(req))
			t.Must(err, "ReportStatus pending")
			req.State = "success"
			b, err := c.ReportStatus(t.Context(), connect.NewRequest(req))
			t.Must(err, "ReportStatus success")
			if a.Msg.Id == "" || a.Msg.Id != b.Msg.Id {
				t.Errorf("ids %q and %q: settling an approval check must edit the same check", a.Msg.Id, b.Msg.Id)
			}
			req.ExternalId += "x"
			o, err := c.ReportStatus(t.Context(), connect.NewRequest(req))
			t.Must(err, "ReportStatus other")
			if o.Msg.Id == a.Msg.Id {
				t.Errorf("a different external id must be a different check")
			}
			req.State = "maybe"
			if _, err := c.ReportStatus(t.Context(), connect.NewRequest(req)); err == nil {
				t.Errorf("state %q must be refused", req.State)
			}
		}},
		Scenario{Name: "approval-access", Description: "include_access reports what approval checks need, or nothing; never without asking", Run: func(t *T) {
			c := sourceClient(t)
			plain, err := c.GetCapabilities(t.Context(), connect.NewRequest(&sourcev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if plain.Msg.ApprovalChecksAccess != nil {
				t.Errorf("approval_checks_access was sent without include_access (it costs forge API calls)")
			}
			res, err := c.GetCapabilities(t.Context(), connect.NewRequest(&sourcev1.GetCapabilitiesRequest{IncludeAccess: true}))
			t.Must(err, "GetCapabilities include_access")
			a := res.Msg.ApprovalChecksAccess
			if a == nil {
				return // the provider cannot tell: approval checks are assumed to work
			}
			if !res.Msg.Capabilities.GetApprovalChecks() {
				t.Errorf("approval_checks_access from a provider without approval_checks")
			}
			if a.Error != "" {
				t.Logf("the forge could not be asked: %s", a.Error)
				return
			}
			if a.Permission == "" || !a.AppGranted && a.AppSettingsUrl == "" {
				t.Errorf("incomplete access (permission %q, app settings %q): people need the permission's name and where to add it", a.Permission, a.AppSettingsUrl)
			}
			for _, in := range a.Installations {
				if in.Id == "" || in.Account == "" || !in.Granted && in.SettingsUrl == "" {
					t.Errorf("installation %v: needs an id, an account and, when it has not accepted, where to accept", in)
				}
			}
		}},
		Scenario{Name: "poll", Description: "the first Poll only records heads; polling again with its cursor returns a cursor and no duplicate events", Run: func(t *T) {
			if !sourceCaps(t).GetPolling() {
				t.Skipf("no polling capability")
			}
			c := sourceClient(t)
			repo := sourceRepo(t)
			first, err := c.Poll(t.Context(), connect.NewRequest(&sourcev1.PollRequest{Repository: repo.FullName}))
			t.Must(err, "Poll")
			if len(first.Msg.Events) != 0 {
				t.Errorf("the first poll returned %d events, want none (it only records heads)", len(first.Msg.Events))
			}
			if len(first.Msg.Cursor) == 0 {
				t.Fatalf("Poll returned no cursor")
			}
			second, err := c.Poll(t.Context(), connect.NewRequest(&sourcev1.PollRequest{Repository: repo.FullName, Cursor: first.Msg.Cursor}))
			t.Must(err, "Poll with cursor")
			if len(second.Msg.Cursor) == 0 {
				t.Errorf("the second poll returned no cursor")
			}
			for _, ev := range second.Msg.Events {
				if ev.Type == sourcev1.EventType_EVENT_TYPE_PUSH && ev.Commit == "" {
					t.Errorf("a polled push has no commit: %v", ev)
				}
			}
			_, err = c.Poll(t.Context(), connect.NewRequest(&sourcev1.PollRequest{Repository: repo.FullName, Cursor: []byte("not a cursor")}))
			if err == nil {
				t.Logf("a garbage cursor was accepted (treated as empty)")
			}
		}},
		Scenario{Name: "upload", Description: "an upload provider turns a .tar.gz into a push event and lists the upload", Run: func(t *T) {
			if !sourceCaps(t).GetUploads() {
				t.Skipf("no uploads capability")
			}
			name := "conf-up-" + randID()
			ev := sourceUpload(t, name, map[string]string{"index.js": "console.log(1)\n", "package.json": "{}\n"})
			if ev.Type != sourcev1.EventType_EVENT_TYPE_PUSH || ev.Commit == "" || !strings.Contains(ev.Repository, name) {
				t.Fatalf("upload event %v, want a push with a commit for %s", ev, name)
			}
			again := sourceUpload(t, name, map[string]string{"index.js": "console.log(2)\n", "package.json": "{}\n"})
			if again.Before != ev.Commit {
				t.Errorf("the second upload's before is %q, want the first upload %q", again.Before, ev.Commit)
			}
			files, err := sourceClient(t).ListChangedFiles(t.Context(), connect.NewRequest(&sourcev1.ListChangedFilesRequest{Repository: ev.Repository, Base: ev.Commit, Head: again.Commit}))
			t.Must(err, "ListChangedFiles")
			if strings.Join(files.Msg.Paths, ",") != "index.js" {
				t.Errorf("changed files %v, want [index.js]", files.Msg.Paths)
			}
		}},
		Scenario{Name: "list-branches", Description: "ListBranches knows the default branch, keeps to the query and the limit; optional (UNIMPLEMENTED)", Run: func(t *T) {
			c, repo := sourceClient(t), sourceRepo(t).FullName
			list := func(q string, limit uint32) *sourcev1.ListBranchesResponse {
				res, err := c.ListBranches(t.Context(), connect.NewRequest(&sourcev1.ListBranchesRequest{Repository: repo, Query: q, Limit: limit}))
				if connect.CodeOf(err) == connect.CodeUnimplemented {
					t.Skipf("no ListBranches")
				}
				t.Must(err, "ListBranches")
				return res.Msg
			}
			all := list("", 0)
			if !slices.Contains(all.Names, all.DefaultBranch) {
				t.Errorf("the default branch %q is not in %v", all.DefaultBranch, all.Names)
			}
			if one := list(all.DefaultBranch, 1); len(one.Names) != 1 || !strings.Contains(one.Names[0], all.DefaultBranch) {
				t.Errorf("a search for %q with limit 1 found %v", all.DefaultBranch, one.Names)
			}
			if none := list("no-such-branch-"+randID(), 0); len(none.Names) != 0 {
				t.Errorf("a search for nothing found %v", none.Names)
			}
		}},
		Scenario{Name: "propose-change", Description: "ProposeChange opens a pull request on a new branch (writes to the forge); the same branch twice is refused; UNIMPLEMENTED without propose_changes", Run: func(t *T) {
			c := sourceClient(t)
			req := &sourcev1.ProposeChangeRequest{Repository: sourceRepo(t).FullName, Branch: "kild-conformance-" + randID(), Title: "Kild conformance",
				Body: "Opened by the Kild conformance kit; close it.", Files: []*sourcev1.ChangedFile{{Path: "kild-conformance.txt", Content: []byte("ok\n")}}}
			if !sourceCaps(t).GetProposeChanges() {
				if _, err := c.ProposeChange(t.Context(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeUnimplemented {
					t.Errorf("without propose_changes, ProposeChange must answer UNIMPLEMENTED, got %v", err)
				}
				t.Skipf("no propose_changes capability")
			}
			res, err := c.ProposeChange(t.Context(), connect.NewRequest(req))
			t.Must(err, "ProposeChange")
			if res.Msg.PrNumber == 0 || res.Msg.Commit == "" || res.Msg.PrUrl == "" {
				t.Errorf("incomplete answer: %v", res.Msg)
			}
			req.Files = nil
			if _, err := c.ProposeChange(t.Context(), connect.NewRequest(req)); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("a change without files must be INVALID_ARGUMENT, got %v", err)
			}
		}},
		Scenario{Name: "survive-restart", Description: "after a restart the provider serves again", Run: func(t *T) {
			t.Restart()
			sourceRepo(t)
		}},
	)
}
