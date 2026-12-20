package scan

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/helpers"
)

// The downloadable scanner tools: Syft, Grype and Grype's database. Nothing
// is fetched until an admin asks (a row's Download, Download all, the API or
// CLI) or turns scanning on; each download is resumable, checksummed and
// reports progress live (kind scan.tool on the instance topic).

var SetProgressEvery = config.NewDuration("scan.tools.progress_interval", 250*time.Millisecond, config.GroupOf(group), config.UnitOf("ms"),
	config.Range(50, 10_000), config.IsAdvanced(),
	config.Desc("Download progress interval", "How often a tool download's progress is sent to the people watching. Phase changes are sent at once."))

// Tool names.
const (
	ToolSyft  = HelperSyft
	ToolGrype = HelperGrype
	ToolDB    = "db"
)

// ToolNames lists the tools in the order they are fetched.
var ToolNames = []string{ToolSyft, ToolGrype, ToolDB}

// Tool states.
const (
	ToolMissing     = "missing"
	ToolDownloading = "downloading"
	ToolInstalled   = "installed"
	ToolUpdate      = "update"
	ToolFailed      = "failed"
)

// Progress is a tool download's progress.
type Progress struct {
	Phase string `json:"phase" enum:"waiting,download,retry,verify,extract,check" doc:"Where the download is."`
	Done  int64  `json:"done,omitempty"`
	Total int64  `json:"total,omitempty" doc:"0: unknown (the database download reports no size)."`
}

// Tool is one downloadable scanner tool as the settings screen shows it.
type Tool struct {
	Name         string    `json:"name" enum:"syft,grype,db"`
	Title        string    `json:"title"`
	Description  string    `json:"description"`
	State        string    `json:"state" enum:"missing,downloading,installed,update,failed"`
	Version      string    `json:"version,omitempty" doc:"Installed: its version (the database: its schema and build date)."`
	Latest       string    `json:"latest,omitempty" doc:"The version a download fetches (the pinned one; the database: newest)."`
	Size         int64     `json:"size,omitempty" doc:"Bytes on disk."`
	DownloadSize int64     `json:"downloadSize,omitempty" doc:"Bytes a download fetches, when known."`
	Date         time.Time `json:"date,omitzero" doc:"When it was downloaded (the database: when it was built)."`
	Path         string    `json:"path,omitempty"`
	Progress     *Progress `json:"progress,omitempty"`
	Problem      *Problem  `json:"problem,omitempty"`
	Platform     string    `json:"platform"`
}

// Tools manages the downloads. Safe for concurrent use.
type Tools struct {
	Helpers *helpers.Manager
	Exec    *Exec
	Config  *config.Resolver
	Publish func(domain.Event)

	mu       sync.Mutex
	ctx      context.Context
	progress map[string]*Progress
	failed   map[string]*Problem
	dbNewer  bool
	last     map[string]time.Time
}

// Start sets the context downloads run under (the server's).
func (t *Tools) Start(ctx context.Context) {
	t.mu.Lock()
	t.ctx = ctx
	t.mu.Unlock()
}

func (t *Tools) init() {
	if t.progress == nil {
		t.progress, t.failed, t.last = map[string]*Progress{}, map[string]*Problem{}, map[string]time.Time{}
	}
}

// List reports every tool.
func (t *Tools) List() []Tool {
	out := make([]Tool, 0, len(ToolNames))
	for _, n := range ToolNames {
		out = append(out, t.Get(n))
	}
	return out
}

var titles = map[string][2]string{
	ToolSyft:  {"Syft", "Makes each image's bill of materials"},
	ToolGrype: {"Grype", "Matches bills of materials against the database"},
	ToolDB:    {"Vulnerability database", "Grype's advisories, refreshed every scan.db.interval"},
}

// Get reports one tool.
func (t *Tools) Get(name string) Tool {
	tl := Tool{Name: name, Title: titles[name][0], Description: titles[name][1], Platform: t.Helpers.Platform()}
	t.mu.Lock()
	t.init()
	prog, prob, newer := t.progress[name], t.failed[name], t.dbNewer
	t.mu.Unlock()
	if name == ToolDB {
		meta, path, ok := t.Exec.DBInfo()
		tl.DownloadSize = 250 << 20 // shortcut: Anchore publishes no size before download; ~244 MB on 2026-12-20, update when it grows
		if ok {
			tl.State, tl.Version, tl.Size, tl.Date, tl.Path = ToolInstalled, meta.Schema+" · built "+meta.Built.UTC().Format("2006-01-02"), meta.SizeBytes, meta.Built, path
			if newer || time.Since(meta.Built) > SetDBMaxAge.Get(t.Config, config.Instance) {
				tl.State, tl.Latest = ToolUpdate, "newer"
			}
		} else {
			tl.State = ToolMissing
		}
	} else {
		var st helpers.Status
		for _, s := range t.Helpers.List() {
			if s.Name == name {
				st = s
			}
		}
		tl.Latest, tl.Path = st.Version, st.Path
		switch {
		case !st.Supported:
			tl.State, tl.Problem = ToolFailed, &Problem{What: name + " cannot run here", Why: st.Problem,
				Fix: "run Kild on linux/amd64 or linux/arm64, or set helpers." + name + ".url, .version and .sha256 to a build for " + st.Platform}
		case st.Cached:
			tl.State, tl.Version, tl.Size = ToolInstalled, st.Version, st.Size
			if inst := t.Helpers.Installed(name); len(inst) > 0 {
				for _, i := range inst {
					if i.Version == st.Version {
						tl.Date = i.FetchedAt
					}
				}
			}
		default:
			tl.State, tl.DownloadSize = ToolMissing, st.Size
			if inst := t.Helpers.Installed(name); len(inst) > 0 { // an older version, left by a Kild upgrade
				tl.State, tl.Version, tl.Size, tl.Date, tl.Path = ToolUpdate, inst[0].Version, inst[0].Size, inst[0].FetchedAt, inst[0].Path
			}
		}
	}
	if prob != nil && tl.State != ToolInstalled {
		tl.State, tl.Problem = ToolFailed, prob
	}
	if prog != nil {
		tl.State, tl.Progress, tl.Problem = ToolDownloading, prog, nil
	}
	return tl
}

// ErrToolBusy means the tool is being downloaded already.
var ErrToolBusy = errors.New("it is being downloaded already")

// ErrUnknownTool means there is no such tool.
var ErrUnknownTool = errors.New("there is no such tool: syft, grype or db")

// Download fetches a tool in the background (the database needs Grype: it is
// fetched first when missing). It returns at once; progress is live.
func (t *Tools) Download(names ...string) error {
	t.mu.Lock()
	t.init()
	for _, n := range names {
		if _, ok := titles[n]; !ok {
			t.mu.Unlock()
			return ErrUnknownTool
		}
		if t.progress[n] != nil {
			t.mu.Unlock()
			return ErrToolBusy
		}
	}
	for _, n := range names {
		t.progress[n] = &Progress{Phase: "waiting"}
		delete(t.failed, n)
	}
	ctx := t.ctx
	t.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	for _, n := range names {
		t.emit(n, true)
	}
	go func() {
		for _, n := range names {
			t.fetch(ctx, n)
		}
	}()
	return nil
}

// DownloadAll fetches every tool that is missing, failed or has an update.
func (t *Tools) DownloadAll() error {
	var todo []string
	for _, tl := range t.List() {
		if tl.State == ToolMissing || tl.State == ToolFailed || tl.State == ToolUpdate {
			todo = append(todo, tl.Name)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	return t.Download(todo...)
}

func (t *Tools) fetch(ctx context.Context, name string) {
	var err error
	if name == ToolDB {
		if g := t.Get(ToolGrype); g.State != ToolInstalled && g.State != ToolDownloading {
			_, err = t.Helpers.Ensure(helpers.WithProgress(ctx, func(p helpers.Progress) { t.onHelper(ToolDB, p) }), HelperGrype)
		}
		if err == nil {
			err = t.Exec.UpdateDB(ctx, func(p Progress) { t.set(ToolDB, &p, true) })
		}
	} else {
		_, err = t.Helpers.Ensure(helpers.WithProgress(ctx, func(p helpers.Progress) { t.onHelper(name, p) }), name)
	}
	t.mu.Lock()
	delete(t.progress, name)
	if err != nil {
		t.failed[name] = toolProblem(name, err)
	} else if name == ToolDB {
		t.dbNewer = false
	}
	t.mu.Unlock()
	t.emit(name, true)
}

func (t *Tools) onHelper(name string, p helpers.Progress) {
	switch p.Phase {
	case helpers.PhaseDownload:
		t.set(name, &Progress{Phase: "download", Done: p.Done, Total: p.Total}, false)
	case helpers.PhaseCached, helpers.PhaseDone:
	default:
		t.set(name, &Progress{Phase: string(p.Phase)}, true)
	}
}

func (t *Tools) set(name string, p *Progress, force bool) {
	t.mu.Lock()
	if t.progress[name] != nil {
		t.progress[name] = p
	}
	t.mu.Unlock()
	t.emit(name, force)
}

func (t *Tools) emit(name string, force bool) {
	if t.Publish == nil {
		return
	}
	t.mu.Lock()
	t.init()
	now := time.Now()
	if !force && now.Sub(t.last[name]) < SetProgressEvery.Get(t.Config, config.Instance) {
		t.mu.Unlock()
		return
	}
	t.last[name] = now
	t.mu.Unlock()
	raw, _ := json.Marshal(t.Get(name))
	t.Publish(domain.Event{Topic: domain.TopicInstance, Kind: "scan.tool", SubjectID: name, Time: now, Payload: raw})
}

// Remove deletes a tool's files. Scans are unavailable until it is fetched again.
func (t *Tools) Remove(name string) error {
	if _, ok := titles[name]; !ok {
		return ErrUnknownTool
	}
	t.mu.Lock()
	t.init()
	busy := t.progress[name] != nil
	t.mu.Unlock()
	if busy {
		return ErrToolBusy
	}
	var err error
	if name == ToolDB {
		err = t.Exec.RemoveDB()
	} else {
		_, err = t.Helpers.Remove(name)
	}
	t.mu.Lock()
	delete(t.failed, name)
	t.mu.Unlock()
	t.emit(name, true)
	return err
}

// Check looks for a newer version: the database asks its listing; the
// programs compare what is installed with what this Kild pins.
func (t *Tools) Check(ctx context.Context, name string) (Tool, error) {
	if _, ok := titles[name]; !ok {
		return Tool{}, ErrUnknownTool
	}
	if name == ToolDB {
		newer, err := t.Exec.CheckDB(ctx)
		if err != nil {
			return t.Get(name), toolProblem(name, err)
		}
		t.mu.Lock()
		t.dbNewer = newer
		t.mu.Unlock()
	} else if _, err := t.Helpers.Verify(name); err != nil {
		return t.Get(name), toolProblem(name, err)
	}
	t.emit(name, true)
	return t.Get(name), nil
}

// toolProblem explains a failed download with what, why and the fix.
func toolProblem(name string, err error) *Problem {
	var he *helpers.Error
	var de *DiskError
	switch {
	case errors.As(err, &he):
		return &Problem{What: he.What, Why: he.Why, Fix: he.Fix}
	case errors.As(err, &de):
		return &Problem{What: "the database update was skipped: not enough disk space", Why: de.Error(),
			Fix: "free space on the data disk (kild helpers prune, docker system prune), or lower scan.db.space_needed if you know the update fits", Setting: SetDBSpace.Key}
	case errors.Is(err, ErrUnavailable):
		return &Problem{What: "Grype is needed first", Why: err.Error(), Fix: "kild scan tools download grype"}
	}
	var re *RunError
	if errors.As(err, &re) && name == ToolDB {
		return &Problem{What: "the vulnerability database could not be downloaded; the old one (if any) stays", Why: re.Error(),
			Fix: "check the connection to grype.anchore.io and retry: kild scan tools download db. Air-gapped: point scan.db.url at a mirror of https://grype.anchore.io/databases"}
	}
	return &Problem{What: "downloading " + name + " failed", Why: err.Error(), Fix: "retry: kild scan tools download " + name}
}
