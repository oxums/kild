package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
)

// Record kinds (core/store records).
const (
	KindReport = "scan.report" // id ReportID; scope "image", scope id the report id
	KindUse    = "scan.use"    // id the deployment; which report it runs
	KindIgnore = "scan.ignore" // scope "project"
	KindBase   = "scan.base"   // id <env>/<resource>: the base images of its last build (D204)
)

// Jobs.
const (
	JobScan  = "scan.image" // one per report id (UniqueKey scan:<id>)
	JobDaily = "scan.daily" // database refresh, re-match of images in use, prune
)

// Use links a deployment to the report of the image it runs.
type Use struct {
	DeploymentID  string `json:"deploymentId"`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	ReportID      string `json:"reportId"`
}

// Options wire a Service.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Jobs    *jobs.Runner // nil: nothing runs (tests drive RunScan directly)
	Scanner Scanner
	// Locate finds where an image is read from, its digest and size, for platform.
	Locate func(ctx context.Context, image, platform string) (Image, error)
	// Login fills in what img's registry is asked with, for the context's project (registry.InProject).
	Login  func(ctx context.Context, img *Image)
	Notify notify.Sender
	// Publish sends a live event (report and tool changes).
	Publish func(ev domain.Event)
	// DeployLog writes a line to a deployment's log.
	DeployLog func(resourceID, deploymentID, stream string, lines ...string)
	DataDir   string
	Log       *slog.Logger
	Now       func() time.Time
}

// Service runs scans and answers the deploy gate. Safe for concurrent use.
type Service struct {
	o       Options
	log     *slog.Logger
	mu      sync.Mutex
	running int             // scans in progress (scan.concurrency)
	said    map[string]bool // deployment|message already written to a deploy log
}

// New builds the service and registers its jobs.
func New(o Options) *Service {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Publish == nil {
		o.Publish = func(domain.Event) {}
	}
	if o.DeployLog == nil {
		o.DeployLog = func(string, string, string, ...string) {}
	}
	s := &Service{o: o, log: o.Log.With("area", "scan"), said: map[string]bool{}}
	if o.Jobs != nil {
		o.Jobs.Handle(JobScan, s.scanJob)
		o.Jobs.Handle(JobDaily, s.dailyJob)
	}
	return s
}

// Scanner is the scanner in use.
func (s *Service) Scanner() Scanner { return s.o.Scanner }

func (s *Service) dir(parts ...string) string {
	return filepath.Join(append([]string{s.o.DataDir, "scan"}, parts...)...)
}

// sbomPath is where a report's bill of materials is kept.
func (s *Service) sbomPath(id string) string { return s.dir("sbom", hashID(id)+".syft.json") }

func hashID(id string) string { h := sha256.Sum256([]byte(id)); return hex.EncodeToString(h[:16]) }

// PlatformOf is the platform a deployment runs: linux/<its architecture>.
func PlatformOf(snap *deploy.Snapshot) string {
	if snap != nil && snap.Architecture != "" {
		return "linux/" + snap.Architecture
	}
	return "linux/" + runtime.GOARCH
}

// ---- reports ----

// Get reads a report; nil, nil when there is none.
func (s *Service) Get(ctx context.Context, id string) (*Report, error) {
	r, err := s.o.Store.GetRecord(ctx, KindReport, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rep Report
	return &rep, json.Unmarshal(r.Data, &rep)
}

// Reports reads reports by id, one query.
func (s *Service) Reports(ctx context.Context, ids []string) (map[string]*Report, error) {
	out := map[string]*Report{}
	for chunk := range slices.Chunk(ids, 500) {
		l, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: KindReport, Scope: "image", ScopeIDs: chunk}, store.Page{Limit: len(chunk)})
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var rep Report
			if json.Unmarshal(r.Data, &rep) == nil {
				out[r.ID] = &rep
			}
		}
	}
	return out, nil
}

func (s *Service) put(ctx context.Context, rep *Report) error {
	raw, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	if err := s.o.Store.PutRecord(ctx, &store.Record{Kind: KindReport, ID: rep.ID, Scope: "image", ScopeID: rep.ID, Data: raw}); err != nil {
		return err
	}
	s.publish(rep)
	return nil
}

// publish tells the environments running the image that its report changed.
func (s *Service) publish(rep *Report) {
	payload, _ := json.Marshal(map[string]any{"id": rep.ID, "digest": rep.Digest, "platform": rep.Platform, "state": rep.State, "counts": rep.Counts})
	for _, env := range rep.Envs {
		s.o.Publish(domain.Event{Topic: domain.TopicEnv(env), Kind: "scan.report", SubjectID: rep.ID, Time: s.o.Now(), Payload: payload})
	}
}

// UseOf reads which report a deployment runs; nil when it was never scanned.
func (s *Service) UseOf(ctx context.Context, deploymentID string) (*Use, error) {
	r, err := s.o.Store.GetRecord(ctx, KindUse, deploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var u Use
	return &u, json.Unmarshal(r.Data, &u)
}

// UsesOf reads the uses of many deployments, one query per 500.
func (s *Service) UsesOf(ctx context.Context, deploymentIDs []string) (map[string]*Use, error) {
	out := map[string]*Use{}
	for chunk := range slices.Chunk(deploymentIDs, 500) {
		l, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: KindUse, Scope: "deployment", ScopeIDs: chunk}, store.Page{Limit: len(chunk)})
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var u Use
			if json.Unmarshal(r.Data, &u) == nil {
				out[r.ID] = &u
			}
		}
	}
	return out, nil
}

// Ensure makes sure image (for d, on its platform) has a report, queueing a
// scan when it has none, and records that d runs it. rerun queues a new scan
// even when one finished. The report returned may still be queued.
func (s *Service) Ensure(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, image string, rerun bool) (*Report, error) {
	if s.o.Locate == nil {
		return nil, &Problem{What: "images cannot be located", Why: "this server has no registry access for scanning", Fix: "set registry.enabled=true and restart kild"}
	}
	img, err := s.o.Locate(registry.InProject(ctx, snap.ProjectID), image, PlatformOf(snap))
	if err != nil {
		return nil, err
	}
	id := ReportID(img.Digest, img.Platform)
	u := Use{DeploymentID: d.ID, ProjectID: snap.ProjectID, EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, ReportID: id}
	raw, _ := json.Marshal(u)
	if err := s.o.Store.PutRecord(ctx, &store.Record{Kind: KindUse, ID: d.ID, Scope: "deployment", ScopeID: d.ID, Data: raw}); err != nil {
		return nil, err
	}
	rep, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if rep != nil && !slices.Contains(rep.Envs, d.EnvironmentID) && len(rep.Envs) < maxEnvs {
		rep.Envs = append(rep.Envs, d.EnvironmentID)
		if err := s.put(ctx, rep); err != nil {
			return nil, err
		}
	}
	if rep != nil && !rerun && (!rep.Finished() || rep.State == StateDone || rep.State == StateEmpty || rep.State == StateSkipped) {
		return rep, nil // one scan per digest and platform, however many services run it
	}
	if rep != nil && !rerun && !rep.QueuedAt.Before(d.CreatedAt) {
		return rep, nil // a scan that could not run is retried once per new deployment, never on each gate re-check (that would hold a block policy forever)
	}
	if rep != nil && !rep.Finished() {
		return rep, nil // already queued or running
	}
	return s.queue(registry.InProject(ctx, snap.ProjectID), rep, id, img, image, d.EnvironmentID)
}

// maxEnvs caps the environments a report tells about its changes.
const maxEnvs = 200

// scanArgs are a scan job's arguments.
type scanArgs struct {
	ID    string `json:"id"`
	Image Image  `json:"image"`
	// Whose project it is: the login is looked up when the scan runs, so none waits in the queue.
	Project string `json:"project,omitempty"`
}

func (s *Service) queue(ctx context.Context, prev *Report, id string, img Image, image, env string) (*Report, error) {
	rep := &Report{ID: id, Digest: img.Digest, Platform: img.Platform, Image: image, State: StateQueued, QueuedAt: s.o.Now(), Findings: []Finding{}, Envs: []string{env}}
	if prev != nil { // keep the last result visible while the new one runs
		rep.Counts, rep.Findings, rep.Vulns, rep.Truncated, rep.Packages, rep.Scanner, rep.DBBuilt = prev.Counts, prev.Findings, prev.Vulns, prev.Truncated, prev.Packages, prev.Scanner, prev.DBBuilt
		rep.ScannedAt, rep.MatchedAt = prev.ScannedAt, prev.MatchedAt
		if rep.Image == "" {
			rep.Image = prev.Image
		}
		for _, e := range prev.Envs {
			if !slices.Contains(rep.Envs, e) && len(rep.Envs) < maxEnvs {
				rep.Envs = append(rep.Envs, e)
			}
		}
	}
	if err := s.put(ctx, rep); err != nil {
		return nil, err
	}
	if s.o.Jobs != nil {
		if _, err := jobs.Enqueue(ctx, s.o.Store, s.o.Config, JobScan, scanArgs{ID: id, Image: img, Project: registry.Project(ctx)}, jobs.UniqueKey("scan:"+id), jobs.MaxAttempts(3)); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

func (s *Service) scanJob(ctx context.Context, j *domain.Job) error {
	var a scanArgs
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	if s.o.Login != nil {
		s.o.Login(registry.InProject(ctx, a.Project), &a.Image)
	}
	return s.RunScan(ctx, a.ID, a.Image)
}

// acquire waits for a scan slot (scan.concurrency, read on every try).
func (s *Service) acquire(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.running < SetConcurrency.Get(s.o.Config, config.Instance) {
			s.running++
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond): // shortcut: polling for a free slot, cheap at a handful of scans
		}
	}
}

func (s *Service) release() { s.mu.Lock(); s.running--; s.mu.Unlock() }

// RunScan runs one image's scan and stores its report. It returns an error
// only when the work should be retried (the server is stopping); every other
// outcome is recorded in the report.
func (s *Service) RunScan(ctx context.Context, id string, img Image) error {
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()
	rep, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if rep == nil {
		rep = &Report{ID: id, Digest: img.Digest, Platform: img.Platform, QueuedAt: s.o.Now()}
	}
	// A restart during a scan runs the job again: start from a clean directory.
	work := s.dir("work", hashID(id))
	if err := os.RemoveAll(work); err != nil {
		return err
	}
	if err := os.MkdirAll(work, 0o750); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()

	finish := func(st State, p *Problem) error {
		rep.State, rep.Problem = st, p
		return s.put(context.WithoutCancel(ctx), rep)
	}
	if !SetEnabled.Get(s.o.Config, config.Instance) {
		return finish(StateUnavailable, &Problem{What: "image scanning is off", Why: "scan.enabled is off on this server",
			Fix: "turn it on in Settings › Image scanning, or run: kild config set scan.enabled true"})
	}
	if s.o.Scanner == nil {
		return finish(StateUnavailable, unavailableProblem(nil))
	}
	if max := int64(SetImageMax.Get(s.o.Config, config.Instance)); img.Size > max {
		return finish(StateSkipped, &Problem{What: "the image is too big to scan", Why: fmt.Sprintf("%s for %s, over the %s limit", human(img.Size), img.Platform, human(max)),
			Fix: "raise scan.image.max_bytes (kild config set scan.image.max_bytes <bytes>)", Setting: SetImageMax.Key})
	}
	rep.State, rep.Problem = StateScanning, nil
	if err := s.put(ctx, rep); err != nil {
		return err
	}
	limit := SetTimeout.Get(s.o.Config, config.Instance)
	sctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	sbom := filepath.Join(work, "sbom.syft.json")
	if err := s.o.Scanner.SBOM(sctx, img, sbom); err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // stopping: the job runs again
		}
		return finish(s.failure(err, sctx, limit))
	}
	n, err := countPackages(sbom)
	if err != nil {
		return finish(StateFailed, &Problem{What: "the bill of materials could not be read", Why: err.Error(), Fix: "run the scan again; if it keeps failing, check the syft version (kild helpers list)"})
	}
	if err := os.MkdirAll(s.dir("sbom"), 0o750); err != nil {
		return err
	}
	if err := os.Rename(sbom, s.sbomPath(id)); err != nil {
		return err
	}
	rep.ScannedAt, rep.Packages = s.o.Now(), n
	if n == 0 {
		rep.Counts, rep.Findings, rep.Vulns, rep.Truncated = Counts{}, []Finding{}, nil, false
		return finish(StateEmpty, &Problem{What: "nothing to scan", Why: "the image has no package database or known package files (scratch, or a single static binary), so no vulnerabilities could be matched. It is not known to be clean",
			Fix: "build from a base image with a package manager, or keep your own bill of materials for what the binary contains"})
	}
	return s.match(sctx, ctx, rep, limit)
}

// match matches the stored bill of materials and stores the result.
func (s *Service) match(mctx, ctx context.Context, rep *Report, limit time.Duration) error {
	if _, ok := s.o.Scanner.DB(); !ok {
		rep.State, rep.Problem = StateUnavailable, unavailableProblem(errNoDB)
		return s.put(context.WithoutCancel(ctx), rep)
	}
	m, err := s.o.Scanner.Match(mctx, s.sbomPath(rep.ID))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rep.State, rep.Problem = s.failure(err, mctx, limit)
		return s.put(context.WithoutCancel(ctx), rep)
	}
	old := rep.Vulns
	summarize(rep, m.Findings, SetMaxFindings.Get(s.o.Config, config.Instance))
	rep.New = nil
	if !rep.MatchedAt.IsZero() { // matched before (a clean report has no Vulns, so nil does not mean "first")
		for id := range rep.Vulns {
			if _, ok := old[id]; !ok {
				rep.New = append(rep.New, id)
			}
		}
		slices.Sort(rep.New)
	}
	rep.Scanner, rep.DBBuilt, rep.MatchedAt = m.Scanner, m.DBBuilt, s.o.Now()
	if v := s.o.Scanner.Version(); v != "" {
		rep.Scanner = v
	}
	rep.State, rep.Problem = StateDone, nil
	return s.put(context.WithoutCancel(ctx), rep)
}

var errNoDB = errors.New("no vulnerability database")

// failure turns a scanner error into a report state.
func (s *Service) failure(err error, sctx context.Context, limit time.Duration) (State, *Problem) {
	switch {
	case errors.Is(sctx.Err(), context.DeadlineExceeded):
		return StateSkipped, &Problem{What: "the scan took too long", Why: "it was stopped after " + limit.String(),
			Fix: "raise scan.timeout (kild config set scan.timeout <ms>)", Setting: SetTimeout.Key}
	case errors.Is(err, ErrMemory):
		return StateSkipped, &Problem{What: "the scan needed too much memory", Why: err.Error(),
			Fix: "raise scan.memory.max (kild config set scan.memory.max <bytes>)", Setting: SetMemory.Key}
	case errors.Is(err, ErrUnavailable), errors.Is(err, errNoDB):
		return StateUnavailable, unavailableProblem(err)
	}
	return StateFailed, AsProblem(err)
}

// ErrMemory means a scanner process went over scan.memory.max.
var ErrMemory = errors.New("over scan.memory.max")

func unavailableProblem(err error) *Problem {
	why := "Syft, Grype or Grype's database is not downloaded on this server"
	if err != nil {
		why = err.Error()
	}
	return &Problem{What: "the scanner is not available", Why: why,
		Fix: "download it in Settings › Image scanning, or run: kild scan tools download --all. Offline servers: set helpers.mirror for the programs and scan.db.url for the database"}
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// Rescan queues a new scan of what deployment d runs.
func (s *Service) Rescan(ctx context.Context, d *domain.Deployment) (*Report, error) {
	if p := machine(d); p != nil {
		return nil, p
	}
	snap := deploy.ReadSnapshot(d)
	img := imageOf(d, &snap)
	if img == "" {
		return nil, &Problem{What: "this deployment has no image yet", Why: "it has not been built or pulled", Fix: "wait for it to build, then scan it"}
	}
	return s.Ensure(ctx, d, &snap, img, true)
}

// machine says why a virtual machine has no scan; nil for everything else.
func machine(d *domain.Deployment) *Problem {
	if r := deploy.ReadSnapshot(d).Resource; r == nil || r.Kind != domain.KindVM {
		return nil
	}
	return &Problem{What: "a virtual machine is not scanned", Why: "Kild scans container images, and a machine's system changes from inside",
		Fix: "keep the system up to date on its console or over SSH; on Debian and Ubuntu: sudo apt-get update && sudo apt-get upgrade"}
}

func imageOf(d *domain.Deployment, snap *deploy.Snapshot) string {
	if d.ImageDigest != "" {
		return d.ImageDigest
	}
	return snap.Image
}

// SBOM returns the path of a report's stored bill of materials (syft-json).
func (s *Service) SBOM(id string) (string, error) {
	p := s.sbomPath(id)
	if _, err := os.Stat(p); err != nil {
		return "", &Problem{What: "there is no bill of materials for this image", Why: "it was not scanned yet, or its scan did not get that far",
			Fix: "run a scan: kild scan run <deployment>"}
	}
	return p, nil
}

func (s *Service) chain(ctx context.Context, projectID string) config.Chain {
	c := config.Chain{{Scope: config.ScopeInstance}}
	if projectID == "" {
		return c
	}
	if p, err := s.o.Store.GetProject(ctx, projectID); err == nil && p.WorkspaceID != "" {
		c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID})
	}
	return append(c, config.Ref{Scope: config.ScopeProject, ID: projectID})
}

// say writes a line to a deployment's log once.
func (s *Service) say(d *domain.Deployment, line string) {
	k := d.ID + "|" + line
	s.mu.Lock()
	if s.said[k] {
		s.mu.Unlock()
		return
	}
	if len(s.said) > 10_000 {
		s.said = map[string]bool{}
	}
	s.said[k] = true
	s.mu.Unlock()
	s.o.DeployLog(d.ResourceID, d.ID, "system", line)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
