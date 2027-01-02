// Package previews is PR environments (docs/07-build-and-source.md "PR
// environments", D15, D16): a pull request on a repository that a project's
// base environment follows creates a preview environment, a copy of the base
// with its own domains; pushes to the PR redeploy it; merging or closing it
// tears it down. Pull requests from forks never deploy on their own: a
// maintainer approves each head commit, and the preview then builds without
// the base's secrets and without a build cache.
//
// Designs followed (cited in the P2 report):
//   - Railway PR environments: created from a base environment when a PR
//     opens on a connected repository, deleted when it is merged or closed;
//     bot PRs opt-in.
//   - Vercel and Render previews: one comment on the PR, edited in place,
//     with each service's status and URL; previews under a separate domain
//     zone so cookies are never shared with production.
//   - Heroku review apps: a cap on concurrent review apps, and teardown on close.
//   - GitHub's fork model ("Approving workflow runs from public forks",
//     pull_request vs pull_request_target): code from forks runs only after
//     a maintainer approves it, never sees secrets, and a new push needs a
//     new approval.
//
// Same-repository PRs redeploy through the ordinary push path: the preview's
// services follow the PR's branch, so watch paths, wait for CI and skip
// markers behave as in any environment. Fork pushes never arrive as pushes
// to the base repository, and fork previews have deploy on push off.
package previews

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/envs"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/store"
	sourcev1 "github.com/oxums/kild/gen/kild/source/v1"
	"github.com/oxums/kild/gen/kild/source/v1/sourcev1connect"
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject)

var (
	SetEnabled = config.NewBool("previews.enabled", false, scoped, config.GroupOf("Previews"),
		config.Desc("PR environments", "Create a preview environment for every pull request on a repository the base environment follows, and remove it when the pull request is merged or closed."))
	SetBase = config.NewString("previews.base_environment", "production", scoped, config.GroupOf("Previews"),
		config.Desc("Base environment", "The environment previews copy (by name). Its services that follow the pull request's repository build the pull request's branch; the others run as they are."))
	setName = config.NewString("previews.name_template", "pr-{number}", scoped, config.GroupOf("Previews"),
		config.Desc("Preview name", "Name of a preview environment; {number} is the pull request number. Also the suffix of its generated domains."))
	setZone = config.NewString("previews.domain_zone", "", scoped, config.GroupOf("Previews"),
		config.Desc("Preview domain zone", "Generated domains of previews move under this zone, e.g. preview.example.dev → web-pr-12.preview.example.dev. "+
			"Use a domain that is not a subdomain of your production domain, so previews can never read production cookies. Empty: the base's own zone."))
	setBots = config.NewBool("previews.bots", false, scoped, config.GroupOf("Previews"),
		config.Desc("Preview bot pull requests", "Also create previews for pull requests opened by bots (Dependabot, Renovate…)."))
	setForks = config.NewBool("previews.fork.enabled", true, scoped, config.GroupOf("Previews"),
		config.Desc("Preview fork pull requests", "Create previews for pull requests from forks. They wait for a maintainer to approve each commit and run without secrets or build cache (D15)."))
	setSecretNames = config.NewString("previews.fork.secret_names", `(?i)(secret|token|passw|pwd|(^|_)key($|_)|api_?key|private|credential|auth|dsn|signing|salt)`, scoped,
		config.GroupOf("Previews"), config.IsAdvanced(),
		config.Desc("Fork previews: secret-looking names", "Regular expression. Plain (not sealed) variables whose names match are not copied into fork previews, nor anything built from them. Sealed variables are never copied."))
	setMax = config.NewInt("previews.max_per_project", 20, scoped, config.GroupOf("Previews"), config.Range(1, 1000),
		config.Desc("Previews per project", "At most this many previews at once; further pull requests get none until one closes (the activity feed says so)."))
	setGrace = config.NewDuration("previews.teardown.grace", 15*time.Second, config.UnitOf("ms"), config.Range(0, 86_400_000), config.GroupOf("Previews"),
		config.Desc("Teardown grace", "After a pull request closes, its preview's services stop at once; the environment and its history are deleted this much later."))
	setComment = config.NewBool("previews.comment.enabled", true, scoped, config.GroupOf("Previews"),
		config.Desc("Comment on pull requests", "Keep one comment on the pull request, edited in place, with each service's status and preview URL."))
	setDebounce = config.NewDuration("previews.comment.debounce", 5*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.GroupOf("Previews"), config.IsAdvanced(),
		config.Desc("Comment update delay", "Deployment changes in a preview are gathered this long before the pull request comment is edited, to stay under the forge's rate limits."))
)

// RecordKind is the store record kind of previews (id = the environment id, scope "project").
const RecordKind = "preview"

// Preview states.
const (
	StateApproval = "awaiting_approval" // a fork PR's head commit waits for a maintainer
	StateActive   = "active"            // deployed (or deploying) its head commit
	StateClosing  = "closing"           // the PR closed: services stopped, the environment is deleted after the grace
)

// Job kinds.
const (
	JobDelete  = "previews.delete"
	JobComment = "previews.comment"
)

// Preview is one PR environment.
type Preview struct {
	EnvironmentID     string     `json:"environmentId"`
	ProjectID         string     `json:"projectId"`
	BaseEnvironmentID string     `json:"baseEnvironmentId"`
	Source            string     `json:"source" doc:"The source provider instance the pull request came from."`
	Repository        string     `json:"repository" doc:"owner/name"`
	Number            int        `json:"number"`
	Title             string     `json:"title,omitempty"`
	Author            string     `json:"author,omitempty"`
	HeadRef           string     `json:"headRef,omitempty" doc:"The pull request's branch."`
	HeadSHA           string     `json:"headSha,omitempty"`
	Fork              bool       `json:"fork"`
	State             string     `json:"state" enum:"awaiting_approval,active,closing"`
	ApprovedSHA       string     `json:"approvedSha,omitempty" doc:"Fork pull requests: the commit a maintainer approved last."`
	ApprovedBy        string     `json:"approvedBy,omitempty"`
	ApprovedAt        *time.Time `json:"approvedAt,omitempty"`
	Note              string     `json:"note,omitempty" doc:"The last thing that happened, in one sentence."`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

// Deployer is the part of the deploy engine previews use.
type Deployer interface {
	Create(ctx context.Context, tx store.Tx, req deploy.Request) (*domain.Deployment, error)
	Teardown(ctx context.Context, tx store.Tx, envID, resID string) error
}

// Options wire a Manager.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Jobs   *jobs.Runner
	Log    *slog.Logger
	Deploy Deployer
	// Source returns the client of a source provider instance (to comment on the PR).
	Source func(instanceID string) (sourcev1connect.SourceServiceClient, error)
	// Dashboard returns the dashboard's base URL for links in PR comments ("" = no links).
	Dashboard func() string
	// Notify sends preview.created, preview.approval_needed and preview.removed (core/notify);
	// called after the change commits. nil: none sent.
	Notify func(ctx context.Context, n notify.Notification)
	// ApprovalCheck puts a fork preview's approval on the forge as a check run
	// with an Approve button (core/gates, approve from GitHub). nil: none.
	ApprovalCheck func(ctx context.Context, p *Preview, approved bool)
	// Pending lists what in a preview waits for approval, one line each, for
	// the PR comment (core/gates). nil: none.
	Pending func(ctx context.Context, envID string) []string
	// Branch copies databases into a PR environment before it is stored (envlife,
	// core/api/ops_envs_branch.go): envID is its id, doc its document (Branch may
	// set variables, e.g. rotated passwords), ids the base → copy resource ids.
	// Never called for forks (D15). nil: databases start empty.
	Branch func(ctx context.Context, baseEnvID, envID string, doc *domain.Document, ids map[string]string) []envs.Note
}

// Manager creates, updates, approves and removes previews.
type Manager struct {
	o Options

	mu      sync.Mutex
	pending map[string]bool // preview environments whose comment needs an update
	known   map[string]bool // environment ids that are previews (refreshed on every preview write)
	wake    chan struct{}
}

// ErrNotPreview: the environment is not a PR environment.
var ErrNotPreview = errors.New("not a PR environment")

// Problem is an error a person can act on: what happened, why, how to fix it.
type Problem struct {
	Status int
	Code   string
	Title  string
	Detail string
}

func (p *Problem) Error() string { return p.Title + ": " + p.Detail }

// Problem lets core/api answer with this problem as is.
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

// New builds the manager and registers its jobs. Call Start for comment updates.
func New(o Options) *Manager {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	m := &Manager{o: o, pending: map[string]bool{}, known: map[string]bool{}, wake: make(chan struct{}, 1)}
	if o.Jobs != nil {
		o.Jobs.Handle(JobDelete, m.deleteJob)
		o.Jobs.Handle(JobComment, m.commentJob)
	}
	if o.Store != nil {
		o.Store.AfterCommit(m.onCommit)
	}
	return m
}

// Start loads the preview list and runs the comment debouncer until ctx ends.
func (m *Manager) Start(ctx context.Context) {
	if err := m.refreshKnown(ctx); err != nil {
		m.o.Log.Warn("previews: load", "err", err)
	}
	go m.commentLoop(ctx)
}

func chainOf(p *domain.Project) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: p.WorkspaceID}, {Scope: config.ScopeProject, ID: p.ID}}
}

// ---- reading ----

// Get returns the preview of an environment.
func Get(ctx context.Context, ops store.Ops, envID string) (*Preview, error) {
	rec, err := ops.GetRecord(ctx, RecordKind, envID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotPreview
	}
	if err != nil {
		return nil, err
	}
	var p Preview
	return &p, json.Unmarshal(rec.Data, &p)
}

// List returns the previews of projects (all previews with none), oldest first.
func List(ctx context.Context, ops store.Ops, projectIDs ...string) ([]*Preview, error) {
	out := []*Preview{}
	pg := store.Page{Limit: 500}
	for {
		l, err := ops.ListRecords(ctx, store.RecordFilter{Kind: RecordKind, Scope: "project", ScopeIDs: projectIDs}, pg)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			var p Preview
			if err := json.Unmarshal(rec.Data, &p); err != nil {
				return nil, err
			}
			out = append(out, &p)
		}
		if l.Next == "" {
			return out, nil
		}
		pg.After = l.Next
	}
}

// PRNumber is the pull request number of a preview environment, or "".
func (m *Manager) PRNumber(ctx context.Context, envID string) string {
	m.mu.Lock()
	known := m.known[envID]
	m.mu.Unlock()
	if !known {
		return ""
	}
	p, err := Get(ctx, m.o.Store, envID)
	if err != nil {
		return ""
	}
	return strconv.Itoa(p.Number)
}

func save(ctx context.Context, tx store.Tx, p *Preview) error {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: RecordKind, ID: p.EnvironmentID, Scope: "project", ScopeID: p.ProjectID, Data: raw, CreatedAt: p.CreatedAt}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicProject(p.ProjectID), "preview.updated", p.EnvironmentID, p),
		store.NewEvent(ctx, domain.TopicEnv(p.EnvironmentID), "preview.updated", p.EnvironmentID, p))
}

// ---- source events ----

// Handle acts on a pull request event from source provider instance src:
// the build trigger calls it for every PR opened, updated or closed.
func (m *Manager) Handle(ctx context.Context, src string, ev *sourcev1.SourceEvent) error {
	ctx = store.WithActor(ctx, "system")
	if ev.PrNumber == 0 || ev.Repository == "" {
		return nil
	}
	switch ev.Type {
	case sourcev1.EventType_EVENT_TYPE_PR_CLOSED:
		list, err := List(ctx, m.o.Store)
		if err != nil {
			return err
		}
		var errs []error
		for _, p := range list {
			if p.Number == int(ev.PrNumber) && build.SameRepo(p.Repository, ev.Repository) && p.State != StateClosing {
				errs = append(errs, m.Close(ctx, p.EnvironmentID, fmt.Sprintf("Pull request #%d was merged or closed", p.Number)))
			}
		}
		return errors.Join(errs...)
	case sourcev1.EventType_EVENT_TYPE_PR_OPENED, sourcev1.EventType_EVENT_TYPE_PR_UPDATED:
	default:
		return nil
	}
	bases, err := m.bases(ctx, ev.Repository)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range bases {
		if err := m.upsert(ctx, src, b, ev); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", b.project.Name, err))
		}
	}
	return errors.Join(errs...)
}

type base struct {
	project *domain.Project
	env     *domain.Environment
	rev     *domain.Revision
}

// bases lists, for every project with previews on, its base environment when
// one of its services follows repo: three queries plus one per such project.
func (m *Manager) bases(ctx context.Context, repo string) ([]base, error) {
	var projects []*domain.Project
	pg := store.Page{Limit: 500}
	for {
		l, err := m.o.Store.ListProjects(ctx, store.ProjectFilter{}, pg)
		if err != nil {
			return nil, err
		}
		projects = append(projects, l.Items...)
		if l.Next == "" {
			break
		}
		pg.After = l.Next
	}
	byID := map[string]*domain.Project{}
	var ids []string
	for _, p := range projects {
		if SetEnabled.Get(m.o.Config, chainOf(p)) {
			byID[p.ID] = p
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	envList, err := m.o.Store.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	var envIDs []string
	envByID := map[string]*domain.Environment{}
	for _, e := range envList {
		if strings.EqualFold(e.Name, SetBase.Get(m.o.Config, chainOf(byID[e.ProjectID]))) {
			envIDs = append(envIDs, e.ID)
			envByID[e.ID] = e
		}
	}
	heads, err := m.o.Store.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	var out []base
	for _, id := range envIDs {
		rev := heads[id]
		if rev == nil || rev.Document == nil || !follows(rev.Document, repo) {
			continue
		}
		e := envByID[id]
		out = append(out, base{project: byID[e.ProjectID], env: e, rev: rev})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].project.ID < out[j].project.ID })
	return out, nil
}

type sourceSpec struct {
	Source *struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	} `json:"source"`
	Config struct {
		Domains []struct {
			Kind string `json:"kind"`
			Host string `json:"host"`
		} `json:"domains"`
	} `json:"config"`
}

func specOf(r *domain.Resource) sourceSpec {
	var s sourceSpec
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s)
	}
	return s
}

func repoOf(r *domain.Resource) string {
	if s := specOf(r); s.Source != nil {
		return s.Source.Repo
	}
	return ""
}

func follows(doc *domain.Document, repo string) bool {
	for _, r := range doc.Resources {
		if rr := repoOf(r); rr != "" && build.SameRepo(rr, repo) {
			return true
		}
	}
	return false
}

func isBot(author string) bool {
	a := strings.ToLower(author)
	return strings.HasSuffix(a, "[bot]") || strings.HasSuffix(a, "-bot") || a == "dependabot" || a == "renovate"
}

// upsert creates the preview of a PR in one project, or brings it up to date.
func (m *Manager) upsert(ctx context.Context, src string, b base, ev *sourcev1.SourceEvent) error {
	chain := chainOf(b.project)
	existing, err := m.find(ctx, b.project.ID, ev.Repository, int(ev.PrNumber))
	if err != nil {
		return err
	}
	if existing == nil {
		switch {
		case isBot(ev.Author) && !setBots.Get(m.o.Config, chain):
			return nil
		case ev.PrFromFork && !setForks.Get(m.o.Config, chain):
			return nil
		}
		return m.create(ctx, src, b, ev)
	}
	if existing.State == StateClosing {
		return nil // reopened while tearing down: the next update after deletion recreates it
	}
	moved := ev.Commit != "" && ev.Commit != existing.HeadSHA
	err = m.o.Store.Tx(ctx, func(tx store.Tx) error {
		p, err := Get(ctx, tx, existing.EnvironmentID)
		if err != nil {
			return err
		}
		if ev.Message != "" {
			p.Title = firstLine(ev.Message)
		}
		if ev.Commit != "" {
			p.HeadSHA = ev.Commit
		}
		if ev.Ref != "" {
			p.HeadRef = ev.Ref
		}
		if p.Fork && moved && p.ApprovedSHA != p.HeadSHA {
			p.State = StateApproval
			p.Note = "New commit " + short(p.HeadSHA) + " waits for a maintainer's approval (the previous approval was for " + orDash(short(p.ApprovedSHA)) + ")."
		} else if moved {
			p.Note = "New commit " + short(p.HeadSHA) + ": it deploys through the branch's push."
		}
		return save(ctx, tx, p)
	})
	if err == nil && moved {
		m.queueComment(existing.EnvironmentID)
		if existing.Fork {
			if p, gerr := Get(ctx, m.o.Store, existing.EnvironmentID); gerr == nil && p.State == StateApproval {
				m.notifyApproval(ctx, p)
			}
		}
	}
	return err
}

func (m *Manager) find(ctx context.Context, projectID, repo string, number int) (*Preview, error) {
	list, err := List(ctx, m.o.Store, projectID)
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		if p.Number == number && build.SameRepo(p.Repository, repo) {
			return p, nil
		}
	}
	return nil, nil
}

// create copies the base environment into a new preview environment and,
// for same-repository PRs, deploys it.
func (m *Manager) create(ctx context.Context, src string, b base, ev *sourcev1.SourceEvent) error {
	chain := chainOf(b.project)
	existing, err := List(ctx, m.o.Store, b.project.ID)
	if err != nil {
		return err
	}
	if max := setMax.Get(m.o.Config, chain); len(existing) >= max {
		return m.o.Store.Tx(ctx, func(tx store.Tx) error {
			return tx.Emit(activity.Event(ctx, b.project.ID, activity.Entry{Kind: "preview.skipped", EnvironmentID: b.env.ID,
				Text:    fmt.Sprintf("No preview for pull request #%d: the project already has %d previews (previews.max_per_project)", ev.PrNumber, len(existing)),
				Message: "Close a pull request or raise previews.max_per_project in the project's settings."}))
		})
	}
	name, err := m.freeName(ctx, b.project.ID, strings.ReplaceAll(setName.Get(m.o.Config, chain), "{number}", strconv.Itoa(int(ev.PrNumber))))
	if err != nil {
		return err
	}
	fork := ev.PrFromFork
	opts := envs.CopyOptions{DomainSuffix: name, DomainZone: setZone.Get(m.o.Config, chain), NotHost: config.PublicHost(m.o.Config), Repo: ev.Repository}
	on, off := true, false
	if fork {
		opts.AutoDeploy, opts.Fork = &off, true
		re, err := regexp.Compile(setSecretNames.Get(m.o.Config, chain))
		if err != nil {
			return &Problem{Status: 500, Code: "bad_setting", Title: "Fork preview not created",
				Detail: fmt.Sprintf("previews.fork.secret_names is not a valid regular expression (%v). Fix it in the project's settings; until then no fork preview is created, so no secret can leak.", err)}
		}
		opts.SecretNames = re
		opts.BuildCache, _ = m.noCache(ctx)
	} else {
		opts.Branch, opts.AutoDeploy = build.BranchOf(ev.Ref), &on
	}
	keyed, ids := envs.Rekey(b.rev.Document, envs.FreshIDs)
	doc, notes := envs.Copy(keyed, opts)
	if err := doc.Validate(); err != nil {
		return fmt.Errorf("the copy of %s is not valid: %w", b.env.Name, err)
	}
	p := &Preview{ProjectID: b.project.ID, BaseEnvironmentID: b.env.ID, Source: src, Repository: ev.Repository, Number: int(ev.PrNumber),
		Title: firstLine(ev.Message), Author: ev.Author, HeadRef: build.BranchOf(ev.Ref), HeadSHA: ev.Commit, Fork: fork, State: StateActive}
	if fork {
		p.State, p.Note = StateApproval, "From a fork: waits for a maintainer to approve commit "+short(ev.Commit)+". It will run without secrets or build cache."
	} else {
		p.Note = "Deploying commit " + short(ev.Commit) + "."
	}
	e := &domain.Environment{ID: domain.NewID(domain.PrefixEnvironment), ProjectID: b.project.ID, Name: name}
	if !fork && m.o.Branch != nil { // database branching (envlife)
		notes = append(notes, m.o.Branch(ctx, b.env.ID, e.ID, doc, ids)...)
	}
	err = m.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.CreateEnvironment(ctx, e, doc); err != nil {
			return err
		}
		p.EnvironmentID = e.ID
		if err := copyPositions(ctx, tx, b.project.ID, ids); err != nil {
			return err
		}
		if err := deploy.CopyOwnCaches(ctx, tx, b.env.ID, e.ID, ids); err != nil { // D481
			return err
		}
		if err := save(ctx, tx, p); err != nil {
			return err
		}
		text := fmt.Sprintf("Created preview %s for pull request #%d", name, p.Number)
		if fork {
			text += " (from a fork: waiting for approval)"
		}
		if err := tx.Emit(activity.Event(ctx, b.project.ID, activity.Entry{Kind: "preview.created", EnvironmentID: e.ID, Text: text, Message: p.Title})); err != nil {
			return err
		}
		if fork {
			return nil
		}
		return m.deployAll(ctx, tx, b.project, e, doc, p, false)
	})
	if err != nil {
		return err
	}
	if len(notes) > 0 {
		m.o.Log.Info("preview created", "env", e.ID, "pr", p.Number, "notes", len(notes))
	}
	m.markKnown(e.ID, true)
	m.queueComment(e.ID)
	if fork {
		m.notifyApproval(ctx, p)
	} else {
		m.notify(ctx, notify.Notification{Event: "preview.created", Severity: notify.Info, Title: fmt.Sprintf("PR #%d has a preview: %s", p.Number, name),
			Body: p.Title, ProjectID: p.ProjectID, EnvironmentID: p.EnvironmentID, Link: envLink(p), Fields: map[string]string{"Repository": p.Repository, "Branch": p.HeadRef, "Commit": short(p.HeadSHA)}})
	}
	return nil
}

func envLink(p *Preview) string { return "/p/" + p.ProjectID + "/e/" + p.EnvironmentID }

func (m *Manager) notify(ctx context.Context, n notify.Notification) {
	if m.o.Notify != nil {
		m.o.Notify(ctx, n)
	}
}

// notifyApproval tells maintainers a fork PR's commit waits for them (once per commit).
func (m *Manager) notifyApproval(ctx context.Context, p *Preview) {
	m.notify(ctx, notify.Notification{Event: "preview.approval_needed", Severity: notify.Warning, Title: fmt.Sprintf("PR #%d from a fork waits for approval", p.Number),
		Body:      fmt.Sprintf("%s by %s. Read the change, then approve commit %s to build it without secrets or build cache.", orDash(p.Title), orDash(p.Author), short(p.HeadSHA)),
		ProjectID: p.ProjectID, EnvironmentID: p.EnvironmentID, Link: envLink(p), DedupKey: "preview.approval:" + p.EnvironmentID + ":" + p.HeadSHA,
		Fields: map[string]string{"Repository": p.Repository, "Commit": short(p.HeadSHA)}})
	if m.o.ApprovalCheck != nil {
		m.o.ApprovalCheck(ctx, p, false)
	}
}

// deployAll creates a deployment of every deployable resource of a preview:
// services of the PR's repository at its head commit, the rest as they are.
// onlyMissing deploys non-repository resources only when they have no deployment yet.
func (m *Manager) deployAll(ctx context.Context, tx store.Tx, proj *domain.Project, e *domain.Environment, doc *domain.Document, p *Preview, onlyMissing bool) error {
	var latest map[string]*domain.Deployment
	if onlyMissing {
		var err error
		if latest, err = tx.LatestDeployments(ctx, e.ID); err != nil {
			return err
		}
	}
	ids := make([]string, 0, len(doc.Resources))
	for id := range doc.Resources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	title := fmt.Sprintf("PR #%d: %s", p.Number, p.Title)
	for _, id := range ids {
		r := doc.Resources[id]
		// A machine takes its size in memory and disk, and starts without the data of the one it is a copy of (D368).
		if r.Kind == domain.KindVolume || r.Kind == domain.KindBucket || r.Kind == domain.KindQueue || r.Kind == domain.KindKV || r.Kind == domain.KindVM {
			continue
		}
		req := deploy.Request{Project: proj, Env: e, Doc: doc, Resource: id, Title: title, PRNumber: strconv.Itoa(p.Number), Author: p.Author}
		if rr := repoOf(r); rr != "" && build.SameRepo(rr, p.Repository) {
			req.CommitSha, req.CommitMessage = p.HeadSHA, p.Title
			if !p.Fork {
				req.Branch = p.HeadRef
			}
		} else if onlyMissing && latest[id] != nil {
			continue
		}
		rev, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		req.Revision = rev.Number
		if _, err := m.o.Deploy.Create(ctx, tx, req); err != nil {
			return fmt.Errorf("deploy %s: %w", r.Name, err)
		}
	}
	return nil
}

// noCache returns the bc/none instance fork previews build with.
func (m *Manager) noCache(ctx context.Context) (string, error) {
	list, err := m.o.Store.ListComponentInstances(ctx, "bc")
	if err != nil {
		return "", err
	}
	for _, c := range list {
		if c.Component == "bc/none" && c.Enabled {
			return c.ID, nil
		}
	}
	return "", nil
}

func (m *Manager) freeName(ctx context.Context, projectID, want string) (string, error) {
	list, err := m.o.Store.ListEnvironments(ctx, projectID)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, e := range list {
		taken[strings.ToLower(e.Name)] = true
	}
	name := want
	for i := 2; taken[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s-%d", want, i)
	}
	return name, nil
}

// copyPositions gives the copy's resources the canvas positions of the originals.
func copyPositions(ctx context.Context, tx store.Tx, projectID string, ids map[string]string) error {
	layout, err := tx.Layout(ctx, projectID)
	if err != nil {
		return err
	}
	pos := map[string]domain.Position{}
	for old, n := range ids {
		if p, ok := layout[old]; ok {
			pos[n] = p
		}
	}
	if err := tx.SetPositions(ctx, projectID, pos); err != nil {
		return err
	}
	return joinClosedGroups(ctx, tx, projectID, ids)
}

// joinClosedGroups puts the copies into the closed canvas groups their originals are in
// (core/api/ops_groups.go): a closed group names its cards, and the copies lie where the
// hidden originals do. Which cards are in an open group is decided by where they lie.
// Services that are gone leave the groups here, or every preview would leave its own behind.
func joinClosedGroups(ctx context.Context, tx store.Tx, projectID string, ids map[string]string) error {
	var have map[string]ResourceAt // loaded for the first group that changes
	p := store.Page{Limit: 1000}
	for {
		l, err := tx.ListRecords(ctx, store.RecordFilter{Kind: "canvas.group", Scope: "project", ScopeIDs: []string{projectID}}, p)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			var d map[string]json.RawMessage
			var members []string
			if err := json.Unmarshal(r.Data, &d); err != nil {
				return fmt.Errorf("group %s: %w", r.ID, err)
			}
			if d["Members"] == nil {
				continue
			}
			if err := json.Unmarshal(d["Members"], &members); err != nil {
				return fmt.Errorf("group %s: %w", r.ID, err)
			}
			n := len(members)
			for _, m := range members[:n] {
				if to, ok := ids[m]; ok && !slices.Contains(members, to) {
					members = append(members, to)
				}
			}
			if len(members) == n {
				continue
			}
			if have == nil {
				all, err := tx.ListEnvironments(ctx, projectID)
				if err != nil {
					return err
				}
				if have, err = ResourcesIn(ctx, tx, all); err != nil {
					return err
				}
				for _, to := range ids { // in no document yet
					have[to] = ResourceAt{}
				}
			}
			members = slices.DeleteFunc(members, func(id string) bool {
				_, ok := have[id]
				return !ok && strings.HasPrefix(id, domain.PrefixResource+"_")
			})
			if d["Members"], err = json.Marshal(members); err != nil {
				return err
			}
			if r.Data, err = json.Marshal(d); err != nil {
				return err
			}
			if err := tx.PutRecord(ctx, r); err != nil {
				return err
			}
		}
		if l.Next == "" {
			return nil
		}
		p.After = l.Next
	}
}

// ResourceAt is where a resource is. Author: whose draft creates or changes it, when it is in no revision yet.
type ResourceAt struct{ EnvironmentID, Author string }

// ResourcesIn returns what these environments have, what is only staged too. Two queries.
func ResourcesIn(ctx context.Context, ops store.Ops, in []*domain.Environment) (map[string]ResourceAt, error) {
	ids := make([]string, len(in))
	for i, e := range in {
		ids[i] = e.ID
	}
	drafts, err := ops.DraftsIn(ctx, ids)
	if err != nil {
		return nil, err
	}
	heads, err := ops.HeadDocuments(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]ResourceAt{}
	for _, cs := range drafts {
		for _, p := range cs.Patches {
			out[p.ResourceID] = ResourceAt{cs.EnvironmentID, cs.AuthorID}
		}
	}
	for id, rev := range heads {
		if rev.Document == nil {
			continue
		}
		for res := range rev.Document.Resources {
			out[res] = ResourceAt{EnvironmentID: id}
		}
	}
	return out, nil
}

// CopyPositions is copyPositions for the environments API (duplicate).
func CopyPositions(ctx context.Context, tx store.Tx, projectID string, ids map[string]string) error {
	return copyPositions(ctx, tx, projectID, ids)
}

// ---- approval (fork PRs, D15) ----

// Approve lets a fork preview build and deploy its current head commit,
// without secrets and without build cache. userID is the maintainer.
func (m *Manager) Approve(ctx context.Context, envID, userID, sha string) (*Preview, error) {
	ctx = store.WithActor(ctx, userID)
	cache, err := m.noCache(ctx)
	if err != nil {
		return nil, err
	}
	var out *Preview
	err = m.o.Store.Tx(ctx, func(tx store.Tx) error {
		p, err := Get(ctx, tx, envID)
		if err != nil {
			return err
		}
		switch {
		case !p.Fork:
			return &Problem{Status: 409, Code: "not_fork", Title: "Nothing to approve",
				Detail: fmt.Sprintf("Pull request #%d comes from the repository itself, so its preview deploys on every push without approval.", p.Number)}
		case p.State == StateClosing:
			return &Problem{Status: 409, Code: "closing", Title: "Preview is being removed", Detail: fmt.Sprintf("Pull request #%d was closed.", p.Number)}
		case p.HeadSHA == "":
			return &Problem{Status: 409, Code: "no_commit", Title: "No commit to approve", Detail: "The forge has not reported the pull request's head commit yet. Push to the pull request, or wait for the next webhook."}
		case sha != "" && sha != p.HeadSHA:
			return &Problem{Status: 409, Code: "stale_commit", Title: "The pull request moved on",
				Detail: fmt.Sprintf("You approved %s but the pull request's head is now %s. Review the new commit and approve it.", short(sha), short(p.HeadSHA))}
		case p.ApprovedSHA == p.HeadSHA && p.State == StateActive:
			out = p
			return nil // already approved: idempotent
		case cache == "":
			return &Problem{Status: 412, Code: "no_bc_none", Title: "Fork builds need a cache-less builder",
				Detail: "Fork previews build without any build cache (D15), so a code change from a stranger cannot poison builds of your own branches. " +
					"No bc/none component instance runs. Fix: Settings › Components › Add › Build cache › None (bc/none), then approve again."}
		}
		head, err := tx.GetRevision(ctx, envID, 0)
		if err != nil {
			return err
		}
		doc := head.Document
		if needsCache(doc, cache) {
			doc = doc.Clone()
			for _, r := range doc.Resources {
				if r.Bindings == nil {
					r.Bindings = map[string]string{}
				}
				r.Bindings["buildCache"] = cache
			}
			if _, err := tx.AppendRevision(ctx, envID, head.Number, doc, "Fork preview: build without cache (D15)"); err != nil {
				return err
			}
		}
		e, err := tx.GetEnvironment(ctx, envID)
		if err != nil {
			return err
		}
		proj, err := tx.GetProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		p.State, p.ApprovedSHA, p.ApprovedBy, p.ApprovedAt = StateActive, p.HeadSHA, userID, &now
		p.Note = "Commit " + short(p.HeadSHA) + " approved: building without secrets or cache."
		if err := save(ctx, tx, p); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, p.ProjectID, activity.Entry{Kind: "preview.approved", EnvironmentID: envID,
			Text: fmt.Sprintf("Approved commit %s of fork pull request #%d", short(p.HeadSHA), p.Number), Message: p.Title})); err != nil {
			return err
		}
		out = p
		return m.deployAll(ctx, tx, proj, e, doc, p, true)
	})
	if err != nil {
		return nil, err
	}
	m.queueComment(envID)
	if m.o.ApprovalCheck != nil {
		m.o.ApprovalCheck(ctx, out, true)
	}
	return out, nil
}

func needsCache(doc *domain.Document, cache string) bool {
	for _, r := range doc.Resources {
		if r.Bindings["buildCache"] != cache {
			return true
		}
	}
	return false
}

// ---- teardown ----

// Close stops a preview's services now and deletes the environment after
// previews.teardown.grace. Safe to call again.
func (m *Manager) Close(ctx context.Context, envID, reason string) error {
	err := m.o.Store.Tx(ctx, func(tx store.Tx) error {
		p, err := Get(ctx, tx, envID)
		if err != nil {
			return err
		}
		if p.State == StateClosing {
			return nil
		}
		proj, err := tx.GetProject(ctx, p.ProjectID)
		if err != nil {
			return err
		}
		head, err := tx.GetRevision(ctx, envID, 0)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(head.Document.Resources))
		for id := range head.Document.Resources {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if err := m.o.Deploy.Teardown(ctx, tx, envID, id); err != nil {
				return err
			}
		}
		p.State, p.Note = StateClosing, reason+": stopping its services and removing the environment."
		if err := save(ctx, tx, p); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, p.ProjectID, activity.Entry{Kind: "preview.closed", EnvironmentID: envID,
			Text: fmt.Sprintf("Removing preview of pull request #%d", p.Number), Message: reason})); err != nil {
			return err
		}
		_, err = jobs.Enqueue(ctx, tx, m.o.Config, JobDelete, deleteArgs{EnvironmentID: envID}, jobs.UniqueKey("previews.delete:"+envID),
			jobs.After(setGrace.Get(m.o.Config, chainOf(proj))))
		return err
	})
	if err == nil {
		m.queueComment(envID)
	}
	return err
}

type deleteArgs struct {
	EnvironmentID string `json:"environmentId"`
}

func (m *Manager) deleteJob(ctx context.Context, job *domain.Job) error {
	var a deleteArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ctx = store.WithActor(ctx, "system")
	p, err := Get(ctx, m.o.Store, a.EnvironmentID)
	if errors.Is(err, ErrNotPreview) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = m.postComment(ctx, p, nil, nil) // the final word: removed; it logs its own failure
	err = m.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, RecordKind, p.EnvironmentID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := deploy.DropOwnCaches(ctx, tx, p.EnvironmentID); err != nil {
			return err
		}
		if err := tx.DeleteEnvironment(ctx, p.EnvironmentID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicProject(p.ProjectID), "preview.deleted", p.EnvironmentID, map[string]any{"environmentId": p.EnvironmentID, "number": p.Number}))
	})
	if err == nil {
		m.markKnown(p.EnvironmentID, false)
		m.notify(ctx, notify.Notification{Event: "preview.removed", Severity: notify.Info, Title: fmt.Sprintf("PR #%d's preview was removed", p.Number),
			Body: p.Title, ProjectID: p.ProjectID, Fields: map[string]string{"Repository": p.Repository, "Environment": p.EnvironmentID}})
	}
	return err
}

// ---- the pull request comment ----

func (m *Manager) onCommit(c store.Commit) {
	for _, ev := range c.Events {
		if !strings.HasPrefix(ev.Kind, "deployment.") || !strings.HasPrefix(ev.Topic, "env.") {
			continue
		}
		envID := strings.TrimPrefix(ev.Topic, "env.")
		m.mu.Lock()
		if m.known[envID] {
			m.pending[envID] = true
			select {
			case m.wake <- struct{}{}:
			default:
			}
		}
		m.mu.Unlock()
	}
}

func (m *Manager) queueComment(envID string) {
	m.mu.Lock()
	m.pending[envID] = true
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) markKnown(envID string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if on {
		m.known[envID] = true
	} else {
		delete(m.known, envID)
		delete(m.pending, envID)
	}
}

func (m *Manager) refreshKnown(ctx context.Context) error {
	list, err := List(ctx, m.o.Store)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.known = map[string]bool{}
	for _, p := range list {
		m.known[p.EnvironmentID] = true
	}
	return nil
}

// commentLoop turns pending comment updates into jobs, gathered over the debounce.
func (m *Manager) commentLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(setDebounce.Get(m.o.Config, config.Instance)):
		}
		m.mu.Lock()
		ids := make([]string, 0, len(m.pending))
		for id := range m.pending {
			ids = append(ids, id)
		}
		m.pending = map[string]bool{}
		m.mu.Unlock()
		for _, id := range ids {
			if _, err := jobs.Enqueue(ctx, m.o.Store, m.o.Config, JobComment, deleteArgs{EnvironmentID: id},
				jobs.UniqueKey("previews.comment:"+id), jobs.MaxAttempts(5)); err != nil && ctx.Err() == nil {
				m.o.Log.Warn("previews: queue comment", "env", id, "err", err)
			}
		}
	}
}

func (m *Manager) commentJob(ctx context.Context, job *domain.Job) error {
	var a deleteArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	p, err := Get(ctx, m.o.Store, a.EnvironmentID)
	if errors.Is(err, ErrNotPreview) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	head, err := m.o.Store.GetRevision(ctx, p.EnvironmentID, 0)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	latest, err := m.o.Store.LatestDeployments(ctx, p.EnvironmentID)
	if err != nil {
		return err
	}
	return m.postComment(ctx, p, head.Document, latest)
}

// postComment writes the PR comment; doc nil means "removed". Errors are
// returned for the job's retries; a closed preview's final comment is best effort.
func (m *Manager) postComment(ctx context.Context, p *Preview, doc *domain.Document, latest map[string]*domain.Deployment) error {
	proj, err := m.o.Store.GetProject(ctx, p.ProjectID)
	if err != nil {
		return nil // project gone
	}
	if !setComment.Get(m.o.Config, chainOf(proj)) || m.o.Source == nil {
		return nil
	}
	src, err := m.o.Source(p.Source)
	if err != nil {
		return nil // the provider is gone; nothing to tell
	}
	dash := ""
	if m.o.Dashboard != nil {
		dash = m.o.Dashboard()
	}
	body := CommentBody(p, doc, latest, dash)
	if m.o.Pending != nil && doc != nil {
		if lines := m.o.Pending(ctx, p.EnvironmentID); len(lines) > 0 {
			body += "\n**Waiting for approval**\n\n- " + strings.Join(lines, "\n- ") + "\n"
		}
	}
	_, err = src.ReportStatus(ctx, connect.NewRequest(&sourcev1.ReportStatusRequest{Repository: p.Repository, Commit: p.HeadSHA,
		Kind: sourcev1.ReportKind_REPORT_KIND_PR_COMMENT, PrNumber: uint32(p.Number), Body: body, Environment: p.EnvironmentID}))
	if err != nil && doc == nil {
		m.o.Log.Warn("previews: final comment", "pr", p.Number, "err", err)
		return nil
	}
	return err
}

// URL is one public address of a preview's resource.
type URL struct {
	ResourceID string `json:"resourceId"`
	Name       string `json:"name"`
	URL        string `json:"url"`
}

// URLs lists a document's generated and custom HTTP domains, by resource name.
func URLs(doc *domain.Document) []URL {
	out := []URL{}
	if doc == nil {
		return out
	}
	for id, r := range doc.Resources {
		for _, d := range specOf(r).Config.Domains {
			if (d.Kind == "generated" || d.Kind == "custom") && d.Host != "" {
				out = append(out, URL{ResourceID: id, Name: r.Name, URL: "https://" + d.Host})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].URL < out[j].URL
	})
	return out
}

// CommentBody is the markdown of the PR comment.
func CommentBody(p *Preview, doc *domain.Document, latest map[string]*domain.Deployment, dashboard string) string {
	var b strings.Builder
	b.WriteString("### Kild preview\n\n")
	switch {
	case doc == nil || p.State == StateClosing:
		fmt.Fprintf(&b, "The preview of this pull request was removed.\n")
		return b.String()
	case p.State == StateApproval:
		fmt.Fprintf(&b, "This pull request comes from a fork, so its preview waits for a maintainer to approve commit `%s`. "+
			"It will then build without secrets and without build cache.\n", short(p.HeadSHA))
		if dashboard != "" {
			fmt.Fprintf(&b, "\n[Review and approve in Kild](%s/previews?env=%s)\n", strings.TrimRight(dashboard, "/"), p.EnvironmentID)
		}
		return b.String()
	}
	urls := map[string]string{}
	for _, u := range URLs(doc) {
		if urls[u.ResourceID] == "" {
			urls[u.ResourceID] = u.URL
		}
	}
	ids := make([]string, 0, len(doc.Resources))
	for id, r := range doc.Resources {
		if r.Kind != domain.KindVolume && r.Kind != domain.KindBucket && r.Kind != domain.KindQueue && r.Kind != domain.KindKV && r.Kind != domain.KindVM {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return doc.Resources[ids[i]].Name < doc.Resources[ids[j]].Name })
	b.WriteString("| Service | Status | Preview |\n|---|---|---|\n")
	for _, id := range ids {
		state := "Not deployed"
		if d := latest[id]; d != nil {
			state = stateWord(deploy.StateOf(d), d.Message)
		}
		link := "—"
		if u := urls[id]; u != "" {
			link = fmt.Sprintf("[%s](%s)", strings.TrimPrefix(u, "https://"), u)
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", escapeCell(doc.Resources[id].Name), state, link)
	}
	fmt.Fprintf(&b, "\nCommit `%s`", short(p.HeadSHA))
	if dashboard != "" {
		fmt.Fprintf(&b, " · [Open in Kild](%s/?env=%s)", strings.TrimRight(dashboard, "/"), p.EnvironmentID)
	}
	b.WriteString("\n")
	return b.String()
}

func stateWord(s domain.DeploymentState, msg string) string {
	switch domain.ListenWord(s, msg) { // it runs, and nothing listens on its port
	case "starting":
		return "⏳ Starting"
	case "not answering":
		return "⚠️ Not answering"
	}
	switch s {
	case domain.DeployActive:
		return "✅ Live"
	case domain.DeploySleeping:
		return "💤 Sleeping"
	case domain.DeployPaused:
		return "⏸️ Paused"
	case domain.DeployFailed, domain.DeployCrashed:
		return "❌ " + strings.ToUpper(string(s[:1])) + string(s[1:])
	case domain.DeployCancelled, domain.DeploySkipped, domain.DeployRemoved, domain.DeployDraining:
		return strings.ToUpper(string(s[:1])) + string(s[1:])
	}
	return "⏳ " + strings.ToUpper(string(s[:1])) + string(s[1:])
}

func escapeCell(s string) string { return strings.NewReplacer("|", `\|`, "\n", " ").Replace(s) }

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func orDash(s string) string {
	if s == "" {
		return "no commit"
	}
	return s
}

// Contains reports whether a preview list has the environment (for views).
func Contains(list []*Preview, envID string) bool {
	return slices.ContainsFunc(list, func(p *Preview) bool { return p.EnvironmentID == envID })
}
