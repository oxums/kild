// Package autoupdate is Kild's one update engine for deployed apps (P2b,
// docs/17-adopted-features.md "Automatic updates for deployed apps"). It
// follows services deployed from an image and, by each service's policy,
// reports a new version, stages it for review or applies it, watching the
// new deployment through a soak period and rolling back when it fails.
//
// Sources: the image's registry (SourceImage) or the version Kild's template
// catalog recommends now (SourceTemplate, for services added from a template).
// Tracks (track.go): the digest behind a moving tag, a semver step (patch,
// minor, major) or a tag pattern. Before an update it can take a volume
// snapshot, a backup or both, and on failure restore them. A maintenance
// window limits when automatic updates deploy, and the gates seam
// (docs/26-p2b-build.md) has the last word on whether a deploy may start.
//
// Proven designs it follows:
//   - Diun (https://crazymax.dev/diun/): digest polling on a cron schedule (default every 6 h),
//     notify only. The default here is the same interval.
//   - Watchtower (https://containrrr.dev/watchtower/): compare the digest behind the tag with the
//     running one and redeploy pinned to the new digest; HEAD requests keep Docker Hub's pull
//     limit untouched.
//   - Renovate (https://docs.renovatebot.com/docker/): Docker versioning (precision and
//     compatibility suffix are kept), ignoreVersions as the skip list, packageRules layered over
//     defaults (here: service settings over project defaults), minimumReleaseAge/stability days
//     (here: soak), and updates staged as a reviewable change (here: a changeset).
//   - Dependabot (https://docs.github.com/en/code-security/reference/supply-chain-security/dependabot-options-reference):
//     update-types semver-patch/minor/major as the tracks.
//   - Flux image automation (https://fluxcd.io/docs/components/image/imagepolicies/): ImagePolicy's
//     filterTags pattern with an extracted version and numerical or alphabetical order.
//   - Railway's image auto-updates (https://docs.railway.com/guides/services#image-auto-updates):
//     a per-service setting with a maintenance window, applying the update as a normal deployment.
//
// The policy lives in the service's settings (imageUpdates, imageUpdateTrack,
// …, see Settings), so it is versioned, staged and copied with the
// environment like every other setting; project defaults are config entries
// (policy.go). The follow state lives in a JSON file in the data directory.
package autoupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
)

var (
	setEnabled = config.NewBool("autoupdate.enabled", true,
		config.Desc("Automatic updates", "Check services whose Updates setting is not off for new versions. Off: no checks at all."))
	setInterval = config.NewDuration("autoupdate.interval", 6*time.Hour,
		config.Desc("Check interval", "How often a followed service is checked when it sets no schedule (Diun's default is every 6 h). A digest check is one HEAD request; a tag check reads the tag list."),
		config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000))
	setTick = config.NewDuration("autoupdate.tick", time.Minute,
		config.Desc("Scheduler tick", "How often the scheduler looks for due checks, open maintenance windows, finished backups and update deployments."),
		config.UnitOf("ms"), config.Range(5_000, 3_600_000), config.IsAdvanced())
	setSoak = config.NewDuration("autoupdate.soak", 5*time.Minute,
		config.Desc("Default soak", "How long an updated deployment must stay healthy before the update counts, when the service sets no soak."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), defaultScopes)
	setDeployTimeout = config.NewDuration("autoupdate.deploy_timeout", time.Hour,
		config.Desc("Update deploy timeout", "An update deployment that has not gone live after this is given up on and its version skipped."),
		config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.IsAdvanced())
	setRetry = config.NewDuration("autoupdate.retry_after_error", 15*time.Minute,
		config.Desc("Retry after a failed check", "When the registry cannot be reached, the next check waits this long."),
		config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.IsAdvanced())
	setCheckTimeout = config.NewDuration("autoupdate.check_timeout", 30*time.Second,
		config.Desc("Check timeout", "How long one check may take (digest, tag list and changelog label)."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setHistory = config.NewInt("autoupdate.history", 20,
		config.Desc("History kept", "Update events kept per service."), config.Range(1, 1000), config.IsAdvanced())
)

// Modes of the imageUpdates setting.
const (
	ModeOff    = "off"
	ModeNotify = "notify" // report the update
	ModeStage  = "stage"  // stage it for review: a changeset (tag updates) or a pre-pulled image (digest updates)
	ModeAuto   = "auto"   // apply it
)

// Statuses of a followed service.
const (
	StatusUpToDate   = "up-to-date"
	StatusAvailable  = "available"
	StatusStaged     = "staged"
	StatusWaiting    = "waiting"   // auto mode: outside the maintenance window, or a gate holds it
	StatusPreparing  = "preparing" // taking the snapshot or backup before updating
	StatusDeploying  = "deploying"
	StatusSoaking    = "soaking"
	StatusRolledBack = "rolled-back"
	StatusFailed     = "failed"
	StatusSkipped    = "skipped" // the newest version is on the skip list
	StatusError      = "error"   // the last check failed
)

// Policy is a service's resolved update policy (Settings.Policy).
// Zero values keep P2's behaviour: the image source, the digest track, nothing saved before.
type Policy struct {
	Mode         string        `json:"mode" enum:"off,notify,stage,auto"`
	Source       string        `json:"source,omitempty" enum:"image,template,base,"`
	Track        string        `json:"track,omitempty" enum:"digest,patch,minor,major,pattern,"`
	Pattern      string        `json:"pattern,omitempty"`
	Schedule     string        `json:"schedule,omitempty" doc:"Cron expression (UTC) for checks. Empty: every autoupdate.interval."`
	Window       string        `json:"window,omitempty" doc:"Cron expression (UTC) for when the maintenance window opens. Empty: any time."`
	WindowLength time.Duration `json:"-"`
	Before       string        `json:"before,omitempty" enum:"none,snapshot,backup,both,"`
	Soak         time.Duration `json:"-"`
	Rollback     bool          `json:"rollback"`
	Restore      bool          `json:"restore" doc:"On failure, also restore what was saved before updating."`
	Skip         []string      `json:"skip,omitempty" doc:"Versions (or globs) from the settings that are never applied automatically."`
	DBMajor      bool          `json:"-"`
}

func (p Policy) track() string  { return cmp(p.Track, TrackDigest) }
func (p Policy) source() string { return cmp(p.Source, SourceImage) }
func (p Policy) before() string { return cmp(p.Before, BeforeNone) }

func cmp(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// byTag reports whether updates change the tag (and so the document) rather than the digest.
func (p Policy) byTag() bool {
	return p.source() == SourceTemplate || p.source() != SourceBase && p.track() != TrackDigest // a base moves by digest; applying it rebuilds
}

// CheckTimeout is autoupdate.check_timeout.
func CheckTimeout(cfg *config.Resolver) time.Duration {
	return setCheckTimeout.Get(cfg, config.Instance)
}

// Service is one followed service.
type Service struct {
	ProjectID, EnvironmentID, ResourceID, Name string
	Kind                                       string // service or database
	Image                                      string // the image in the document, e.g. nginx:latest (a digest in it is ignored)
	// TemplateImage is the image Kild's template catalog renders for this
	// service now ("" when it was not added from a template).
	TemplateImage string
	Policy        Policy
	// Bases are the images a built service's last build started FROM, with
	// the digests they had then (the base source, base.go).
	Bases []BaseImage
	// Fork: the preview of a pull request from a fork, whose code chose Bases.
	Fork bool
}

// Key identifies a service in one environment.
func (s Service) Key() string { return s.EnvironmentID + "/" + s.ResourceID }

// followKey is what the state is kept for: the tag (digest track) or the repository (tag updates).
func (s Service) followKey() string {
	if s.Policy.source() == SourceBase {
		return baseFollowKey(s.Bases)
	}
	if s.Policy.byTag() {
		r, _ := splitTag(s.Image)
		return r + " (" + s.Policy.source() + "/" + s.Policy.track() + ")"
	}
	return followed(s.Image) + " (digest)"
}

// Saved is something taken before an update: a volume snapshot or a backup.
type Saved struct {
	Kind       string `json:"kind" enum:"snapshot,backup"`
	ID         string `json:"id"`
	ResourceID string `json:"resourceId" doc:"The volume (snapshot) or resource (backup) it was taken of."`
	Name       string `json:"name,omitempty"`
	State      string `json:"state" enum:"done,pending,failed" doc:"Backups run as jobs: pending until they finish."`
	Error      string `json:"error,omitempty"`
}

// UpdateEvent is one line of a service's update history.
type UpdateEvent struct {
	At           time.Time `json:"at"`
	Action       string    `json:"action" enum:"following,found,staged,waiting,preparing,deploying,updated,failed,rolled-back,restored,skipped,error"`
	From         string    `json:"from,omitempty"`
	To           string    `json:"to,omitempty"`
	DeploymentID string    `json:"deploymentId,omitempty"`
	Changelog    string    `json:"changelog,omitempty"`
	Saved        []Saved   `json:"saved,omitempty" doc:"What was taken before this update."`
	Message      string    `json:"message"`
}

// UpdateState is what the updater knows about one service.
type UpdateState struct {
	EnvironmentID string        `json:"environmentId"`
	ResourceID    string        `json:"resourceId"`
	ProjectID     string        `json:"projectId"`
	Name          string        `json:"name"`
	Kind          string        `json:"kind,omitempty"`
	Image         string        `json:"image" doc:"The image as the document has it."`
	Follow        string        `json:"follow" doc:"What is followed: the tag (digest track) or the repository, with source and track."`
	Mode          string        `json:"mode"`
	Source        string        `json:"source" enum:"image,template,base"`
	Track         string        `json:"track" enum:"digest,patch,minor,major,pattern"`
	Window        string        `json:"window,omitempty"`
	Before        string        `json:"before" enum:"none,snapshot,backup,both"`
	Status        string        `json:"status" enum:"up-to-date,available,staged,waiting,preparing,deploying,soaking,rolled-back,failed,skipped,error,"`
	Current       string        `json:"current,omitempty" doc:"The version deployed: a digest (digest track) or a tag."`
	Latest        string        `json:"latest,omitempty" doc:"The newest version allowed, at the last check."`
	LatestImage   string        `json:"latestImage,omitempty" doc:"The image reference that update deploys."`
	Changelog     string        `json:"changelog,omitempty" doc:"Release notes of the newest version, from its org.opencontainers.image.source or .url label."`
	Target        string        `json:"target,omitempty" doc:"The version an update in progress applies."`
	TargetImage   string        `json:"targetImage,omitempty"`
	FromImage     string        `json:"fromImage,omitempty" doc:"The document's image before the update in progress (tag updates revert to it)."`
	DeploymentID  string        `json:"deploymentId,omitempty"`
	ChangesetID   string        `json:"changesetId,omitempty" doc:"The changeset a staged tag update waits in."`
	Saved         []Saved       `json:"saved" doc:"Taken before the update in progress or the last one."`
	Waiting       string        `json:"waiting,omitempty" doc:"Why an automatic update waits."`
	WindowOpens   time.Time     `json:"windowOpens,omitzero"`
	PreparedAt    time.Time     `json:"preparedAt,omitzero"`
	LiveAt        time.Time     `json:"liveAt,omitzero"`
	CheckedAt     time.Time     `json:"checkedAt,omitzero"`
	NextCheck     time.Time     `json:"nextCheck,omitzero"`
	FoundAt       time.Time     `json:"foundAt,omitzero"`
	Error         string        `json:"error,omitempty"`
	Skipped       []string      `json:"skipped" doc:"Versions never applied automatically (failed updates, or skipped by hand). The settings' skip list adds to it."`
	History       []UpdateEvent `json:"history" doc:"Newest first."`
	Bases         []BaseImage   `json:"bases,omitempty" doc:"Base source: the base images followed, with the digests of the last build."`
	BaseNotified  []string      `json:"baseNotified,omitempty" doc:"Base source: ref@digest pairs already announced (one notice each)."`
}

// Host is what the updater needs from the rest of Kild.
type Host interface {
	// Services lists every followed service (policy not off).
	Services(ctx context.Context) ([]Service, error)
	// Digest is the manifest digest the image's tag points to now.
	Digest(ctx context.Context, ref string) (string, error)
	// Tags lists the tags of ref's repository (at most autoupdate.tags_max).
	Tags(ctx context.Context, ref string, max int) ([]string, error)
	// Labels are the OCI labels of ref's image config (for the changelog link).
	Labels(ctx context.Context, ref string) (map[string]string, error)
	// Runs is nil when image has a build for the architecture s runs on, or nobody knows, or it runs as running does,
	// the version there is; else the error says what is missing.
	Runs(ctx context.Context, s Service, image, running string) error
	// Prefetch pulls ref (digest-pinned) into the registry cache; nil when not possible.
	Prefetch(ctx context.Context, ref string) error
	// Gate asks the deploy gates whether a deploy of s may start now; an error says why not.
	Gate(ctx context.Context, s Service) error
	// Save takes what before asks for (snapshot of the service's volumes, a
	// backup of the service, or both). Snapshots come back done; backups pending.
	Save(ctx context.Context, s Service, before string) ([]Saved, error)
	// BackupState is a backup's state: done, pending or failed (with why).
	BackupState(ctx context.Context, id string) (state, msg string, err error)
	// Stage puts image into the service's update changeset and returns its id.
	Stage(ctx context.Context, s Service, image, message string) (changesetID string, err error)
	// ApplyStaged applies the changeset to the environment (a new revision).
	ApplyStaged(ctx context.Context, s Service, changesetID string) error
	// Discard drops a staged changeset.
	Discard(ctx context.Context, s Service, changesetID string) error
	// Deploy deploys the service; a non-empty image overrides the document's.
	Deploy(ctx context.Context, s Service, image, title string) (deploymentID string, err error)
	Deployment(ctx context.Context, id string) (*domain.Deployment, error)
	// Rollback redeploys what ran before the failed deployment.
	Rollback(ctx context.Context, s Service, failedID string) (deploymentID string, err error)
	// Restore restores what was saved; it returns what it did for the history.
	Restore(ctx context.Context, s Service, saved []Saved) (string, error)
	// Notify records an update event in the project's activity feed (core/notify fans it out).
	Notify(ctx context.Context, s Service, kind, text string)
	// Audit records an automatic change in the audit log.
	Audit(ctx context.Context, s Service, action string, meta map[string]string)
}

// Engine runs the checks. Safe for concurrent use.
type Engine struct {
	host Host
	cfg  *config.Resolver
	log  *slog.Logger
	path string

	mu    sync.Mutex
	state map[string]*UpdateState
	work  sync.Mutex // one check or follow pass at a time
}

// New loads the state file at path ("" keeps state in memory only).
func New(host Host, cfg *config.Resolver, path string, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	e := &Engine{host: host, cfg: cfg, log: log.With("component", "autoupdate"), path: path, state: map[string]*UpdateState{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &e.state); err != nil {
				e.log.Warn("automatic update state is unreadable; following starts over", "file", path, "err", err)
				e.state = map[string]*UpdateState{}
			}
		}
	}
	return e
}

// Run ticks until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	for {
		t := time.NewTimer(setTick.Get(e.cfg, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if setEnabled.Get(e.cfg, config.Instance) {
			e.Tick(ctx, time.Now())
		}
	}
}

func inFlight(st *UpdateState) bool {
	return st.Status == StatusDeploying || st.Status == StatusSoaking || st.Status == StatusPreparing || st.DeploymentID != "" // the last: restoreLater waits for a rollback
}

// Tick checks every due service, opens waiting updates whose window opened,
// and follows backups and update deployments in progress.
func (e *Engine) Tick(ctx context.Context, now time.Time) {
	defer func() {
		if p := recover(); p != nil {
			e.log.Error("automatic update tick panicked; it retries next tick", "panic", p)
		}
	}()
	svcs, err := e.host.Services(ctx)
	if err != nil {
		e.log.Warn("automatic updates cannot list services; retrying next tick", "err", err)
		return
	}
	e.work.Lock()
	defer e.work.Unlock()
	seen := map[string]bool{}
	for _, s := range svcs {
		seen[s.Key()] = true
		st := e.get(s)
		switch {
		case st.Status == StatusDeploying || st.Status == StatusSoaking:
			e.follow(ctx, s, st, now)
		case st.Status == StatusPreparing:
			e.prepared(ctx, s, st, now)
		case st.DeploymentID != "":
			e.restoreLater(ctx, s, st, now)
		case st.Status == StatusWaiting && s.Policy.Mode == ModeAuto && st.Latest != "" && st.Latest != st.Current:
			_ = e.start(ctx, s, st, now, "Auto-update", false) // the state records why it did not start
		case !now.Before(st.NextCheck):
			e.check(ctx, s, st, now)
		}
	}
	e.mu.Lock()
	for k, st := range e.state {
		if !seen[k] && !inFlight(st) {
			delete(e.state, k) // policy turned off, or the service is gone
		}
	}
	e.mu.Unlock()
	e.save()
}

// get returns s's state, reset (history kept) when what is followed changed.
func (e *Engine) get(s Service) *UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.state[s.Key()]
	if st == nil {
		st = &UpdateState{EnvironmentID: s.EnvironmentID, ResourceID: s.ResourceID, Skipped: []string{}, History: []UpdateEvent{}, Saved: []Saved{}}
		e.state[s.Key()] = st
	}
	p2 := st.Follow == "" && !s.Policy.byTag() && st.Image == followed(s.Image) // a P2 state file: same tag, keep it
	if st.Follow != s.followKey() && !p2 && !inFlight(st) {
		if st.Follow != "" {
			st.History = append([]UpdateEvent{{At: time.Now(), Action: "following", Message: "Now following " + s.followKey()}}, st.History...)
		}
		*st = UpdateState{EnvironmentID: s.EnvironmentID, ResourceID: s.ResourceID, Skipped: []string{}, History: st.History, Saved: []Saved{}}
	}
	p := s.Policy
	st.ProjectID, st.Name, st.Kind, st.Image, st.Follow, st.Mode = s.ProjectID, s.Name, s.Kind, s.Image, s.followKey(), p.Mode
	st.Source, st.Track, st.Window, st.Before = p.source(), p.track(), p.Window, p.before()
	if st.Saved == nil {
		st.Saved = []Saved{}
	}
	return st
}

// followed drops a digest from a reference: the tag is what is followed.
func followed(ref string) string { r, _, _ := strings.Cut(ref, "@"); return r }

func (e *Engine) next(s Service, now time.Time) time.Time {
	if s.Policy.Schedule != "" {
		if sch, err := cron.ParseStandard(s.Policy.Schedule); err == nil {
			return sch.Next(now.UTC())
		}
	}
	if s.Policy.source() == SourceBase {
		return now.Add(baseInterval(e.cfg))
	}
	return now.Add(setInterval.Get(e.cfg, config.Instance))
}

func (e *Engine) record(st *UpdateState, ev UpdateEvent) {
	st.History = append([]UpdateEvent{ev}, st.History...)
	if n := setHistory.Get(e.cfg, config.Instance); len(st.History) > n {
		st.History = st.History[:n]
	}
}

// short shortens a digest to the 12 characters docker shows; tags pass through.
func short(v string) string {
	if strings.Contains(v, ",") { // the base source: one digest per base image
		parts := strings.Split(v, ",")
		for i, p := range parts {
			parts[i] = short(p)
		}
		return strings.Join(parts, ", ")
	}
	if _, h, ok := strings.Cut(v, ":"); ok && strings.HasPrefix(v, "sha256:") && len(h) >= 12 {
		return h[:12]
	}
	return v
}

// latest finds the newest version the policy allows: the version and the image that deploys it.
func (e *Engine) latest(ctx context.Context, s Service, st *UpdateState, now time.Time) (ver, image string, err error) {
	repo, tag := splitTag(s.Image)
	skip := append(slices.Clone(st.Skipped), s.Policy.Skip...)
	switch {
	case s.Policy.source() == SourceBase:
		return e.baseLatest(ctx, s, now)
	case s.Policy.source() == SourceTemplate:
		if s.TemplateImage == "" {
			return "", "", errors.New("this service was not added from a template, so the template source has nothing to follow: set its update source to image")
		}
		trepo, ttag := splitTag(s.TemplateImage)
		if trepo != repo {
			return "", "", fmt.Errorf("the template now uses %s but the service runs %s, so it can't tell which version is newer: update the image by hand or switch the update source to image", trepo, repo)
		}
		if Newer(tag, ttag) && !Skipped(ttag, skip) {
			return ttag, repo + ":" + ttag, nil
		}
		return tag, s.Image, nil
	case s.Policy.track() == TrackDigest:
		dg, err := e.host.Digest(ctx, followed(s.Image))
		return dg, pin(s.Image, dg), err
	}
	tags, err := e.host.Tags(ctx, followed(s.Image), setTagsMax.Get(e.cfg, config.Instance))
	if err != nil {
		return "", "", err
	}
	best, err := PickTag(s.Policy.track(), s.Policy.Pattern, tag, tags, skip)
	if err != nil || best == "" {
		return tag, s.Image, err
	}
	return best, repo + ":" + best, nil
}

// changelog is the release notes link an image declares (OCI annotations
// org.opencontainers.image.source / .url, https://github.com/opencontainers/image-spec/blob/main/annotations.md).
func changelog(labels map[string]string) string {
	src := strings.TrimSuffix(strings.TrimSuffix(labels["org.opencontainers.image.source"], "/"), ".git")
	for _, h := range []string{"https://github.com/", "https://gitlab.com/", "https://codeberg.org/"} {
		if strings.HasPrefix(src, h) && strings.Count(strings.TrimPrefix(src, h), "/") == 1 {
			if h == "https://gitlab.com/" {
				return src + "/-/releases"
			}
			return src + "/releases"
		}
	}
	for _, u := range []string{src, labels["org.opencontainers.image.url"]} {
		if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
			return u
		}
	}
	return ""
}

func (e *Engine) check(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	cctx, cancel := context.WithTimeout(ctx, setCheckTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	cctx = registry.InProject(cctx, s.ProjectID) // a private image is asked for with the project's own login
	ver, image, err := e.latest(cctx, s, st, now)
	st.CheckedAt = now
	if err != nil {
		st.Error, st.NextCheck = err.Error(), now.Add(setRetry.Get(e.cfg, config.Instance))
		if st.Status == "" || st.Status == StatusUpToDate {
			st.Status = StatusError
		}
		e.log.Info("automatic update check failed", "service", s.Name, "image", s.Image, "err", err)
		return
	}
	st.Error, st.NextCheck = "", e.next(s, now)
	if st.Status == StatusError {
		st.Status = ""
	}
	if s.Policy.byTag() {
		_, st.Current = splitTag(s.Image) // the document says what runs
	}
	if s.Policy.source() == SourceBase && e.baseCurrent(s, st, ver, now) {
		return // the last build says what runs; a rebuild that kept the old base is skipped
	}
	if st.Current == "" {
		st.Current, st.Latest, st.LatestImage, st.Status = ver, ver, image, StatusUpToDate
		e.record(st, UpdateEvent{At: now, Action: "following", To: ver, Message: "Following " + st.Follow + " at " + short(ver)})
		return
	}
	if ver != st.Current && s.Policy.source() != SourceBase { // a new image that cannot run here is no update yet
		running := s.Image
		if !s.Policy.byTag() {
			running = pin(s.Image, st.Current)
		}
		if err := e.host.Runs(cctx, s, image, running); err != nil {
			e.dropStaged(ctx, s, st)
			st.Status, st.Latest, st.LatestImage, st.Error = StatusError, st.Current, s.Image, err.Error()
			return
		}
	}
	isNew := ver != st.Latest
	st.Latest, st.LatestImage = ver, image
	switch {
	case ver == st.Current:
		st.Status, st.Changelog, st.Waiting = StatusUpToDate, "", ""
		e.dropStaged(ctx, s, st)
		return
	case slices.Contains(st.Skipped, ver) || Skipped(ver, s.Policy.Skip):
		st.Status = StatusSkipped
		return
	}
	if isNew || st.FoundAt.IsZero() {
		st.FoundAt = now
		if image != "" { // none for the base source
			if labels, err := e.host.Labels(cctx, image); err == nil {
				st.Changelog = changelog(labels)
			}
		}
		e.record(st, UpdateEvent{At: now, Action: "found", From: st.Current, To: ver, Changelog: st.Changelog,
			Message: fmt.Sprintf("%s: %s is available (running %s)", s.Name, short(ver), short(st.Current))})
	}
	mode := s.Policy.Mode
	if mode == ModeAuto && s.Kind == string(domain.KindDatabase) && !s.Policy.DBMajor && s.Policy.byTag() && MajorChange(st.Current, ver) {
		mode = ModeStage // a database's major version usually needs a dump and restore
		if isNew {
			e.record(st, UpdateEvent{At: now, Action: "staged", From: st.Current, To: ver,
				Message: "A database major version is staged for review instead of applied (autoupdate.database_major_auto is off): its data usually needs a dump and restore"})
		}
	}
	switch mode {
	case ModeAuto:
		_ = e.start(ctx, s, st, now, "Auto-update", false) // the state records why it did not start
	case ModeStage:
		if st.Status != StatusStaged || isNew {
			e.stage(ctx, s, st, now)
		}
	default:
		if (st.Status != StatusAvailable || isNew) && e.baseAnnounce(s, st, ver) {
			e.host.Notify(ctx, s, "image.update.available", fmt.Sprintf("Update available for %s: %s → %s", s.Name, short(st.Current), short(ver)))
		}
		st.Status = StatusAvailable
	}
}

// stage readies an update for review: a changeset with the new tag, or (digest
// track, where the document doesn't change) the new image pulled ahead.
func (e *Engine) stage(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	if s.Policy.byTag() {
		id, err := e.host.Stage(ctx, s, st.LatestImage, fmt.Sprintf("Update %s to %s", s.Name, st.Latest))
		if err != nil {
			st.Status, st.Error = StatusAvailable, "staging the changeset failed: "+err.Error()
			return
		}
		st.ChangesetID = id
	} else if s.Policy.source() == SourceBase {
		// Nothing to pull ahead: applying it rebuilds the service.
	} else if err := e.host.Prefetch(ctx, st.LatestImage); err != nil {
		e.log.Info("could not pre-pull a staged update; it is pulled on deploy", "image", st.LatestImage, "err", err)
	}
	st.Status = StatusStaged
	e.record(st, UpdateEvent{At: now, Action: "staged", From: st.Current, To: st.Latest, Changelog: st.Changelog, Message: "Update to " + short(st.Latest) + " waits for review"})
	if !e.baseAnnounce(s, st, st.Latest) {
		return
	}
	e.host.Notify(ctx, s, "image.update.staged", fmt.Sprintf("Update for %s is ready to review (%s → %s)", s.Name, short(st.Current), short(st.Latest)))
}

func (e *Engine) dropStaged(ctx context.Context, s Service, st *UpdateState) {
	if st.ChangesetID != "" {
		if err := e.host.Discard(ctx, s, st.ChangesetID); err != nil {
			e.log.Info("could not discard a staged update changeset", "changeset", st.ChangesetID, "err", err)
		}
		st.ChangesetID = ""
	}
}

// pin returns ref pinned to digest (tag kept for readability).
func pin(ref, dg string) string { return followed(ref) + "@" + dg }

// start begins applying st.Latest: window (automatic only), gate, saving, deploy.
func (e *Engine) start(ctx context.Context, s Service, st *UpdateState, now time.Time, why string, manual bool) error {
	if !manual {
		open, next, err := windowState(s.Policy.Window, s.Policy.WindowLength, now)
		if err != nil {
			st.Status, st.Error = StatusWaiting, err.Error()
			return err
		}
		if !open {
			if st.Status != StatusWaiting {
				e.record(st, UpdateEvent{At: now, Action: "waiting", From: st.Current, To: st.Latest, Message: "Waits for the maintenance window (" + next.Format("Mon Jan 2 15:04 UTC") + ")"})
			}
			st.Status, st.WindowOpens, st.Waiting = StatusWaiting, next, "Outside the maintenance window"
			return nil
		}
	}
	// The gates seam (docs/26-p2b-build.md) has the last word on whether a deploy may start.
	if err := e.host.Gate(ctx, s); err != nil {
		if st.Status != StatusWaiting || st.Waiting != err.Error() {
			e.record(st, UpdateEvent{At: now, Action: "waiting", From: st.Current, To: st.Latest, Message: "Held by a deploy gate: " + err.Error()})
		}
		st.Status, st.Waiting = StatusWaiting, err.Error()
		return err
	}
	st.Waiting, st.WindowOpens = "", time.Time{}
	st.Target, st.TargetImage, st.FromImage, st.DeploymentID = st.Latest, st.LatestImage, s.Image, ""
	if b := s.Policy.before(); b != BeforeNone {
		saved, err := e.host.Save(ctx, s, b)
		st.Saved = saved
		if st.Saved == nil {
			st.Saved = []Saved{}
		}
		if err != nil {
			msg := "saving before the update failed, so it did not deploy: " + err.Error()
			st.Status, st.Error, st.Target, st.TargetImage = StatusFailed, msg, "", ""
			e.record(st, UpdateEvent{At: now, Action: "failed", From: st.Current, To: st.Latest, Saved: saved, Message: msg})
			e.host.Notify(ctx, s, "image.update.failed", s.Name+": "+msg)
			return errors.New(msg)
		}
		st.Status, st.PreparedAt = StatusPreparing, now
		e.record(st, UpdateEvent{At: now, Action: "preparing", From: st.Current, To: st.Latest, Saved: slices.Clone(saved), Message: why + ": saving " + b + " before updating"})
		e.prepared(ctx, s, st, now)
		return nil
	}
	st.Saved = []Saved{}
	return e.deploy(ctx, s, st, now, why)
}

// prepared moves an update on once every backup taken for it finished.
func (e *Engine) prepared(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	fail := func(msg string) {
		st.Status, st.Error, st.Target, st.TargetImage = StatusFailed, msg, "", ""
		e.record(st, UpdateEvent{At: now, Action: "failed", From: st.Current, To: st.Latest, Saved: slices.Clone(st.Saved), Message: msg})
		e.host.Notify(ctx, s, "image.update.failed", s.Name+": "+msg)
	}
	for i, sv := range st.Saved {
		if sv.Kind != "backup" || sv.State != "pending" {
			continue
		}
		state, msg, err := e.host.BackupState(ctx, sv.ID)
		if err != nil {
			e.log.Info("cannot read a pre-update backup; retrying", "backup", sv.ID, "err", err)
			return
		}
		st.Saved[i].State, st.Saved[i].Error = state, msg
		if state == "failed" {
			fail("the backup before the update failed (" + msg + "), so the update did not deploy. Fix the backup (Backups tab), then check again")
			return
		}
		if state == "pending" {
			if now.Sub(st.PreparedAt) > setPrepareTimeout.Get(e.cfg, config.Instance) {
				fail("the backup before the update did not finish within autoupdate.prepare_timeout, so the update did not deploy. See the backup's logs; raise the timeout for large data")
			}
			return
		}
	}
	_ = e.deploy(ctx, s, st, now, "Update")
}

func (e *Engine) deploy(ctx context.Context, s Service, st *UpdateState, now time.Time, why string) error {
	fail := func(msg string) error {
		st.Status, st.Error, st.Target, st.TargetImage = StatusFailed, msg, "", ""
		e.record(st, UpdateEvent{At: now, Action: "failed", To: st.Latest, Message: msg})
		return errors.New(msg)
	}
	ver, image := st.Target, st.TargetImage
	if ver == "" {
		ver, image = st.Latest, st.LatestImage
		st.Target, st.TargetImage, st.FromImage = ver, image, s.Image
	}
	if s.Policy.byTag() {
		if st.ChangesetID == "" {
			id, err := e.host.Stage(ctx, s, image, fmt.Sprintf("%s: %s to %s", why, s.Name, ver))
			if err != nil {
				return fail("staging the new image failed: " + err.Error())
			}
			st.ChangesetID = id
		}
		if err := e.host.ApplyStaged(ctx, s, st.ChangesetID); err != nil {
			return fail("applying the update changeset failed: " + err.Error() + ". Review it in the environment's changes, or skip this version")
		}
		st.ChangesetID = ""
	}
	id, err := e.host.Deploy(ctx, s, image, fmt.Sprintf("%s: %s to %s", why, s.Name, short(ver)))
	if err != nil {
		return fail("deploying the update failed: " + err.Error())
	}
	st.Status, st.DeploymentID, st.LiveAt, st.Error = StatusDeploying, id, time.Time{}, ""
	e.record(st, UpdateEvent{At: now, Action: "deploying", From: st.Current, To: ver, DeploymentID: id, Changelog: st.Changelog, Saved: slices.Clone(st.Saved), Message: why + ": deploying " + short(ver)})
	e.host.Audit(ctx, s, "image.update.deploy", map[string]string{"from": st.Current, "to": ver, "image": image, "deploymentId": id, "why": why})
	return nil
}

func (e *Engine) soak(s Service) time.Duration {
	if s.Policy.Soak > 0 {
		return s.Policy.Soak
	}
	return setSoak.Get(e.cfg, config.Instance)
}

// revert puts the previous image back into the document (tag updates).
func (e *Engine) revert(ctx context.Context, s Service, st *UpdateState) string {
	if !s.Policy.byTag() || st.FromImage == "" {
		return ""
	}
	id, err := e.host.Stage(ctx, s, st.FromImage, "Revert failed update of "+s.Name)
	if err == nil {
		err = e.host.ApplyStaged(ctx, s, id)
	}
	if err != nil {
		return fmt.Sprintf(" The service's image could not be set back to %s (%v): set it by hand in Settings › Source.", st.FromImage, err)
	}
	return " The service's image is set back to " + st.FromImage + "."
}

// restore brings back what was saved before an update that failed.
func (e *Engine) restore(ctx context.Context, s Service, st *UpdateState, now time.Time) string {
	r, err := e.host.Restore(ctx, s, st.Saved)
	if err != nil {
		r = "restoring what was saved failed: " + err.Error() + ". Restore it by hand from the update's history"
	}
	e.record(st, UpdateEvent{At: now, Action: "restored", Saved: slices.Clone(st.Saved), Message: r})
	e.host.Audit(ctx, s, "image.update.restore", map[string]string{"version": st.Target})
	return r
}

const willRestore = " What was saved before the update is restored when the rollback is over."

// restoreLater does so once the rollback is over, st.DeploymentID: a restore
// works with the running service.
func (e *Engine) restoreLater(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	d, err := e.host.Deployment(ctx, st.DeploymentID)
	if err != nil {
		e.log.Info("automatic update cannot read its rollback; retrying", "deployment", st.DeploymentID, "err", err)
		return
	}
	switch d.State {
	case domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying:
		if now.Sub(d.CreatedAt) <= setDeployTimeout.Get(e.cfg, config.Instance) {
			return
		}
	}
	msg := e.restore(ctx, s, st, now)
	st.Error = strings.TrimSuffix(st.Error, willRestore) + " " + msg
	st.Target, st.TargetImage, st.DeploymentID = "", "", ""
	e.host.Notify(ctx, s, "image.update.restored", s.Name+": "+msg)
}

func (e *Engine) follow(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	d, err := e.host.Deployment(ctx, st.DeploymentID)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		e.log.Info("automatic update cannot read its deployment; retrying", "deployment", st.DeploymentID, "err", err)
		return
	}
	giveUp := func(status, action, msg, rollback string) {
		switch {
		case !s.Policy.Restore || len(st.Saved) == 0:
			rollback = ""
		case rollback != "":
			msg += willRestore
		default:
			msg += " " + e.restore(ctx, s, st, now)
		}
		st.Skipped = append(st.Skipped, st.Target)
		st.Status, st.Error = status, msg
		e.record(st, UpdateEvent{At: now, Action: action, From: st.Current, To: st.Target, DeploymentID: st.DeploymentID, Saved: slices.Clone(st.Saved), Message: msg})
		e.host.Notify(ctx, s, "image.update."+action, s.Name+": "+msg)
		if st.DeploymentID = rollback; rollback == "" { // else restoreLater goes on
			st.Target, st.TargetImage = "", ""
		}
	}
	switch d.State {
	case domain.DeployActive, domain.DeploySleeping:
		if st.Status == StatusDeploying {
			st.Status, st.LiveAt = StatusSoaking, now
		}
		if now.Sub(st.LiveAt) >= e.soak(s) {
			msg := fmt.Sprintf("Updated %s from %s to %s", s.Name, short(st.Current), short(st.Target))
			e.record(st, UpdateEvent{At: now, Action: "updated", From: st.Current, To: st.Target, DeploymentID: st.DeploymentID, Changelog: st.Changelog, Saved: slices.Clone(st.Saved), Message: msg})
			e.host.Notify(ctx, s, "image.update.applied", msg)
			st.Current, st.Status, st.Target, st.TargetImage, st.DeploymentID = st.Target, StatusUpToDate, "", "", ""
			if st.Latest != st.Current {
				st.Status = StatusAvailable
			}
		}
	case domain.DeployCrashed:
		if st.Status == StatusSoaking && s.Policy.Rollback {
			id, err := e.host.Rollback(ctx, s, st.DeploymentID)
			msg := fmt.Sprintf("%s crashed within the soak period; rolled back (%s). The version is skipped from now on.", short(st.Target), id)
			if err != nil {
				msg = fmt.Sprintf("%s crashed within the soak period and the rollback failed: %v. Roll back by hand from the Deployments tab.", short(st.Target), err)
			}
			giveUp(StatusRolledBack, "rolled-back", msg+e.revert(ctx, s, st), id)
			return
		}
		giveUp(StatusFailed, "failed", short(st.Target)+" crashed after going live. The version is skipped from now on; turn on Roll back on failure to roll back automatically.", "")
	case domain.DeployFailed:
		giveUp(StatusFailed, "failed", short(st.Target)+" failed to deploy (see its deployment's logs); the previous deployment kept serving. The version is skipped from now on."+e.revert(ctx, s, st), "")
	case domain.DeployPaused:
		// The service is paused (D128): the update waits, and soaks once someone resumes it.
	case domain.DeploySkipped, domain.DeployCancelled, domain.DeployRemoved, domain.DeployDraining:
		// Superseded or aborted by someone: let the next check decide again.
		st.Status, st.Target, st.TargetImage, st.DeploymentID = StatusAvailable, "", "", ""
		e.record(st, UpdateEvent{At: now, Action: "skipped", DeploymentID: d.ID, Message: "The update deployment was " + string(d.State) + " (superseded or aborted)"})
	default:
		if now.Sub(d.CreatedAt) > setDeployTimeout.Get(e.cfg, config.Instance) {
			giveUp(StatusFailed, "failed", fmt.Sprintf("%s did not go live within autoupdate.deploy_timeout.", short(st.Target))+e.revert(ctx, s, st), "")
		}
	}
}

// ErrUnknown means the service is not followed (no image, or its policy is off).
var ErrUnknown = errors.New("this service has automatic updates off: set its Updates setting (imageUpdates) to notify, stage or auto, or set the project default autoupdate.default.mode")

func (e *Engine) find(ctx context.Context, envID, resID string) (Service, error) {
	svcs, err := e.host.Services(ctx)
	if err != nil {
		return Service{}, err
	}
	for _, s := range svcs {
		if s.EnvironmentID == envID && s.ResourceID == resID {
			return s, nil
		}
	}
	return Service{}, ErrUnknown
}

// Check checks one service now, whatever its schedule. In auto mode an
// update found is applied (window and gates permitting).
func (e *Engine) Check(ctx context.Context, envID, resID string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	if !inFlight(st) {
		e.check(ctx, s, st, time.Now())
	}
	e.save()
	return e.snapshot(st), nil
}

// ErrNothing means there is no update to apply.
var ErrNothing = errors.New("there is no update to apply: the service runs the newest version its track allows. Check again later, or widen its track (imageUpdateTrack)")

// ErrBusy means an update is already in progress.
var ErrBusy = errors.New("an update is already in progress: wait for it, or abort its deployment in the Deployments tab")

// Apply applies the newest version now, in any mode and outside the window
// (skipped versions too, since a person asked). Gates still apply.
func (e *Engine) Apply(ctx context.Context, envID, resID string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	switch {
	case inFlight(st):
		return e.snapshot(st), ErrBusy
	case st.Latest == "" || st.Latest == st.Current:
		return e.snapshot(st), ErrNothing
	}
	st.Skipped = slices.DeleteFunc(st.Skipped, func(d string) bool { return d == st.Latest })
	err = e.start(ctx, s, st, time.Now(), "Update", true)
	e.save()
	return e.snapshot(st), err
}

// Skip puts a version (default: the newest) on the service's skip list and
// drops its staged changeset.
func (e *Engine) Skip(ctx context.Context, envID, resID, ver string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	if ver == "" {
		ver = st.Latest
	}
	if ver == "" || ver == st.Current {
		return e.snapshot(st), ErrNothing
	}
	if !slices.Contains(st.Skipped, ver) {
		st.Skipped = append(st.Skipped, ver)
	}
	if ver == st.Latest && !inFlight(st) {
		st.Status, st.Waiting = StatusSkipped, ""
		e.dropStaged(ctx, s, st)
	}
	e.record(st, UpdateEvent{At: time.Now(), Action: "skipped", To: ver, Message: "Skipped " + short(ver) + " by hand"})
	e.save()
	return e.snapshot(st), nil
}

// Unskip takes a version off the service's skip list; the next check offers it again.
func (e *Engine) Unskip(ctx context.Context, envID, resID, ver string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	st.Skipped = slices.DeleteFunc(st.Skipped, func(d string) bool { return d == ver })
	st.NextCheck = time.Time{}
	e.save()
	return e.snapshot(st), nil
}

// Status returns one service's state (nil when it was never checked).
func (e *Engine) Status(envID, resID string) *UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(e.state[envID+"/"+resID])
}

// List returns every followed service of a project ("" = all), by name.
func (e *Engine) List(projectID string) []*UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []*UpdateState{}
	for _, st := range e.state {
		if projectID == "" || st.ProjectID == projectID {
			out = append(out, e.snapshotLocked(st))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name || out[i].Name == out[j].Name && out[i].EnvironmentID < out[j].EnvironmentID
	})
	return out
}

func (e *Engine) snapshot(st *UpdateState) *UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(st)
}

func (e *Engine) snapshotLocked(st *UpdateState) *UpdateState {
	if st == nil {
		return nil
	}
	c := *st
	c.Skipped = slices.Clone(st.Skipped)
	c.History = slices.Clone(st.History)
	c.Saved = slices.Clone(st.Saved)
	return &c
}

func (e *Engine) save() {
	if e.path == "" {
		return
	}
	e.mu.Lock()
	b, err := json.Marshal(e.state)
	e.mu.Unlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(e.path), 0o750); err == nil {
		tmp := e.path + ".tmp"
		if err = os.WriteFile(tmp, b, 0o640); err == nil {
			err = os.Rename(tmp, e.path)
		}
		if err != nil {
			e.log.Warn("could not save automatic update state; it is rebuilt from the next checks", "file", e.path, "err", err)
		}
	}
}
