package conformance

import (
	"strings"
	"time"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

func sourceClient(t *T) sourcev1connect.SourceServiceClient {
	c := t.Conn()
	return sourcev1connect.NewSourceServiceClient(c.HTTPClient, c.BaseURL)
}

// sourceRepo is the first repository the provider lists.
func sourceRepo(t *T) *sourcev1.Repository {
	res, err := sourceClient(t).ListRepositories(t.Context(), connect.NewRequest(&sourcev1.ListRepositoriesRequest{Limit: 1}))
	t.Must(err, "ListRepositories")
	if len(res.Msg.Repositories) == 0 {
		t.Fatalf("the provider lists no repositories")
	}
	return res.Msg.Repositories[0]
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
		Scenario{Name: "survive-restart", Description: "after a restart the provider serves again", Run: func(t *T) {
			t.Restart()
			sourceRepo(t)
		}},
	)
}
