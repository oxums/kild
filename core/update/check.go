package update

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/initsys"
)

// Checker is the server's side of updates: it looks for new releases on a
// schedule (update.check.*), reports status, and hands the dashboard's
// "Update" click to root through <data>/update/request.json. It never
// installs anything itself: the server is unprivileged.
type Checker struct {
	Cfg     *config.Resolver
	DataDir string
	Version string // the running server's version
	Source  *Source
	Sys     System
	// OnAvailable is called once per newly found version (the notification seam:
	// core/notify plugs in here).
	OnAvailable func(ctx context.Context, r Release)
	// AutoStart is called with OnAvailable's version before Check returns, so
	// the status Check's caller reads next already shows an update it started.
	AutoStart func(ctx context.Context, r Release)
	// OnFinished is called once per finished update or rollback the server sees.
	OnFinished func(ctx context.Context, s Summary)

	mu   sync.Mutex
	last checkRecord
	unit string // this server's systemd unit, "" when not under systemd
	// watcher is this install's marker when another init system runs it (D194).
	watcher     initsys.Marker
	watched     bool
	watcherOnce sync.Once
}

type checkRecord struct {
	CheckedAt time.Time `json:"checkedAt,omitzero"`
	Channel   string    `json:"channel"`
	Latest    *Release  `json:"latest,omitempty"`
	Error     *Error    `json:"error,omitempty"`
	Notified  string    `json:"notified,omitempty"` // last version OnAvailable was called for
	Finished  string    `json:"finished,omitempty"` // last run id OnFinished was called for
}

// Capability says whether the dashboard can start updates on this host.
type Capability struct {
	Enabled bool   `json:"enabled"`
	Unit    string `json:"unit,omitempty" doc:"The systemd unit that applies requests, e.g. kild-update.service; under OpenRC, runit and SysVinit the watcher service, e.g. kild-update."`
	Reason  *Error `json:"reason,omitempty" doc:"Why the dashboard cannot update, and how to enable it."`
}

// Status is everything Settings › Updates shows.
type Status struct {
	Current      string     `json:"current"`
	Channel      string     `json:"channel"`
	CheckEnabled bool       `json:"checkEnabled"`
	CheckedAt    time.Time  `json:"checkedAt,omitzero"`
	NextCheck    time.Time  `json:"nextCheck,omitzero"`
	Latest       *Release   `json:"latest,omitempty"`
	Available    bool       `json:"available" doc:"Latest is newer than the running version."`
	CheckError   *Error     `json:"checkError,omitempty"`
	Pending      *Request   `json:"pending,omitempty" doc:"A request written by the dashboard that root has not picked up yet."`
	Run          *State     `json:"run,omitempty" doc:"The current or last update run."`
	Stale        bool       `json:"stale,omitempty" doc:"Run says running but has not moved for update.health.timeout + 10 minutes: the updater was killed."`
	History      []Summary  `json:"history"`
	Dashboard    Capability `json:"dashboard"`
	Source       string     `json:"source" doc:"Where releases come from (update.base_url, or GitHub)."`
	Signature    string     `json:"signature" enum:"auto,require,off"`
}

func (c *Checker) src() *Source {
	if c.Source == nil {
		c.Source = NewSource()
	}
	return c.Source
}

// Changelog is the release notes of version, or of the running version when empty.
func (c *Checker) Changelog(ctx context.Context, version string) (Release, error) {
	if version == "" {
		version = c.Version
	}
	v, ok := ParseVersion(version)
	if !ok {
		return Release{}, &Error{Code: CodeBadRequest, What: "kild " + version + " has no release notes",
			Why: "it is a development build, not a release", Fix: "read the commits it was built from with git log, or install a release (sudo kild update)"}
	}
	return c.src().Notes(ctx, v.Raw)
}

func (c *Checker) open() (*dataDir, error) { return openDataDir(c.DataDir, -1, -1) }

// load reads check.json once.
func (c *Checker) load() {
	if !c.last.CheckedAt.IsZero() || c.last.Channel != "" {
		return
	}
	if d, err := c.open(); err == nil {
		_ = d.readJSON(checkFile, &c.last)
		_ = d.Close()
	}
}

func (c *Checker) persist() {
	d, err := c.open()
	if err != nil {
		return
	}
	defer func() { _ = d.Close() }()
	if d.mkdir(dirName, 0o750) == nil {
		_ = d.writeJSON(checkFile, c.last)
	}
}

// Run checks on schedule until ctx ends. It wakes every minute, so setting
// changes apply without a restart.
func (c *Checker) Run(ctx context.Context) {
	c.mu.Lock()
	c.load()
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return
	case <-time.After(SetCheckDelay.Get(c.Cfg, config.Instance)):
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		c.seeFinished(ctx)
		c.mu.Lock()
		due := SetCheckEnabled.Get(c.Cfg, config.Instance) &&
			time.Since(c.last.CheckedAt) >= SetCheckInterval.Get(c.Cfg, config.Instance)
		c.mu.Unlock()
		if due {
			_, _ = c.Check(Scheduled(ctx))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Check looks for the newest release on the configured channel now.
func (c *Checker) Check(ctx context.Context) (*Release, error) {
	ch := SetChannel.Get(c.Cfg, config.Instance)
	var delay time.Duration
	if ch == "stable" {
		delay = SetStableDelay.Get(c.Cfg, config.Instance)
	}
	rel, err := c.src().LatestAged(ctx, ch, delay, time.Now())
	notified, out, err := c.saveCheck(ctx, ch, rel, err)
	if notified && c.AutoStart != nil {
		c.AutoStart(context.WithoutCancel(ctx), rel) // outside c.mu: Request takes it
	}
	return out, err
}

// saveCheck saves a check's result and reports whether rel is newly available.
func (c *Checker) saveCheck(ctx context.Context, ch string, rel Release, err error) (bool, *Release, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	c.last.CheckedAt, c.last.Channel = time.Now().UTC(), ch
	if IsCode(err, CodeHeld) { // nothing old enough yet: not a failure, and nothing to offer
		c.last.Latest, c.last.Error = nil, nil
		c.persist()
		return false, nil, nil
	}
	if err != nil {
		c.last.Error = AsError(err)
		c.persist()
		return false, nil, err
	}
	c.last.Latest, c.last.Error = &rel, nil
	notify := c.newer(rel.Version) && c.last.Notified != rel.Version
	if notify {
		c.last.Notified = rel.Version
	}
	c.persist()
	if notify && c.OnAvailable != nil {
		go c.OnAvailable(context.WithoutCancel(ctx), rel)
	}
	return notify, &rel, nil
}

func (c *Checker) newer(v string) bool {
	tv, ok := ParseVersion(v)
	cv, cok := ParseVersion(c.Version)
	return ok && cok && tv.Compare(cv) > 0
}

// seeFinished calls OnFinished once for a run root finished.
func (c *Checker) seeFinished(ctx context.Context) {
	rec := c.record()
	if rec.Run == nil || rec.Run.Phase == PhaseRunning {
		return
	}
	c.mu.Lock()
	c.load()
	seen := c.last.Finished == rec.Run.ID
	if !seen {
		c.last.Finished = rec.Run.ID
		c.persist()
	}
	c.mu.Unlock()
	if !seen && c.OnFinished != nil {
		c.OnFinished(ctx, rec.Run.summary())
	}
}

func (c *Checker) record() Record {
	var r Record
	if d, err := c.open(); err == nil {
		_ = d.readJSON(statusFile, &r)
		_ = d.Close()
	}
	return r
}

// Status reports the running version, the last check, the current run and
// whether the dashboard can update.
func (c *Checker) Status(ctx context.Context) Status {
	c.mu.Lock()
	c.load()
	last := c.last
	c.mu.Unlock()
	r, ch := c.Cfg, config.Instance
	st := Status{Current: c.Version, Channel: SetChannel.Get(r, ch), CheckEnabled: SetCheckEnabled.Get(r, ch),
		CheckedAt: last.CheckedAt, Latest: last.Latest, CheckError: last.Error, History: []Summary{},
		Source: c.src().DownloadBase(), Signature: SetSignature.Get(trustedConfig(), ch)}
	if last.Latest != nil {
		st.Available = c.newer(last.Latest.Version)
	}
	if st.CheckEnabled && !last.CheckedAt.IsZero() {
		st.NextCheck = last.CheckedAt.Add(SetCheckInterval.Get(r, ch))
	}
	rec := c.record()
	st.Run = rec.Run
	if rec.History != nil {
		st.History = rec.History
	}
	if st.Run != nil && st.Run.Phase == PhaseRunning &&
		time.Since(st.Run.UpdatedAt) > SetHealthTimeout.Get(r, ch)+10*time.Minute {
		st.Stale = true
	}
	if d, err := c.open(); err == nil {
		var p Request
		if d.readJSON(requestFile, &p) == nil {
			st.Pending = &p
		}
		_ = d.Close()
	}
	st.Dashboard = c.capability(ctx)
	return st
}

// capability: the server runs as a systemd unit and <unit>-update.path is
// active, or under another init system and its <name>-update watcher runs.
func (c *Checker) capability(ctx context.Context) Capability {
	c.watcherOnce.Do(func() { // the marker does not change while the server runs
		m, ok := initsys.MarkerFor(c.DataDir)
		c.watcher, c.watched = m, ok && m.Init != initsys.Systemd && m.Init != initsys.None
	})
	if m := c.watcher; c.watched {
		upd := m.Name + "-update"
		if _, ok := initsys.Alive(initsys.PIDFile(upd)); !ok {
			return Capability{Unit: upd, Reason: &Error{Code: CodeNoDashboard, What: "one-click updates are off on this host",
				Why: "the " + upd + " service, which hands dashboard requests to root, is not running",
				Fix: "start it: " + m.Init.Hint("start", upd) + "  (if it does not exist, rerun the installer: sh install.sh --name " + m.Name + ")"}}
		}
		return Capability{Enabled: true, Unit: upd}
	}
	if c.unit == "" {
		c.unit = selfUnit()
	}
	if c.unit == "" || c.Sys == nil {
		return Capability{Reason: &Error{Code: CodeNoDashboard, What: "updates cannot be started from the dashboard here",
			Why: "no init system runs this server as a service (kild dev, started by hand, or installed with --init none)",
			Fix: "install with install.sh to get one-click updates, or update from a shell: sudo kild update"}}
	}
	upd := c.unit + "-update"
	out, err := c.Sys.Systemctl(ctx, "show", upd+".path", "-p", "ActiveState", "--value")
	if err != nil || strings.TrimSpace(out) != "active" {
		return Capability{Unit: upd + ".service", Reason: &Error{Code: CodeNoDashboard, What: "one-click updates are off on this host",
			Why: upd + ".path, which hands dashboard requests to root, is not active (installed by an older installer?)",
			Fix: "enable it: sudo systemctl enable --now " + upd + ".path  (if it does not exist, rerun the installer: sh install.sh --name " + c.unit + ")"}}
	}
	return Capability{Enabled: true, Unit: upd + ".service"}
}

// selfUnit is this process's systemd service name from /proc/self/cgroup
// (a variable so tests don't see the unit their own runner runs in).
var selfUnit = func() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	return unitFromCgroup(string(b))
}

func unitFromCgroup(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		i := strings.LastIndexByte(line, '/')
		if i < 0 {
			continue
		}
		if name, ok := strings.CutSuffix(strings.TrimSpace(line[i+1:]), ".service"); ok && name != "" {
			return name
		}
	}
	return ""
}

// Request asks root to update to version ("": the newest found) or to roll
// back, through the <unit>-update.path unit.
func (c *Checker) Request(ctx context.Context, action, version string, restoreDB bool, by string) (Status, error) {
	st := c.Status(ctx)
	if !st.Dashboard.Enabled {
		return st, st.Dashboard.Reason
	}
	if st.Pending != nil || st.Run != nil && st.Run.Phase == PhaseRunning && !st.Stale {
		return st, &Error{Code: CodeBusy, What: "an update is already in progress", Why: "only one update runs at a time",
			Fix: "wait for it to finish; its progress shows here"}
	}
	if action == "update" {
		if version == "" && st.Latest != nil {
			version = st.Latest.Version
		}
		if version == "" {
			return st, &Error{Code: CodeNoRelease, What: "no version to update to", Why: "no check has found a release yet", Fix: "check for updates first"}
		}
		if !c.newer(version) {
			return st, &Error{Code: CodeUpToDate, What: "kild " + c.Version + " is already the newest", Why: version + " is not newer",
				Fix: "nothing to do; to go back use Roll back"}
		}
	}
	req := Request{ID: domain.NewID("upr"), Action: action, Version: strings.TrimPrefix(version, "v"), RestoreDB: restoreDB,
		RequestedBy: by, At: time.Now().UTC(), Settings: RequestSettings(c.Cfg)}
	d, err := c.open()
	if err != nil {
		return st, err
	}
	defer func() { _ = d.Close() }()
	if err := d.mkdir(dirName, 0o750); err != nil {
		return st, err
	}
	if err := d.writeJSON(requestFile, req); err != nil {
		return st, err
	}
	st.Pending = &req
	return st, nil
}
