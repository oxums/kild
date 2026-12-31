// Package fake is g/fake: a source provider for a pretend forge. It lists
// repositories, parses a simple signed webhook format, invents plausible
// changed files and CI runs (deterministic per commit), issues short-lived
// clone credentials and records status reports. For dev mode, UI work and tests.
//
// Polled branch heads move every pollChangeSeconds, so Poll yields a push now
// and then.
//
// Webhook format: header x-kild-event: push | delete | pull_request | ci | approval | access, optional
// x-kild-delivery: <id>, optional
// x-kild-signature: sha256=<hex HMAC-SHA256 of the body with webhookSecret>,
// and a JSON body {"repository","ref","commit","before","author","message",
// "pr":{"number","action","fromFork"},"state"}. access sets what the pretend
// forge granted for approval checks ({"appGranted","installationGranted"},
// GitHub's checks: write) and yields EVENT_TYPE_ACCESS_CHANGED.
package fake

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "g/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Owner           string    `json:"owner"`
	Repositories    []string  `json:"repositories"`
	ForgeURL        string    `json:"forgeUrl"`
	DefaultBranch   string    `json:"defaultBranch"`
	CISeconds       float64   `json:"ciSeconds"`
	MaxChangedFiles int       `json:"maxChangedFiles"`
	TokenTTLSeconds int       `json:"tokenTTLSeconds"`
	WebhookSecret   string    `json:"webhookSecret"`
	PollChangeSecs  float64   `json:"pollChangeSeconds"`
	Chaos           sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake source provider",
  "properties": {
    "owner": {"type": "string", "default": "acme", "minLength": 1, "maxLength": 39, "title": "Owner", "x-ui": {"group": "Forge", "order": 1}},
    "repositories": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": ["web", "api", "worker", "docs"], "uniqueItems": true,
      "title": "Repositories", "x-ui": {"group": "Forge", "order": 2, "widget": "tags"}},
    "forgeUrl": {"type": "string", "default": "https://git.example.com", "minLength": 1, "title": "Forge URL", "x-ui": {"group": "Forge", "order": 3, "widget": "url"}},
    "defaultBranch": {"type": "string", "default": "main", "minLength": 1, "title": "Default branch", "x-ui": {"group": "Forge", "order": 4}},
    "webhookSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Webhook secret",
      "description": "When set, webhooks must carry x-kild-signature: sha256=<HMAC of the body>.", "x-ui": {"group": "Forge", "order": 5, "widget": "password"}},
    "ciSeconds": {"type": "number", "default": 20, "minimum": 0, "maximum": 86400, "title": "CI duration",
      "description": "How long a commit's CI stays pending after it is first asked about.", "x-ui": {"group": "Simulation", "order": 10, "unit": "s"}},
    "maxChangedFiles": {"type": "integer", "default": 300, "minimum": 1, "maximum": 100000, "title": "Changed files cap",
      "description": "Diffs longer than this come back truncated, like real forges.", "x-ui": {"group": "Simulation", "order": 11, "advanced": true}},
    "pollChangeSeconds": {"type": "number", "default": 300, "minimum": 1, "maximum": 86400, "title": "Branch head lifetime",
      "description": "Polled branch heads move to a new commit this often.", "x-ui": {"group": "Simulation", "order": 13, "unit": "s", "advanced": true}},
    "tokenTTLSeconds": {"type": "integer", "default": 3600, "minimum": 60, "maximum": 86400, "title": "Clone token lifetime",
      "x-ui": {"group": "Simulation", "order": 12, "unit": "s", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	s := &source{env: env, chaos: sim.NewChaotic(env), firstSeen: map[string]time.Time{}, reports: map[string]*sourcev1.ReportStatusRequest{}}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "source", Version: "0.1.0", DisplayName: "Fake forge", Icon: "git-branch",
			Description:    "A pretend git forge with repositories, webhooks and CI. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"source": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			c, err := s.cfg.Set(raw)
			if err != nil {
				return err
			}
			s.chaos.Apply(c.Chaos)
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(sourcev1connect.NewSourceServiceHandler(s, opts...))
		},
		Health: s.chaos.Health,
		Close:  s.chaos.Stop,
	}, nil
}

type source struct {
	sourcev1connect.UnimplementedSourceServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu        sync.Mutex
	firstSeen map[string]time.Time                     // commit → when CI was first asked about
	reports   map[string]*sourcev1.ReportStatusRequest // by report id
	noApp     bool                                     // access: the pretend App lacks checks: write
	noInst    bool                                     // access: its installation has not accepted it
}

// access is what the pretend forge granted for approval checks, shaped like GitHub's.
func (s *source) access() *sourcev1.ApprovalChecksAccess {
	c := s.cfg.Get()
	base := strings.TrimRight(c.ForgeURL, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	return &sourcev1.ApprovalChecksAccess{Permission: "checks: write", AppName: "Fake forge", AppGranted: !s.noApp,
		AppSettingsUrl: base + "/settings/apps/kild/permissions",
		Installations: []*sourcev1.InstallationAccess{{Id: "1", Account: c.Owner, Organization: true, Granted: !s.noInst,
			SettingsUrl: base + "/organizations/" + c.Owner + "/settings/installations/1"}}}
}

// repo resolves "web", "acme/web" or a clone/web URL to the repository name, or "".
func (s *source) repo(ref string) string {
	c := s.cfg.Get()
	ref = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(ref), "/"), ".git")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		owner := ref[:i]
		if j := strings.LastIndex(owner, "/"); j >= 0 {
			owner = owner[j+1:]
		}
		if owner != c.Owner {
			return ""
		}
		ref = ref[i+1:]
	}
	if slices.Contains(c.Repositories, ref) {
		return ref
	}
	return ""
}

func (s *source) repository(name string) *sourcev1.Repository {
	c := s.cfg.Get()
	base := strings.TrimRight(c.ForgeURL, "/") + "/" + c.Owner + "/" + name
	return &sourcev1.Repository{Id: fmt.Sprintf("%d", sim.Seed(c.Owner+"/"+name)%1_000_000_000), FullName: c.Owner + "/" + name,
		CloneUrl: base + ".git", DefaultBranch: c.DefaultBranch, Private: sim.Seed(name)%3 == 0, WebUrl: base}
}

func (s *source) mustRepo(ref string) (string, error) {
	if name := s.repo(ref); name != "" {
		return name, nil
	}
	return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("no repository %q", ref))
}

func (s *source) GetCapabilities(_ context.Context, req *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	res := &sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{
		Webhooks: true, Polling: true, CiState: true, CommitStatus: true, Deployments: true, PrComments: true, PullRequests: true, ApprovalChecks: true, ProposeChanges: true,
	}}
	if req.Msg.IncludeAccess {
		res.ApprovalChecksAccess = s.access()
	}
	return connect.NewResponse(res), nil
}

func (s *source) Validate(_ context.Context, req *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	d := &componentv1.Diagnostics{}
	if s.repo(req.Msg.Repository) == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/repository", Code: "not_found",
			Message: fmt.Sprintf("no repository %q under %s", req.Msg.Repository, s.cfg.Get().Owner)})
	}
	if req.Msg.Ref == "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/ref", Code: "missing", Message: "no ref: the default branch is used"})
	}
	return connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d}), nil
}

func (s *source) ListRepositories(_ context.Context, req *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	q := strings.ToLower(req.Msg.Query)
	res := &sourcev1.ListRepositoriesResponse{}
	for _, name := range s.cfg.Get().Repositories {
		if q != "" && !strings.Contains(strings.ToLower(name), q) {
			continue
		}
		if req.Msg.Limit > 0 && len(res.Repositories) >= int(req.Msg.Limit) {
			break
		}
		res.Repositories = append(res.Repositories, s.repository(name))
	}
	return connect.NewResponse(res), nil
}

// ListBranches knows the default branch and two more.
func (s *source) ListBranches(_ context.Context, req *connect.Request[sourcev1.ListBranchesRequest]) (*connect.Response[sourcev1.ListBranchesResponse], error) {
	if _, err := s.mustRepo(req.Msg.Repository); err != nil {
		return nil, err
	}
	def := s.cfg.Get().DefaultBranch
	m := forge.NewMatcher(req.Msg)
	for _, b := range []string{def, "develop", "release/1.x"} {
		if !m.Add(b) {
			break
		}
	}
	return connect.NewResponse(&sourcev1.ListBranchesResponse{Names: m.Names, DefaultBranch: def, More: m.More}), nil
}

type hook struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Commit     string `json:"commit"`
	Before     string `json:"before"`
	Author     string `json:"author"`
	Message    string `json:"message"`
	State      string `json:"state"` // ci: "success" | "failure" | "pending"
	PR         *struct {
		Number   uint32 `json:"number"`
		Action   string `json:"action"` // opened | synchronize | updated | closed
		FromFork bool   `json:"fromFork"`
	} `json:"pr"`
	// approval: a click on an approval check (x-kild-event: approval).
	ExternalID string `json:"externalId"`
	Approve    bool   `json:"approve"`
	SenderID   string `json:"senderId"`
	CanWrite   bool   `json:"canWrite"`
	// access (x-kild-event: access): what the pretend forge granted; absent fields stay.
	AppGranted          *bool `json:"appGranted"`
	InstallationGranted *bool `json:"installationGranted"`
}

func (s *source) ParseWebhook(_ context.Context, req *connect.Request[sourcev1.ParseWebhookRequest]) (*connect.Response[sourcev1.ParseWebhookResponse], error) {
	h := map[string]string{}
	for k, v := range req.Msg.Headers {
		h[strings.ToLower(k)] = v
	}
	if secret := s.cfg.Get().WebhookSecret; secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(req.Msg.Body)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(h["x-kild-signature"]), []byte(want)) {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("webhook signature missing or wrong"))
		}
	}
	var b hook
	if err := json.Unmarshal(req.Msg.Body, &b); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("webhook body: %w", err))
	}
	ev := &sourcev1.SourceEvent{Repository: b.Repository, Ref: b.Ref, Commit: b.Commit, Before: b.Before, Author: b.Author, Message: b.Message,
		DeliveryId: h["x-kild-delivery"]}
	if name := s.repo(b.Repository); name != "" {
		ev.Repository = s.cfg.Get().Owner + "/" + name
	}
	switch h["x-kild-event"] {
	case "push":
		ev.Type = sourcev1.EventType_EVENT_TYPE_PUSH
	case "delete":
		ev.Type, ev.Commit = sourcev1.EventType_EVENT_TYPE_REF_DELETED, ""
	case "pull_request":
		if b.PR == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pull_request webhook without pr"))
		}
		ev.PrNumber, ev.PrFromFork = b.PR.Number, b.PR.FromFork
		switch b.PR.Action {
		case "opened", "reopened":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_OPENED
		case "synchronize", "updated", "edited":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_UPDATED
		case "closed":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_CLOSED
		default:
			return connect.NewResponse(&sourcev1.ParseWebhookResponse{}), nil
		}
	case "ci":
		ev.Type = sourcev1.EventType_EVENT_TYPE_CI_FINISHED
		ev.CiState = map[string]sourcev1.CIState{"success": sourcev1.CIState_CI_STATE_SUCCESS, "failure": sourcev1.CIState_CI_STATE_FAILURE,
			"pending": sourcev1.CIState_CI_STATE_PENDING}[b.State]
	case "approval":
		if b.ExternalID == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("approval webhook without externalId"))
		}
		ev.Type, ev.ExternalId, ev.Approve, ev.SenderId, ev.SenderCanWrite = sourcev1.EventType_EVENT_TYPE_APPROVAL, b.ExternalID, b.Approve, b.SenderID, b.CanWrite
	case "access":
		s.mu.Lock()
		if b.AppGranted != nil {
			s.noApp = !*b.AppGranted
		}
		if b.InstallationGranted != nil {
			s.noInst = !*b.InstallationGranted
		}
		s.mu.Unlock()
		return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{
			{Type: sourcev1.EventType_EVENT_TYPE_ACCESS_CHANGED, DeliveryId: h["x-kild-delivery"]}}}), nil
	default: // events we do not act on (stars, issues…)
		return connect.NewResponse(&sourcev1.ParseWebhookResponse{}), nil
	}
	return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{ev}}), nil
}

var filePool = []string{
	"package.json", "package-lock.json", "README.md", "src/index.ts", "src/server.ts", "src/routes/users.ts", "src/routes/orders.ts",
	"src/lib/db.ts", "src/components/Button.tsx", "src/components/Canvas.tsx", "api/handlers/orders.go", "api/main.go", "go.mod",
	"docs/setup.md", "Dockerfile", ".github/workflows/ci.yml", "migrations/0007_add_index.sql", "public/logo.svg", "tests/orders.test.ts",
}

func (s *source) ListChangedFiles(_ context.Context, req *connect.Request[sourcev1.ListChangedFilesRequest]) (*connect.Response[sourcev1.ListChangedFilesResponse], error) {
	if _, err := s.mustRepo(req.Msg.Repository); err != nil {
		return nil, err
	}
	res := &sourcev1.ListChangedFilesResponse{}
	if req.Msg.Base == req.Msg.Head {
		return connect.NewResponse(res), nil
	}
	limit := s.cfg.Get().MaxChangedFiles
	h := sim.Seed(req.Msg.Base + ".." + req.Msg.Head)
	n := 1 + int(h%12)
	if h%10 == 0 { // one diff in ten is a big refactor
		n = limit + 50
	}
	if n > limit {
		n, res.Truncated = limit, true
	}
	for i := 0; i < n; i++ {
		p := filePool[(int(h>>8)+i*7)%len(filePool)]
		if i >= len(filePool) {
			p = fmt.Sprintf("src/generated/module_%04d.ts", i)
		}
		res.Paths = append(res.Paths, p)
	}
	slices.Sort(res.Paths)
	res.Paths = slices.Compact(res.Paths)
	return connect.NewResponse(res), nil
}

func (s *source) IssueCloneCredentials(_ context.Context, req *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	name, err := s.mustRepo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	tok := make([]byte, 20)
	_, _ = rand.Read(tok)
	ttl := time.Duration(s.cfg.Get().TokenTTLSeconds) * time.Second
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: s.repository(name).CloneUrl, Username: "x-access-token",
		Password: "kfk_" + hex.EncodeToString(tok), ExpiresAtMs: time.Now().Add(ttl).UnixMilli()}), nil
}

func (s *source) GetCIState(_ context.Context, req *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	name, err := s.mustRepo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	if req.Msg.Commit == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("commit is required"))
	}
	key := name + "@" + req.Msg.Commit
	s.mu.Lock()
	first, ok := s.firstSeen[key]
	if !ok {
		first = time.Now()
		s.firstSeen[key] = first
	}
	s.mu.Unlock()
	done := time.Since(first) >= time.Duration(s.cfg.Get().CISeconds*float64(time.Second))
	last := req.Msg.Commit[len(req.Msg.Commit)-1]
	fails := strings.ContainsRune("0123", rune(last))
	state := func(failing bool) sourcev1.CIState {
		switch {
		case !done:
			return sourcev1.CIState_CI_STATE_PENDING
		case failing:
			return sourcev1.CIState_CI_STATE_FAILURE
		}
		return sourcev1.CIState_CI_STATE_SUCCESS
	}
	web := s.repository(name).WebUrl + "/actions/runs/" + req.Msg.Commit[:min(7, len(req.Msg.Commit))]
	res := &sourcev1.GetCIStateResponse{State: state(fails), Checks: []*sourcev1.Check{
		{Name: "build", State: state(false), Url: web + "/build"},
		{Name: "test", State: state(fails), Url: web + "/test"},
	}}
	if sim.Seed(req.Msg.Commit)%2 == 0 {
		res.Checks = append(res.Checks, &sourcev1.Check{Name: "lint", State: state(false), Url: web + "/lint"})
	}
	return connect.NewResponse(res), nil
}

func (s *source) ReportStatus(_ context.Context, req *connect.Request[sourcev1.ReportStatusRequest]) (*connect.Response[sourcev1.ReportStatusResponse], error) {
	r := req.Msg
	name, err := s.mustRepo(r.Repository)
	if err != nil {
		return nil, err
	}
	if r.Kind == sourcev1.ReportKind_REPORT_KIND_UNSPECIFIED {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("kind is required"))
	}
	if r.Kind == sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK && (r.Commit == "" || r.ExternalId == "" ||
		!slices.Contains([]string{"pending", "success", "failure", "neutral"}, r.State)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("an approval check needs commit, external_id and a state of pending, success, failure or neutral"))
	}
	if a := s.access(); r.Kind == sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK && (!a.AppGranted || !a.Installations[0].Granted) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("create the approval check: the forge refused (403): the App lacks checks: write, or its installation has not accepted it"))
	}
	// One status per (repo, commit, kind, environment): later reports update it, like forge APIs do.
	id := fmt.Sprintf("st_%012x", sim.Seed(strings.Join([]string{name, r.Commit, r.Kind.String(), r.Environment, r.ExternalId}, "|"))&0xffffffffffff)
	s.mu.Lock()
	s.reports[id] = r
	s.mu.Unlock()
	s.env.Logger.Info("status reported", "id", id, "repository", name, "kind", r.Kind.String(), "state", r.State)
	return connect.NewResponse(&sourcev1.ReportStatusResponse{Id: id}), nil
}

// head is a branch's pretend head commit: it moves every pollChangeSeconds.
func (s *source) head(repo, ref string) string {
	period := max(1, int64(s.cfg.Get().PollChangeSecs))
	return fmt.Sprintf("%040x", sim.Seed(fmt.Sprintf("%s|%s|%d", repo, ref, time.Now().Unix()/period)))[:40]
}

func (s *source) Poll(_ context.Context, req *connect.Request[sourcev1.PollRequest]) (*connect.Response[sourcev1.PollResponse], error) {
	name, err := s.mustRepo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	seen := map[string]string{}
	if len(req.Msg.Cursor) > 0 {
		if err := json.Unmarshal(req.Msg.Cursor, &seen); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("cursor is not one this provider returned: %w; poll again with an empty cursor", err))
		}
	}
	refs := req.Msg.Refs
	if len(refs) == 0 {
		refs = []string{"refs/heads/" + s.cfg.Get().DefaultBranch}
	}
	res := &sourcev1.PollResponse{}
	now := map[string]string{}
	for _, ref := range refs {
		head := s.head(name, ref)
		now[ref] = head
		if before, ok := seen[ref]; ok && before != head {
			res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: s.cfg.Get().Owner + "/" + name,
				Ref: ref, Commit: head, Before: before, Author: "fake-bot", Message: "Polled change"})
		}
	}
	res.Cursor, _ = json.Marshal(now)
	return connect.NewResponse(res), nil
}

// ProposeChange pretends to commit the files on a new branch and open a pull
// request: the commit and number are derived from the change, so reruns of a
// test get the same ones. The pull_request webhook is the caller's to send,
// as with every other event of this forge.
func (s *source) ProposeChange(_ context.Context, req *connect.Request[sourcev1.ProposeChangeRequest]) (*connect.Response[sourcev1.ProposeChangeResponse], error) {
	m := req.Msg
	name, err := s.mustRepo(m.Repository)
	if err != nil {
		return nil, err
	}
	if m.Branch == "" || len(m.Files) == 0 || m.Title == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a proposed change needs a branch, a title and at least one file"))
	}
	base := m.BaseBranch
	if base == "" {
		base = s.cfg.Get().DefaultBranch
	}
	h := sha256.New()
	for _, f := range m.Files {
		_, _ = fmt.Fprintf(h, "%s\x00%t\x00%s\x00", f.Path, f.Deleted, f.Content)
	}
	commit := fmt.Sprintf("%x", h.Sum([]byte(name+"|"+m.Branch)))[:40]
	number := uint32(sim.Seed(name+"|"+m.Branch)%9000) + 1000
	web := s.repository(name).WebUrl
	s.env.Logger.Info("pull request proposed", "repository", name, "branch", m.Branch, "files", len(m.Files), "number", number)
	return connect.NewResponse(&sourcev1.ProposeChangeResponse{Commit: commit, PrNumber: number,
		PrUrl: fmt.Sprintf("%s/pull/%d", web, number), BaseCommit: s.head(name, "refs/heads/"+base)}), nil
}
