package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

var (
	setSkipMarkers = config.NewString("build.trigger.skip_markers", "[skip deploy],[deploy skip],[skip kild]",
		config.Desc("Skip markers", "Comma-separated. A push whose commit message contains one of these does not deploy."))
	setCITimeout = config.NewDuration("build.ci.timeout", 2*time.Hour, config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000),
		config.Desc("Wait for CI: timeout", "How long a push waits for its checks before it is skipped."))
	setCIInterval = config.NewDuration("build.ci.poll_interval", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Wait for CI: poll interval", "How often a waiting push asks the source provider for its checks."))
	setCINoneGrace = config.NewDuration("build.ci.none_grace", 30*time.Second, config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Wait for CI: grace for no checks", "A commit with no checks at all is treated as pending this long after the push, because CI may not have registered its checks yet."))
	setPollInterval = config.NewDuration("build.poll.interval", time.Minute, config.UnitOf("ms"), config.Range(5000, 86_400_000),
		config.Desc("Source polling interval", "How often followed branches are polled, as the fallback for lost or impossible webhooks. Conditional requests keep this cheap."))
	setPollEnabled = config.NewBool("build.poll.enabled", true,
		config.Desc("Source polling", "Poll followed branches as a safety net for webhooks (GitHub does not retry failed deliveries)."))
	setRootFilter = config.NewBool("build.trigger.root_directory_filter", true,
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment),
		config.Desc("Root directory limits pushes", "A service with a root directory and no watch paths deploys only when a push changes a file under that directory (as Render does for monorepos). Off: every push to the branch deploys."))
)

// Job kinds.
const (
	JobEvent = "build.source_event"
	JobCI    = "build.wait_ci"
)

// ErrRefused wraps why nothing may be deployed to a target now. Its push is skipped with that
// reason and not tried again, and the other targets of the push go on.
var ErrRefused = errors.New("skipped")

// DeployFunc creates a deployment of one target for a push (the deploy engine).
type DeployFunc func(ctx context.Context, t Target, ev *sourcev1.SourceEvent, reason string) error

// Options wire a Trigger.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Jobs   *jobs.Runner
	Logger *slog.Logger
	// Source returns the client of a source provider instance.
	Source func(instanceID string) (sourcev1connect.SourceServiceClient, error)
	// Sources lists the source provider instances to poll.
	Sources func(ctx context.Context) ([]string, error)
	Deploy  DeployFunc
}

// Trigger turns source events into deployments.
type Trigger struct {
	o  Options
	pr func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error // PR environments (core/previews)
	// approval handles Approve/Reject clicks on approval checks (core/gates).
	approval func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error
	// access handles EVENT_TYPE_ACCESS_CHANGED: the forge's grants changed (core/gates).
	access func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error
	// push also sees every push (dev box prebuilds, core/coding); its error is logged, never retried.
	push func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error
	mu   sync.Mutex
	// shortcut: poll cursors live in memory, so the first poll after a restart only records heads and a push made while
	// the server was down is caught by the next push or a webhook; persist them when the store gets a key-value table.
	cursors map[string][]byte // per instance|repo|refs
}

// NewTrigger registers the job handlers.
func NewTrigger(o Options) *Trigger {
	t := &Trigger{o: o, cursors: map[string][]byte{}}
	if o.Jobs != nil {
		o.Jobs.Handle(JobEvent, t.eventJob)
		o.Jobs.Handle(JobCI, t.ciJob)
	}
	return t
}

// OnPullRequest sets the handler of pull request events (opened, updated,
// closed): PR environments. Set it before jobs start.
func (t *Trigger) OnPullRequest(f func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error) {
	t.pr = f
}

// OnApproval sets the handler of approval clicks (EVENT_TYPE_APPROVAL):
// core/gates. Set it before jobs start.
func (t *Trigger) OnApproval(f func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error) {
	t.approval = f
}

// OnPush sets a second handler of pushes, beside deployments: dev box
// prebuilds (core/coding). Set it before jobs start.
func (t *Trigger) OnPush(f func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error) {
	t.push = f
}

// OnAccessChanged sets the handler of EVENT_TYPE_ACCESS_CHANGED (core/gates
// re-reads approval-check access). Set it before jobs start.
func (t *Trigger) OnAccessChanged(f func(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error) {
	t.access = f
}

type eventArgs struct {
	Instance string          `json:"instance"`
	Event    json.RawMessage `json:"event"` // protojson SourceEvent
	At       time.Time       `json:"at"`
}

type ciArgs struct {
	eventArgs
	Target Target `json:"target"`
	Reason string `json:"reason"`
}

// Accept queues events for processing; a webhook answers right after. The
// delivery id (or the commit) deduplicates redeliveries.
func (t *Trigger) Accept(ctx context.Context, instance string, evs []*sourcev1.SourceEvent) error {
	if t.o.Store == nil {
		return errors.New("source events need the store")
	}
	return t.o.Store.Tx(ctx, func(tx store.Tx) error {
		for _, ev := range evs {
			raw, err := protojson.Marshal(ev)
			if err != nil {
				return err
			}
			key := ev.DeliveryId
			if key == "" {
				key = ev.Type.String() + ":" + ev.Repository + ":" + ev.Ref + ":" + ev.Commit
				if ev.Type == sourcev1.EventType_EVENT_TYPE_APPROVAL { // each person's click is its own event
					key += ":" + ev.ExternalId + ":" + ev.SenderId + ":" + strconv.FormatBool(ev.Approve)
				}
			}
			if _, err := jobs.Enqueue(ctx, tx, t.o.Config, JobEvent, eventArgs{Instance: instance, Event: raw, At: time.Now().UTC()},
				jobs.UniqueKey("source:"+instance+":"+key)); err != nil {
				return err
			}
		}
		return nil
	})
}

func decode(raw json.RawMessage) (*sourcev1.SourceEvent, error) {
	ev := &sourcev1.SourceEvent{}
	if err := protojson.Unmarshal(raw, ev); err != nil {
		return nil, jobs.Permanent(fmt.Errorf("source event: %w", err))
	}
	return ev, nil
}

func (t *Trigger) eventJob(ctx context.Context, job *domain.Job) error {
	var a eventArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ev, err := decode(a.Event)
	if err != nil {
		return err
	}
	switch ev.Type {
	case sourcev1.EventType_EVENT_TYPE_PUSH:
		if t.push != nil {
			if err := t.push(ctx, a.Instance, ev); err != nil {
				slog.Warn("build: push handler", "repository", ev.Repository, "ref", ev.Ref, "err", err)
			}
		}
	case sourcev1.EventType_EVENT_TYPE_PR_OPENED, sourcev1.EventType_EVENT_TYPE_PR_UPDATED, sourcev1.EventType_EVENT_TYPE_PR_CLOSED:
		if t.pr != nil {
			return t.pr(ctx, a.Instance, ev)
		}
		return nil
	case sourcev1.EventType_EVENT_TYPE_APPROVAL:
		if t.approval != nil {
			return t.approval(ctx, a.Instance, ev)
		}
		return nil
	case sourcev1.EventType_EVENT_TYPE_ACCESS_CHANGED:
		if t.access != nil {
			return t.access(ctx, a.Instance, ev)
		}
		return nil
	default:
		return nil // CI results are polled by waiting pushes; deleted refs change nothing
	}
	targets, err := t.Targets(ctx, ev.Repository)
	if err != nil || len(targets) == 0 {
		return err
	}
	src, err := t.o.Source(a.Instance)
	if err != nil {
		return err
	}
	def := t.defaultBranch(ctx, src, ev.Repository)
	var ch *Changes
	for _, tg := range targets {
		if tg.RootDirectory != "" && len(tg.WatchPaths) == 0 && setRootFilter.Get(t.o.Config, chainOf(tg)) {
			tg.RootFilter = true
		}
		if (len(tg.WatchPaths) > 0 || tg.RootFilter) && ch == nil {
			c := t.changes(ctx, src, ev)
			ch = &c
		}
		d := Decide(ev, tg, def, deref(ch), strings.Split(setSkipMarkers.Get(t.o.Config, chainOf(tg)), ","))
		switch {
		case !d.Deploy:
			if !strings.HasPrefix(d.Reason, "push to ") && d.Reason != "another repository" {
				t.note(ctx, tg, ev, d)
			}
		case d.Wait:
			t.note(ctx, tg, ev, Decision{Reason: "waiting for CI on " + short(ev.Commit)})
			if err := t.enqueueCI(ctx, ciArgs{eventArgs: a, Target: tg, Reason: d.Reason}, ev.Commit); err != nil {
				return err
			}
		default:
			if err := t.deploy(ctx, tg, ev, d.Reason); err != nil {
				return fmt.Errorf("deploy %s for %s: %w", tg.ResourceID, short(ev.Commit), err)
			}
		}
	}
	return nil
}

func (t *Trigger) deploy(ctx context.Context, tg Target, ev *sourcev1.SourceEvent, reason string) error {
	err := t.o.Deploy(ctx, tg, ev, reason)
	if errors.Is(err, ErrRefused) {
		t.note(ctx, tg, ev, Decision{Reason: err.Error()})
		return nil
	}
	return err
}

func deref(c *Changes) Changes {
	if c == nil {
		return Changes{All: true}
	}
	return *c
}

func chainOf(tg Target) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: tg.ProjectID}, {Scope: config.ScopeEnvironment, ID: tg.EnvironmentID}}
}

func (t *Trigger) enqueueCI(ctx context.Context, a ciArgs, commit string) error {
	_, err := jobs.Enqueue(ctx, t.o.Store, t.o.Config, JobCI, a, jobs.UniqueKey("ci:"+a.Target.EnvironmentID+":"+a.Target.ResourceID+":"+commit))
	return err
}

// ciJob checks the commit's CI once and reschedules itself while it is pending,
// so a long wait holds no worker and survives restarts.
func (t *Trigger) ciJob(ctx context.Context, job *domain.Job) error {
	var a ciArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	ev, err := decode(a.Event)
	if err != nil {
		return err
	}
	chain := chainOf(a.Target)
	src, err := t.o.Source(a.Instance)
	if err != nil {
		return err
	}
	req := &sourcev1.GetCIStateRequest{Repository: ev.Repository, Commit: ev.Commit}
	switch a.Target.CIChecks {
	case CIActions:
		req.ActionsOnly = true
	case CINamed:
		req.OnlyChecks = a.Target.CICheckNames
	}
	res, err := src.GetCIState(ctx, connect.NewRequest(req))
	if err != nil {
		return err // retried with backoff
	}
	waited := time.Since(a.At)
	switch res.Msg.State {
	case sourcev1.CIState_CI_STATE_SUCCESS:
		return t.deploy(ctx, a.Target, ev, a.Reason+" (CI passed)")
	case sourcev1.CIState_CI_STATE_NONE:
		if waited >= setCINoneGrace.Get(t.o.Config, chain) {
			return t.deploy(ctx, a.Target, ev, a.Reason+" (no CI checks)")
		}
	case sourcev1.CIState_CI_STATE_FAILURE:
		var failed []string
		for _, c := range res.Msg.Checks {
			if c.State == sourcev1.CIState_CI_STATE_FAILURE {
				failed = append(failed, c.Name)
			}
		}
		t.note(ctx, a.Target, ev, Decision{Reason: "skipped: CI failed (" + strings.Join(failed, ", ") + ")"})
		return nil
	}
	if limit := setCITimeout.Get(t.o.Config, chain); waited > limit {
		t.note(ctx, a.Target, ev, Decision{Reason: fmt.Sprintf("skipped: CI still pending after %s (build.ci.timeout)", limit)})
		return nil
	}
	return t.enqueueCIAfterDone(ctx, job, a, time.Now().Add(setCIInterval.Get(t.o.Config, chain)))
}

// enqueueCIAfterDone re-queues the wait; the running job holds the unique
// key until it finishes, so the next check uses a key with its attempt time.
func (t *Trigger) enqueueCIAfterDone(ctx context.Context, job *domain.Job, a ciArgs, at time.Time) error {
	_, err := jobs.Enqueue(ctx, t.o.Store, t.o.Config, JobCI, a, jobs.At(at), jobs.UniqueKey(job.UniqueKey+"@"+at.Format(time.RFC3339Nano)))
	return err
}

// note records a decision that did not deploy, on the environment's topic.
func (t *Trigger) note(ctx context.Context, tg Target, ev *sourcev1.SourceEvent, d Decision) {
	if t.o.Logger != nil {
		t.o.Logger.Info("source event", "resource", tg.ResourceID, "env", tg.EnvironmentID, "commit", short(ev.Commit), "deploy", d.Deploy, "reason", d.Reason)
	}
	_ = t.o.Store.Tx(ctx, func(tx store.Tx) error { // best effort: the decision is also in the log
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(tg.EnvironmentID), "source.decision", tg.ResourceID, map[string]any{
			"resourceId": tg.ResourceID, "commit": ev.Commit, "ref": ev.Ref, "message": firstLine(ev.Message), "deploy": d.Deploy, "reason": d.Reason}))
	})
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

func (t *Trigger) defaultBranch(ctx context.Context, src sourcev1connect.SourceServiceClient, repo string) string {
	name := normRepo(repo)
	q := name
	if i := strings.LastIndex(q, "/"); i >= 0 {
		q = q[i+1:]
	}
	res, err := src.ListRepositories(ctx, connect.NewRequest(&sourcev1.ListRepositoriesRequest{Query: q, Limit: 100}))
	if err == nil {
		for _, r := range res.Msg.Repositories {
			if SameRepo(r.FullName, repo) && r.DefaultBranch != "" {
				return r.DefaultBranch
			}
		}
	}
	return "main"
}

func (t *Trigger) changes(ctx context.Context, src sourcev1connect.SourceServiceClient, ev *sourcev1.SourceEvent) Changes {
	if ev.Forced || ev.Created || ev.Before == "" || strings.Trim(ev.Before, "0") == "" {
		return Changes{All: true}
	}
	res, err := src.ListChangedFiles(ctx, connect.NewRequest(&sourcev1.ListChangedFilesRequest{Repository: ev.Repository, Base: ev.Before, Head: ev.Commit}))
	if err != nil || res.Msg.Truncated {
		return Changes{All: true}
	}
	return Changes{Paths: res.Msg.Paths}
}

// Targets lists every service following repo (all of them for an empty
// repo), from the head document of every environment: three queries.
func (t *Trigger) Targets(ctx context.Context, repo string) ([]Target, error) {
	var projects []*domain.Project
	page := store.Page{Limit: 500}
	for {
		l, err := t.o.Store.ListProjects(ctx, store.ProjectFilter{}, page)
		if err != nil {
			return nil, err
		}
		projects = append(projects, l.Items...)
		if l.Next == "" {
			break
		}
		page.After = l.Next
	}
	if len(projects) == 0 {
		return nil, nil
	}
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}
	envs, err := t.o.Store.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	byID := map[string]*domain.Environment{}
	for i, e := range envs {
		envIDs[i], byID[e.ID] = e.ID, e
	}
	heads, err := t.o.Store.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	var out []Target
	for envID, rev := range heads {
		if rev == nil || rev.Document == nil {
			continue
		}
		for resID, r := range rev.Document.Resources {
			tg, ok := targetOf(r)
			if !ok || (repo != "" && !SameRepo(tg.Repo, repo)) {
				continue
			}
			tg.EnvironmentID, tg.ProjectID, tg.ResourceID = envID, byID[envID].ProjectID, resID
			out = append(out, tg)
		}
	}
	return out, nil
}

// spec is the part of a resource's spec (core/api resourceSpec) a trigger reads.
type spec struct {
	Source *struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	} `json:"source"`
	Config struct {
		AutoDeploy    *bool    `json:"autoDeploy"`
		WaitForCI     bool     `json:"waitForCi"`
		WatchPaths    []string `json:"watchPaths"`
		RootDirectory string   `json:"rootDirectory"`
		CIChecks      string   `json:"ciChecks"`
		CICheckNames  []string `json:"ciCheckNames"`
	} `json:"config"`
	// A function whose code comes from a repository or a build (core/functions Source, D121).
	Function *struct {
		Source *struct {
			Kind          string `json:"kind"`
			Repo          string `json:"repo"`
			Branch        string `json:"branch"`
			Path          string `json:"path"`
			RootDirectory string `json:"rootDirectory"`
			AutoDeploy    *bool  `json:"autoDeploy"`
		} `json:"source"`
	} `json:"function"`
}

func targetOf(r *domain.Resource) (Target, bool) {
	if r == nil || len(r.Spec) == 0 {
		return Target{}, false
	}
	var s spec
	if json.Unmarshal(r.Spec, &s) != nil {
		return Target{}, false
	}
	if f := s.Function; r.Kind == domain.KindFunction && f != nil && f.Source != nil && f.Source.Repo != "" && (f.Source.Kind == "git" || f.Source.Kind == "build") {
		fs := f.Source
		tg := Target{Repo: fs.Repo, Branch: fs.Branch, AutoDeploy: fs.AutoDeploy == nil || *fs.AutoDeploy}
		if p := strings.Trim(fs.Path, "/"); fs.Kind == "git" && p != "" && p != "." {
			tg.WatchPaths = []string{"/" + p} // a file pushed elsewhere in the repository changes nothing the function runs
		} else if fs.Kind == "build" {
			tg.RootDirectory = fs.RootDirectory
		}
		return tg, true
	}
	if s.Source == nil || s.Source.Repo == "" {
		return Target{}, false
	}
	return Target{Repo: s.Source.Repo, Branch: s.Source.Branch, AutoDeploy: s.Config.AutoDeploy == nil || *s.Config.AutoDeploy,
		WaitForCI: s.Config.WaitForCI, WatchPaths: s.Config.WatchPaths, RootDirectory: s.Config.RootDirectory,
		CIChecks: s.Config.CIChecks, CICheckNames: s.Config.CICheckNames}, true
}

// Poll runs the polling fallback until ctx ends.
func (t *Trigger) Poll(ctx context.Context) {
	for {
		every := setPollInterval.Get(t.o.Config, config.Instance)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if !setPollEnabled.Get(t.o.Config, config.Instance) || t.o.Sources == nil {
			continue
		}
		if err := t.PollOnce(ctx); err != nil && t.o.Logger != nil && ctx.Err() == nil {
			t.o.Logger.Warn("source polling", "err", err)
		}
	}
}

// PollOnce polls every followed repository on every source instance that can poll.
func (t *Trigger) PollOnce(ctx context.Context) error {
	targets, err := t.Targets(ctx, "")
	if err != nil {
		return err
	}
	refs := map[string]map[string]bool{} // repo → refs ("" = default branch)
	for _, tg := range targets {
		r := normRepo(tg.Repo)
		if refs[r] == nil {
			refs[r] = map[string]bool{}
		}
		ref := ""
		if tg.Branch != "" {
			ref = "refs/heads/" + tg.Branch
		}
		refs[r][ref] = true
	}
	insts, err := t.o.Sources(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, inst := range insts {
		src, err := t.o.Source(inst)
		if err != nil {
			continue
		}
		caps, err := src.GetCapabilities(ctx, connect.NewRequest(&sourcev1.GetCapabilitiesRequest{}))
		if err != nil || !caps.Msg.Capabilities.GetPolling() {
			continue
		}
		for repo, set := range refs {
			if v, err := src.Validate(ctx, connect.NewRequest(&sourcev1.ValidateRequest{Repository: repo})); err != nil || len(v.Msg.Diagnostics.GetErrors()) > 0 {
				continue // not this provider's repository
			}
			var list []string
			for r := range set {
				if r != "" {
					list = append(list, r)
				}
			}
			if set[""] && len(list) > 0 {
				list = append(list, "refs/heads/"+t.defaultBranch(ctx, src, repo))
			}
			key := inst + "|" + repo + "|" + strings.Join(list, ",")
			t.mu.Lock()
			cur := t.cursors[key]
			t.mu.Unlock()
			res, err := src.Poll(ctx, connect.NewRequest(&sourcev1.PollRequest{Repository: repo, Refs: list, Cursor: cur}))
			if err != nil {
				errs = append(errs, fmt.Errorf("%s %s: %w", inst, repo, err))
				continue
			}
			t.mu.Lock()
			t.cursors[key] = res.Msg.Cursor
			t.mu.Unlock()
			if len(res.Msg.Events) > 0 {
				if err := t.Accept(ctx, inst, res.Msg.Events); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}
