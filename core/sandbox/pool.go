package sandbox

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// Warm starts (D359), on a backend that says it has them (capabilities.warm_pool:
// c/microvm). A cold start makes a template in the background: a machine that
// booted the same image at the same size, ran the image's warm-up command and was
// saved before its workload began. The next sandboxes start from that. It holds no
// environment variable, file or secret of anybody: those come after the resume.
// Each environment has its own templates, so nothing of one gets to another.
//
// sandbox.pool.running keeps some of them resumed already. Such a machine is
// attached to its network under the id its sandbox will have, and a create takes
// both. They end first when the machine they are on is short of memory.
//
// A template is a record (kind sandbox.template). The backend is told of every
// one there is (TendTemplates) and deletes the files of all others, such as one
// that was being made when the server stopped.

const (
	KindTemplate = "sandbox.template"

	LabelTemplate = "kild.sandbox.template" // on a machine nobody has yet: the template it is for
	labelNetwork  = "kild.sandbox.network"  // its network attachment, for a server that did not start it

	FromCold     = "cold"
	FromSnapshot = "snapshot"
	FromPool     = "pool"
	FromResume   = "resume"

	TemplateMaking = "making"
	TemplateReady  = "ready"
	TemplateFailed = "failed"
)

// FlagSnapshots is the switch of all of it.
var FlagSnapshots = flags.Define("snapshots", true, flags.Beta, "Warm sandboxes",
	"Sandboxes on microVMs start from a snapshot of a machine that booted before, and builds can run in a microVM. Off: every sandbox starts cold, and its templates are deleted.")

var onInstance = config.In(config.ScopeInstance)

var (
	SetPoolSnapshots = config.NewInt("sandbox.pool.snapshots", 3, config.Range(0, 100), onInstance,
		config.Desc("Snapshots ready", "How many copies of a template's disk wait for the next sandboxes. They take disk space and no memory; a start that finds none makes its own first, which takes a moment longer. 0: no templates, and every sandbox starts cold. Needs c/microvm."))
	SetPoolRunning = config.NewInt("sandbox.pool.running", 0, config.Range(0, 100), onInstance,
		config.Desc("Machines ready", "How many machines per template run already and wait for their sandbox, which then has nothing left to wait for. Each takes memory; see sandbox.pool.max_memory."))
	SetPoolMemory = config.NewInt("sandbox.pool.max_memory", 10, config.Range(0, 100), config.UnitOf("%"), onInstance,
		config.Desc("Memory for ready machines", "The most of a machine's memory that waiting sandboxes may take, counted at their full size."))
	setPoolKeepFree = config.NewInt("sandbox.pool.keep_free", 15, config.Range(0, 100), config.UnitOf("%"), onInstance, config.IsAdvanced(),
		config.Desc("Memory kept free", "Waiting machines end first when less of a machine's memory than this is free, and new ones only start above it."))
	setPoolEvery = config.NewDuration("sandbox.pool.interval", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), onInstance, config.IsAdvanced(),
		config.Desc("Pool check interval", "How often templates and waiting machines are looked after. A start that needs it asks at once."))
	setPoolRetry = config.NewDuration("sandbox.pool.retry_after", 5*time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), onInstance, config.IsAdvanced(),
		config.Desc("Retry a failed template after", "How long to wait after a template could not be made before it is tried again. The wait doubles with every failure, up to sandbox.pool.retry_max."))
	setPoolRetryMax = config.NewDuration("sandbox.pool.retry_max", 6*time.Hour, config.UnitOf("ms"), config.Range(1000, 30*24*3_600_000), onInstance, config.IsAdvanced(),
		config.Desc("Longest wait before a retry", "A template that fails again and again boots a machine each time. This is the longest Kild waits between two tries. Delete the template to have it tried again with the next cold start."))
	SetSnapshotMaxAge = config.NewDuration("sandbox.snapshot.max_age", 7*24*time.Hour, config.UnitOf("ms"), config.Range(3_600_000, 365*24*3_600_000), onInstance,
		config.Desc("Renew templates after", "A template older than this is made again, so that it has current packages; one nobody used in that time is deleted."))
	SetSnapshotMaxBytes = config.NewInt("sandbox.snapshot.max_bytes", 50<<30, config.Range(1<<30, 1<<50), config.UnitOf("bytes"), onInstance,
		config.Desc("Disk for templates", "The most disk space the templates of one machine may take. Past it the ones used longest ago are deleted, never one in use. Snapshots people take and paused sandboxes do not count."))
	SetSnapshotPrefetch = config.NewBool("sandbox.snapshot.prefetch", true, onInstance,
		config.Desc("Read ahead", "Remember which memory the first start from a template used, and read it ahead for the next ones."))
	setSnapshotHook = config.NewString("sandbox.snapshot.resume_hook", "", scopes, config.IsAdvanced(),
		config.Desc("Command after a resume", "Runs in a sandbox (/bin/sh -c) each time it goes on from saved memory, before anything can reach it. Use it to make new keys for programs that made theirs before the snapshot, such as an SSH server started by a warm-up. When it fails, the start fails."))
	setHookTimeout = config.NewDuration("sandbox.snapshot.resume_hook_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(100, 3_600_000), scopes, config.IsAdvanced(),
		config.Desc("Time for that command", "How long sandbox.snapshot.resume_hook may take."))
	setWarmupTimeout = config.NewDuration("sandbox.snapshot.warmup_timeout", 5*time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), scopes, config.IsAdvanced(),
		config.Desc("Time for a warm-up", "How long the warm-up command of an image preset may take while its template is made. After that the template is made without it."))
	setImageCheck = config.NewDuration("sandbox.snapshot.image_check", time.Hour, config.UnitOf("ms"), config.Range(0, 30*24*3_600_000), onInstance, config.IsAdvanced(),
		config.Desc("Look for new images every", "How often the registry is asked whether a template's image has a new version. The old template serves until the new one is ready. 0: never."))
)

// Template is what sandboxes of one image and size start from, in one environment.
type Template struct {
	ID            string     `json:"id" doc:"sbtpl_… id, the same as long as image, size, network, environment and backend are."`
	EnvironmentID string     `json:"environmentId"`
	ProjectID     string     `json:"projectId"`
	Image         string     `json:"image"`
	CPU           float64    `json:"cpu"`
	MemoryBytes   int64      `json:"memoryBytes"`
	Network       string     `json:"network"`
	Backend       string     `json:"backend"`
	Node          string     `json:"node,omitempty" doc:"The node it is on. Absent: the server's own machine."`
	NodeName      string     `json:"nodeName,omitempty"`
	State         string     `json:"state" enum:"making,ready,failed" doc:"ready: sandboxes start from it, also while a newer one is made."`
	Making        bool       `json:"making,omitempty" doc:"One is being made now."`
	Error         string     `json:"error,omitempty" doc:"Why the last try to make one failed, and what to do."`
	Stale         string     `json:"stale,omitempty" doc:"Why a new one is made although this one serves."`
	Warmup        string     `json:"warmup,omitempty" doc:"The command that ran before it was saved (warmup of the image's preset)."`
	WarmupError   string     `json:"warmupError,omitempty" doc:"The warm-up command failed, so this is a plain snapshot after the boot."`
	SizeBytes     int64      `json:"sizeBytes" doc:"On the machine's disk, with the copies that wait."`
	Copies        int        `json:"copies" doc:"Copies of its disk that wait for a sandbox (sandbox.pool.snapshots)."`
	Waiting       int        `json:"waiting" doc:"Machines that run and wait for a sandbox (sandbox.pool.running)."`
	InUse         int        `json:"inUse" doc:"Sandboxes that run on its memory now."`
	Served        int64      `json:"served" doc:"Starts that came from it or from a waiting machine."`
	Missed        int64      `json:"missed" doc:"Starts of the same kind that were cold."`
	LastMiss      string     `json:"lastMiss,omitempty" doc:"Why the last of those was cold."`
	MadeAt        *time.Time `json:"madeAt,omitempty"`
	UsedAt        time.Time  `json:"usedAt"`
}

type template struct {
	Template
	WorkspaceID string `json:"workspaceId,omitempty"`
	Checkpoint  string `json:"checkpoint,omitempty"` // the backend's id of the one that serves
	Digest      string `json:"digest,omitempty"`     // of the image it has
	WantDigest  string `json:"-"`                    // of the image the next one gets
	HostKey     string `json:"hostKey,omitempty"`
	BuildKey    string `json:"buildKey,omitempty"`

	TriedAt   time.Time `json:"triedAt,omitzero"`
	Fails     int       `json:"fails,omitempty"`    // tries in a row that made none
	CheckedAt time.Time `json:"checkedAt,omitzero"` // the registry was asked
}

func (t *template) env() Env {
	return Env{ID: t.EnvironmentID, ProjectID: t.ProjectID, WorkspaceID: t.WorkspaceID}
}

// vm is a sandbox that nobody has yet.
func (t *template) vm() *record {
	return &record{WorkspaceID: t.WorkspaceID, Sandbox: Sandbox{ID: domain.NewID("sandbox"), EnvironmentID: t.EnvironmentID, ProjectID: t.ProjectID,
		Image: t.Image, CPU: t.CPU, MemoryBytes: t.MemoryBytes, Network: t.Network, Backend: t.Backend}}
}

// heldVM is a machine that waits for its sandbox.
type heldVM struct {
	rec  *record
	from string // the checkpoint it started from
}

// pool is what the server knows without a query.
type pool struct {
	mu      sync.Mutex                            // also over reading, changing and writing a template's record
	held    map[string][]*heldVM                  // by template
	claimed map[string]bool                       // sandboxes that take over a waiting machine just now, and machines a template is made of
	seen    map[string]*containerv1.TemplateState // checkpoint → what its backend said last
	swept   map[string]bool                       // backends without machines an earlier server left waiting
	busy    map[string]bool                       // backends a pass is over now
	making  map[string]bool
	next    map[string]string // backends where templates are being made → the checkpoint that is not in a record yet
	wake    chan struct{}
}

func newPool() *pool {
	return &pool{held: map[string][]*heldVM{}, claimed: map[string]bool{}, seen: map[string]*containerv1.TemplateState{}, swept: map[string]bool{}, busy: map[string]bool{}, making: map[string]bool{}, next: map[string]string{}, wake: make(chan struct{}, 1)}
}

// poke asks for a pass now.
func (p *pool) poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func templateID(r *record) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%s\n%g\n%d\n%s", r.EnvironmentID, r.Backend, r.Image, r.CPU, r.MemoryBytes, r.Network))
	return "sbtpl_" + hex.EncodeToString(sum[:13])
}

func (m *Manager) poolOn() bool {
	return FlagSnapshots.On(m.cfg, config.Instance) && SetPoolSnapshots.Get(m.cfg, config.Instance) > 0
}

// templated: a sandbox like this one can start from a template. Volumes are the
// one thing a machine cannot be given later.
func (m *Manager) templated(ctx context.Context, rec *record) bool {
	if rec.FromSnapshot != "" || len(rec.Mounts) > 0 || !m.poolOn() {
		return false
	}
	caps, _ := m.capabilities(ctx, rec.Backend)
	return caps.GetWarmPool() != nil
}

// ---- the start path ----

// warm adds to a new sandbox's spec what it can start from.
func (m *Manager) warm(ctx context.Context, rec *record, spec *containerv1.WorkloadSpec) {
	caps, _ := m.capabilities(ctx, rec.Backend)
	if caps.GetWarmPool() == nil {
		return
	}
	spec.Snapshot = m.use(rec)
	spec.Snapshot.FilesOnly = rec.FromFiles
	if !m.templated(ctx, rec) {
		return
	}
	if t, err := m.template(ctx, templateID(rec)); err == nil && t.Checkpoint != "" {
		spec.RestoreFrom, spec.Snapshot.OrCold = t.Checkpoint, true
	}
}

// use is how a sandbox goes on from saved memory, now and after each pause.
func (m *Manager) use(rec *record) *containerv1.SnapshotUse {
	c := rec.env().chain()
	u := &containerv1.SnapshotUse{NoPrefetch: !SetSnapshotPrefetch.Get(m.cfg, config.Instance)}
	if hook := setSnapshotHook.Get(m.cfg, c); hook != "" {
		u.ResumeHook, u.ResumeHookTimeoutMs = []string{"/bin/sh", "-c", hook}, millis(setHookTimeout.Get(m.cfg, c))
	}
	return u
}

func millis(d time.Duration) uint32 { return uint32(min(d.Milliseconds(), math.MaxUint32)) } //nolint:gosec // bounded

// claim takes a machine that waits for a sandbox like rec, whose id the sandbox then has.
func (m *Manager) claim(ctx context.Context, rec *record) {
	if !m.templated(ctx, rec) {
		return
	}
	id := templateID(rec)
	m.pool.mu.Lock()
	defer m.pool.mu.Unlock()
	if hs := m.pool.held[id]; len(hs) > 0 {
		h := hs[0] // the one that waited longest
		m.pool.held[id], m.pool.claimed[h.rec.ID] = hs[1:], true
		rec.ID, rec.NetInstance, rec.Attachment = h.rec.ID, h.rec.NetInstance, h.rec.Attachment
	}
}

// settled: a start that claimed a machine is over. When the machine was not used after all, the next pass ends it.
func (p *pool) settled(rec *record) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.claimed[rec.ID] {
		delete(p.claimed, rec.ID)
		delete(p.swept, rec.Backend)
	}
}

// started notes where a sandbox started from, and lets a template be made after a cold start.
func (m *Manager) started(ctx context.Context, rec *record) {
	if rec.StartedFrom == "" || !m.templated(ctx, rec) {
		return
	}
	err := m.editTemplate(ctx, templateID(rec), func(t *template) {
		if t.ID == "" {
			t.Template = Template{ID: templateID(rec), EnvironmentID: rec.EnvironmentID, ProjectID: rec.ProjectID, Image: rec.Image, CPU: rec.CPU, MemoryBytes: rec.MemoryBytes, Network: rec.Network, Backend: rec.Backend}
			t.WorkspaceID = rec.WorkspaceID
		}
		t.UsedAt = m.o.Now().UTC()
		if rec.StartedFrom == FromCold {
			t.Missed++
			t.LastMiss = cmp.Or(rec.StartNote, "there was no template yet")
		} else {
			t.Served++
		}
	})
	if err != nil {
		m.log.Warn("sandbox: noting a start on its template", "sandbox", rec.ID, "err", err)
	}
	m.pool.poke()
}

// startedFrom is what the backend says a sandbox came from, "" when it says nothing about it.
func startedFrom(w *containerv1.Workload) (from, note string) {
	switch w.GetStart().GetSource() {
	case containerv1.StartSource_START_SOURCE_COLD:
		return FromCold, nodes.Clean(w.GetStart().GetNote(), maxSaid)
	case containerv1.StartSource_START_SOURCE_SNAPSHOT:
		return FromSnapshot, ""
	case containerv1.StartSource_START_SOURCE_HELD:
		return FromPool, ""
	}
	return "", ""
}

// ---- records ----

func (m *Manager) template(ctx context.Context, id string) (*template, error) {
	r, err := m.st.GetRecord(ctx, KindTemplate, id)
	if err != nil {
		return nil, err
	}
	var t template
	return &t, json.Unmarshal(r.Data, &t)
}

// editTemplate changes a template's record; f gets an empty one when there is none.
func (m *Manager) editTemplate(ctx context.Context, id string, f func(*template)) error {
	m.pool.mu.Lock()
	defer m.pool.mu.Unlock()
	t, err := m.template(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		t, err = &template{}, nil
	}
	if err != nil {
		return err
	}
	if f(t); t.ID == "" { // it was deleted meanwhile
		return nil
	}
	err = m.st.PutRecord(ctx, &store.Record{Kind: KindTemplate, ID: t.ID, Scope: "environment", ScopeID: t.EnvironmentID, Data: mustJSON(t)})
	m.poolChanged()
	return err
}

func (m *Manager) poolChanged() {
	if m.o.PoolChanged != nil {
		m.o.PoolChanged()
	}
}

// ---- looking after it ----

func (m *Manager) poolLoop() {
	defer m.wg.Done()
	for {
		m.tendPool(m.ctx)
		select {
		case <-m.ctx.Done():
			return
		case <-m.pool.wake:
		case <-time.After(setPoolEvery.Get(m.cfg, config.Instance)):
		}
	}
}

// TendPool is one pass over every backend, and another one when that made a
// template, for tests: Start's loop does it by itself.
func (m *Manager) TendPool(ctx context.Context) {
	if m.tendPool(ctx)() {
		m.tendPool(ctx)()
	}
}

// tendPool starts a pass over every backend with templates, side by side. What
// has to be made is made after it, which can take minutes: other passes look
// after the machine meanwhile. done waits for all of it, and says whether there
// is a new template.
func (m *Manager) tendPool(ctx context.Context) (done func() bool) {
	var wg sync.WaitGroup
	var made atomic.Bool
	done = func() bool { wg.Wait(); return made.Load() }
	list, err := all[template](ctx, m.st, KindTemplate, nil)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("sandbox: listing templates", "err", err)
		}
		return done
	}
	by := map[string][]*template{}
	for _, t := range list {
		by[t.Backend] = append(by[t.Backend], t)
	}
	for _, b := range m.warmBackends(ctx) {
		by[b] = append(by[b], nil...)
	}
	for backend, ts := range by {
		m.pool.mu.Lock()
		busy := m.pool.busy[backend]
		m.pool.busy[backend] = true
		m.pool.mu.Unlock()
		if busy {
			continue
		}
		m.wg.Add(1)
		wg.Go(func() {
			defer m.wg.Done()
			due, err := m.tend(ctx, backend, ts)
			m.pool.mu.Lock()
			delete(m.pool.busy, backend)
			m.pool.mu.Unlock()
			if err != nil && ctx.Err() == nil {
				m.log.Warn("sandbox: looking after the warm pool", "backend", backend, "err", err)
			}
			if m.makeAll(ctx, backend, due) {
				made.Store(true)
				m.pool.poke()
			}
		})
	}
	return done
}

// warmBackends are those that may have templates without a record: a deleted environment takes its records along.
func (m *Manager) warmBackends(ctx context.Context) []string {
	var out []string
	m.mu.Lock()
	for id, c := range m.caps {
		if c.GetWarmPool() != nil {
			out = append(out, id)
		}
	}
	m.mu.Unlock()
	list, err := m.comps.Instances(ctx, "c")
	if err != nil {
		return out
	}
	for _, ci := range list {
		if ci.Enabled && ci.Component == "c/microvm" && !slices.Contains(out, ci.ID) {
			out = append(out, ci.ID)
		}
	}
	return out
}

// tend looks after a backend's templates and machines, and says which templates have to be made.
func (m *Manager) tend(ctx context.Context, backend string, ts []*template) (due []*template, err error) {
	if m.NodeGone(nodeOf(backend)) {
		for _, t := range ts {
			if err := m.st.DeleteRecord(ctx, KindTemplate, t.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			m.pool.forget(t)
		}
		return nil, nil
	}
	c, err := m.comps.Container(backend)
	if errors.Is(err, component.ErrNotFound) { // the instance was deleted, with all it had
		for _, t := range ts {
			m.pool.forget(t)
			if err := m.st.DeleteRecord(ctx, KindTemplate, t.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		}
		return nil, nil
	}
	if err != nil || m.away(backend) {
		return nil, nil // not running just now: looked at again later
	}
	m.mu.Lock()
	delete(m.caps, backend) // it may have been updated, or have got ready since it was asked
	m.mu.Unlock()
	caps, ok := m.capabilities(ctx, backend)
	if !ok || caps.GetWarmPool() == nil {
		return nil, nil
	}
	if err := m.sweepHeld(ctx, c, backend); err != nil {
		return nil, err
	}
	var keep []*template
	for _, t := range ts {
		why, err := m.unwanted(ctx, t)
		if err != nil {
			return nil, err
		}
		if why == "" {
			keep = append(keep, t)
			continue
		}
		m.log.Info("sandbox: deleting a template", "template", t.ID, "image", t.Image, "why", why)
		if err := m.dropTemplate(ctx, c, t); err != nil {
			return nil, err
		}
	}
	for _, id := range m.pool.orphans(backend, keep) {
		for m.endOne(ctx, c, id) { //nolint:revive // its record went with its environment
		}
	}
	if keep, err = m.ask(ctx, c, backend, caps.GetWarmPool(), keep); err != nil {
		return nil, err
	}
	m.hold(ctx, c, backend, keep)
	if m.usable(backend) != nil { // a node being emptied gets nothing new
		return nil, nil
	}
	for _, t := range keep {
		if m.due(ctx, t, caps.GetWarmPool()) {
			due = append(due, t)
		}
	}
	return due, nil
}

// makeAll makes templates on a backend, one after the other, unless that goes on there already.
func (m *Manager) makeAll(ctx context.Context, backend string, due []*template) (made bool) {
	c, err := m.comps.Container(backend)
	if err != nil || len(due) == 0 {
		return false
	}
	m.pool.mu.Lock()
	_, busy := m.pool.next[backend]
	if !busy {
		m.pool.next[backend] = ""
	}
	m.pool.mu.Unlock()
	if busy {
		return false
	}
	defer func() { m.pool.mu.Lock(); delete(m.pool.next, backend); m.pool.mu.Unlock() }()
	for _, t := range due {
		if ctx.Err() == nil {
			made = m.make(ctx, c, t) || made
		}
	}
	return made
}

// unwanted is why a template goes away, "" when it stays.
func (m *Manager) unwanted(ctx context.Context, t *template) (string, error) {
	switch {
	case !m.poolOn():
		return "the pool is off", nil
	case !SetEnabled.Get(m.cfg, t.env().chain()):
		return "sandboxes are off there", nil
	case m.o.Now().Sub(t.UsedAt) > SetSnapshotMaxAge.Get(m.cfg, config.Instance):
		return "nobody used it for sandbox.snapshot.max_age", nil
	}
	if _, err := m.st.GetEnvironment(ctx, t.EnvironmentID); errors.Is(err, store.ErrNotFound) {
		return "its environment was deleted", nil
	} else if err != nil {
		return "", err
	}
	return "", nil
}

// dropTemplate deletes a template: the machines that wait on it, its files and its record.
func (m *Manager) dropTemplate(ctx context.Context, c containerv1connect.ContainerServiceClient, t *template) error {
	m.pool.mu.Lock()
	held := m.pool.held[t.ID]
	delete(m.pool.held, t.ID)
	m.pool.mu.Unlock()
	for _, h := range held {
		m.end(ctx, c, h.rec)
	}
	if t.Checkpoint != "" {
		if _, err := c.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: t.Checkpoint})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
			return backendErr("delete a template", t.Backend, err)
		}
	}
	m.pool.forget(t)
	defer m.poolChanged()
	if err := m.st.DeleteRecord(ctx, KindTemplate, t.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// orphans are the templates on a backend that machines still wait on although their record is gone.
func (p *pool) orphans(backend string, keep []*template) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for id, hs := range p.held {
		if len(hs) > 0 && hs[0].rec.Backend == backend && !slices.ContainsFunc(keep, func(t *template) bool { return t.ID == id }) {
			out = append(out, id)
		}
	}
	return out
}

func (p *pool) forget(t *template) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.held, t.ID)
	delete(p.seen, t.Checkpoint)
}

// ask names every template to the backend, which makes copies of their disks and
// deletes the templates that are not named, and then evicts what is too much.
func (m *Manager) ask(ctx context.Context, c containerv1connect.ContainerServiceClient, backend string, now *containerv1.WarmPool, ts []*template) ([]*template, error) {
	req := &containerv1.TendTemplatesRequest{}
	copies := uint32(SetPoolSnapshots.Get(m.cfg, config.Instance)) //nolint:gosec // bounded
	ts, next, err := m.current(ctx, backend, ts)
	if err != nil {
		return nil, err
	}
	if next != "" {
		req.Templates = append(req.Templates, &containerv1.TemplateWish{CheckpointId: next})
	}
	for _, t := range ts {
		if t.Checkpoint != "" {
			w := &containerv1.TemplateWish{CheckpointId: t.Checkpoint}
			if t.HostKey == now.GetHostKey() {
				w.Copies = copies
			}
			req.Templates = append(req.Templates, w)
		}
	}
	res, err := c.TendTemplates(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, fmt.Errorf("ask %s for its templates: %w", backend, err)
	}
	seen := map[string]*containerv1.TemplateState{}
	for _, s := range res.Msg.Templates {
		seen[s.CheckpointId] = s
	}
	var total uint64
	changed := false
	m.pool.mu.Lock()
	for _, t := range ts {
		s, old := seen[t.Checkpoint], m.pool.seen[t.Checkpoint]
		if s != nil { // machines that wait on it are not sandboxes
			s.InUse = uint32(max(0, int(s.InUse)-len(m.pool.held[t.ID]))) //nolint:gosec // small
		}
		changed = changed || (s == nil) != (old == nil) || s.GetCopies() != old.GetCopies() || s.GetInUse() != old.GetInUse()
		if delete(m.pool.seen, t.Checkpoint); s != nil {
			m.pool.seen[t.Checkpoint] = s
			total += s.SizeBytes
		}
	}
	m.pool.mu.Unlock()
	if changed {
		m.poolChanged()
	}
	// The ones used longest ago go first. What a sandbox runs on is never deleted.
	most := uint64(SetSnapshotMaxBytes.Get(m.cfg, config.Instance)) //nolint:gosec // bounded
	slices.SortStableFunc(ts, func(a, b *template) int { return a.UsedAt.Compare(b.UsedAt) })
	left := ts[:0:0]
	for _, t := range ts {
		s := seen[t.Checkpoint]
		if total > most && s != nil && s.InUse == 0 {
			m.log.Info("sandbox: deleting a template", "template", t.ID, "image", t.Image, "why", "templates take more than sandbox.snapshot.max_bytes", "bytes", total)
			if err := m.dropTemplate(ctx, c, t); err != nil {
				return nil, err
			}
			total -= s.SizeBytes
			continue
		}
		left = append(left, t)
	}
	slices.Reverse(left) // the one used last is looked after first
	return left, nil
}

// current reads templates again, together with the checkpoint that one of them is
// about to get: what neither names is deleted by the backend.
func (m *Manager) current(ctx context.Context, backend string, ts []*template) (now []*template, next string, err error) {
	m.pool.mu.Lock()
	defer m.pool.mu.Unlock()
	if len(ts) == 0 {
		return ts, m.pool.next[backend], nil
	}
	list, err := all[template](ctx, m.st, KindTemplate, nil)
	if err != nil {
		return nil, "", err
	}
	for _, t := range ts {
		if i := slices.IndexFunc(list, func(x *template) bool { return x.ID == t.ID }); i >= 0 {
			now = append(now, list[i])
		}
	}
	return now, m.pool.next[backend], nil
}

// retryAfter is how long to wait after so many tries in a row that failed.
func (m *Manager) retryAfter(fails int) time.Duration {
	most := setPoolRetryMax.Get(m.cfg, config.Instance)
	wait := setPoolRetry.Get(m.cfg, config.Instance)
	for ; fails > 1 && wait < most; fails-- {
		wait *= 2
	}
	return min(wait, most)
}

// due: this template has to be made, or made again. It notes why.
func (m *Manager) due(ctx context.Context, t *template, now *containerv1.WarmPool) bool {
	at := m.o.Now()
	m.pool.mu.Lock()
	s := m.pool.seen[t.Checkpoint]
	m.pool.mu.Unlock()
	why, digest := "", ""
	switch {
	case t.Checkpoint == "":
		why = "first"
	case s == nil:
		why = "its files are gone"
	case t.HostKey != now.GetHostKey():
		why = "this machine's processor, kernel or Firecracker changed"
	case s.Error != "":
		why = nodes.Clean(s.Error, maxSaid)
	case t.BuildKey != now.GetBuildKey():
		why = "Kild's guest was updated"
	case t.Warmup != m.warmup(t):
		why = "its warm-up command changed"
	case t.MadeAt != nil && at.Sub(*t.MadeAt) > SetSnapshotMaxAge.Get(m.cfg, config.Instance):
		why = "it is older than sandbox.snapshot.max_age"
	default:
		if digest = m.newDigest(ctx, t); digest != "" {
			why = "its image has a new version"
		}
	}
	if why == "" || !t.TriedAt.IsZero() && t.Error != "" && at.Sub(t.TriedAt) < m.retryAfter(t.Fails) {
		return false
	}
	if t.Checkpoint != "" {
		t.Stale = why
	}
	t.WantDigest = digest
	return true
}

// newDigest asks the registry, now and then, for the image's digest. "": the template has it, or nobody knows.
func (m *Manager) newDigest(ctx context.Context, t *template) string {
	every := setImageCheck.Get(m.cfg, config.Instance)
	now := m.o.Now()
	if m.o.Digest == nil || every == 0 || t.Digest == "" || strings.Contains(t.Image, "@") || now.Sub(cmpTime(t.CheckedAt, t.MadeAt)) < every {
		return ""
	}
	digest, err := m.o.Digest(registry.InProject(ctx, t.ProjectID), t.Image)
	if err != nil {
		m.log.Debug("sandbox: asking for a template's image", "image", t.Image, "err", err)
	}
	if err := m.editTemplate(ctx, t.ID, func(t *template) { t.CheckedAt = now.UTC() }); err != nil {
		m.log.Warn("sandbox: saving a template", "template", t.ID, "err", err)
	}
	if digest == t.Digest {
		return ""
	}
	return digest
}

func cmpTime(a time.Time, b *time.Time) time.Time {
	if b != nil && b.After(a) {
		return *b
	}
	return a
}

// warmup is the warm-up command of the preset with a template's image.
func (m *Manager) warmup(t *template) string {
	c := t.env().chain()
	for _, p := range slices.Concat(m.presets(setPresets.Key, c), m.presets(setMorePresets.Key, c)) {
		if p.Image == t.Image && p.Warmup != "" {
			return p.Warmup
		}
	}
	return ""
}

// make boots a machine, warms it up, saves it and lets sandboxes start from that.
// The old template serves until then. It reports whether there is a new one.
func (m *Manager) make(ctx context.Context, c containerv1connect.ContainerServiceClient, t *template) bool {
	stale, want, next := t.Stale, t.WantDigest, t.ID+"-"+strings.ToLower(rand.Text()[:10])
	m.pool.mu.Lock()
	m.pool.making[t.ID], m.pool.next[t.Backend] = true, next
	m.pool.mu.Unlock()
	defer func() {
		m.pool.mu.Lock()
		delete(m.pool.making, t.ID)
		m.pool.mu.Unlock()
		m.poolChanged()
	}()
	before, known := "", false
	if err := m.editTemplate(ctx, t.ID, func(t *template) { known, t.Stale, t.TriedAt = t.ID != "", stale, m.o.Now().UTC() }); err != nil || !known {
		if err != nil {
			m.log.Warn("sandbox: saving a template", "template", t.ID, "err", err)
		}
		return false
	}
	began, warmup, warmupErr := m.o.Now(), m.warmup(t), ""
	info, err := m.saveTemplate(ctx, c, t, next, warmup, want)
	if err != nil && warmup != "" && ctx.Err() == nil {
		if plain, perr := m.saveTemplate(ctx, c, t, next, "", want); perr == nil {
			info, err, warmupErr = plain, nil, said(err)
		}
	}
	if most := SetSnapshotMaxBytes.Get(m.cfg, config.Instance); err == nil && info.GetSizeBytes() > uint64(most) { //nolint:gosec // bounded
		err = fmt.Errorf("it takes %s, more than all templates of a machine may (sandbox.snapshot.max_bytes: %s). Raise that setting, or use a sandbox with less memory", humanize.IBytes(info.GetSizeBytes()), humanize.IBytes(uint64(most))) //nolint:gosec // bounded
	}
	if err != nil {
		if ctx.Err() != nil {
			return false // the next server makes it
		}
		_, _ = c.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: next}))
		m.log.Warn("sandbox: making a template", "template", t.ID, "image", t.Image, "err", err)
		if err := m.editTemplate(ctx, t.ID, func(t *template) { t.Error, t.Fails = said(err), t.Fails+1 }); err != nil {
			m.log.Warn("sandbox: saving a template", "template", t.ID, "err", err)
		}
		return false
	}
	err = m.editTemplate(ctx, t.ID, func(t *template) {
		at := m.o.Now().UTC()
		known, before = t.ID != "", t.Checkpoint
		t.Checkpoint, t.Error, t.Fails, t.Stale, t.MadeAt = next, "", 0, "", &at
		t.Warmup, t.WarmupError, t.Digest, t.HostKey, t.BuildKey, t.SizeBytes = warmup, warmupErr, cmp.Or(want, info.GetImageDigest()), info.GetHostKey(), info.GetBuildKey(), int64(info.GetSizeBytes()) //nolint:gosec // sizes
	})
	if err != nil || !known { // it was deleted while it was made
		_, _ = c.DeleteCheckpoint(context.WithoutCancel(ctx), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: next}))
		return false
	}
	m.log.Info("sandbox: made a template", "template", t.ID, "image", t.Image, "bytes", info.GetSizeBytes(), "ms", m.o.Now().Sub(began).Milliseconds(), "warmupError", warmupErr)
	// Sandboxes that run on the old one keep its memory: deleting a file does not take it from who has it open.
	if before != "" {
		_, _ = c.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: before}))
	}
	m.pool.mu.Lock()
	delete(m.pool.seen, before)
	m.pool.mu.Unlock()
	for m.endOld(ctx, c, &template{Template: t.Template, Checkpoint: next}) { //nolint:revive // they are the old one, too
	}
	return true
}

// said is an error in a sentence for the page.
func said(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Title + ". " + p.Detail
	}
	return cmsg(err)
}

// saveTemplate boots one machine for a template and saves it as checkpoint id.
func (m *Manager) saveTemplate(ctx context.Context, c containerv1connect.ContainerServiceClient, t *template, id, warmup, digest string) (*containerv1.CheckpointInfo, error) {
	rec := t.vm()
	m.pool.mu.Lock()
	m.pool.claimed[rec.ID] = true // before it runs: sweepHeld ends what nobody claims
	m.pool.mu.Unlock()
	defer func() { m.pool.mu.Lock(); delete(m.pool.claimed, rec.ID); m.pool.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, setCreateTimeout.Get(m.cfg, t.env().chain())+setWarmupTimeout.Get(m.cfg, t.env().chain())+setSaveTimeout.Get(m.cfg, t.env().chain()))
	defer cancel()
	defer m.end(context.WithoutCancel(ctx), c, rec)
	use := &containerv1.SnapshotUse{Hold: true}
	if warmup != "" {
		use.Warmup, use.WarmupTimeoutMs = []string{"/bin/sh", "-c", warmup}, millis(setWarmupTimeout.Get(m.cfg, t.env().chain()))
	}
	if err := m.wait(ctx, c, t, rec, &containerv1.WorkloadSpec{Image: &containerv1.Image{Digest: digest}, Snapshot: use}); err != nil {
		return nil, err
	}
	res, err := c.Checkpoint(ctx, connect.NewRequest(&containerv1.CheckpointRequest{Handle: rec.Handle, CheckpointId: id}))
	if err != nil {
		return nil, backendErr("save a template", t.Backend, err)
	}
	return res.Msg.GetCheckpoint(), nil
}

// wait starts a machine for a template that waits. spec has what is not the same for all of them.
// Nothing of a person's is in it: no variables, no files, no secrets.
func (m *Manager) wait(ctx context.Context, c containerv1connect.ContainerServiceClient, t *template, rec *record, spec *containerv1.WorkloadSpec) error {
	image, err := m.imageFor(rec)
	if err != nil {
		return err
	}
	join, err := m.attach(ctx, rec)
	if err != nil {
		return err
	}
	base := m.spec(rec, image, join)
	base.Labels = map[string]string{LabelTemplate: t.ID, LabelEnv: t.EnvironmentID, labelNetwork: rec.NetInstance + "|" + rec.Attachment}
	base.Image.Digest, base.RestoreFrom, base.Snapshot = spec.GetImage().GetDigest(), spec.RestoreFrom, spec.Snapshot
	res, err := c.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: base}))
	if err != nil {
		return backendErr("start a machine for a template", t.Backend, err)
	}
	rec.Handle = res.Msg.GetWorkload().GetHandle()
	_, err = m.waitRunning(ctx, c, rec, map[string]string{LabelTemplate: t.ID}, res.Msg.GetWorkload())
	return err
}

// end takes a machine nobody has away.
func (m *Manager) end(ctx context.Context, c containerv1connect.ContainerServiceClient, rec *record) {
	again := func() { m.pool.mu.Lock(); delete(m.pool.swept, rec.Backend); m.pool.mu.Unlock() }
	if rec.Handle == "" {
		again() // no answer to its start is not a no: it may well run
	} else if _, err := c.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: rec.Handle})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		m.log.Warn("sandbox: ending a machine of the warm pool", "backend", rec.Backend, "handle", rec.Handle, "err", err)
		again()
		return
	}
	m.detach(ctx, rec)
}

// sweepHeld ends machines that wait for nobody: an earlier server started them, or one could not be ended.
func (m *Manager) sweepHeld(ctx context.Context, c containerv1connect.ContainerServiceClient, backend string) error {
	m.pool.mu.Lock()
	swept := m.pool.swept[backend]
	claimed := maps.Clone(m.pool.claimed)
	known := map[string]bool{}
	for _, hs := range m.pool.held {
		for _, h := range hs {
			known[h.rec.Handle] = true
		}
	}
	m.pool.mu.Unlock()
	if swept && len(known) == 0 {
		return nil
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil {
		return fmt.Errorf("list the machines that wait: %w", err)
	}
	m.pool.mu.Lock()
	maps.Copy(claimed, m.pool.claimed) // both: one that was started since, and one whose sandbox has taken it over since
	m.pool.mu.Unlock()
	runs := map[string]bool{}
	for _, w := range res.Msg.Workloads {
		labels := w.GetSpec().GetLabels()
		if labels[LabelTemplate] == "" || claimed[w.WorkloadId] {
			continue
		}
		if known[w.Handle] {
			runs[w.Handle] = w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
			continue
		}
		net, attachment, _ := strings.Cut(labels[labelNetwork], "|")
		m.end(ctx, c, &record{Handle: w.Handle, NetInstance: net, Attachment: attachment, Sandbox: Sandbox{ID: w.WorkloadId, Backend: backend}})
	}
	var dead []*heldVM
	m.pool.mu.Lock()
	m.pool.swept[backend] = true
	for id, hs := range m.pool.held {
		m.pool.held[id] = slices.DeleteFunc(hs, func(h *heldVM) bool {
			gone := h.rec.Backend == backend && known[h.rec.Handle] && !runs[h.rec.Handle]
			if gone {
				dead = append(dead, h)
			}
			return gone
		})
	}
	m.pool.mu.Unlock()
	for _, h := range dead {
		m.end(ctx, c, h.rec)
	}
	return nil
}

// hold ends and starts waiting machines until there are as many as wanted, fewer when memory is short.
func (m *Manager) hold(ctx context.Context, c containerv1connect.ContainerServiceClient, backend string, ts []*template) {
	want := SetPoolRunning.Get(m.cfg, config.Instance)
	if m.usable(backend) != nil { // its node takes nothing new
		want = 0
	}
	most, room := m.poolRoom(backend)
	for _, t := range ts { // the one used last first
		for m.endOld(ctx, c, t) { //nolint:revive // of a template that was replaced while they started
		}
		m.pool.mu.Lock()
		have := len(m.pool.held[t.ID])
		s := m.pool.seen[t.Checkpoint]
		m.pool.mu.Unlock()
		n := want
		if t.Checkpoint == "" || s == nil || s.Error != "" || t.MemoryBytes <= 0 {
			n = 0
		}
		n = min(n, int(max(0, most/max(1, t.MemoryBytes))))
		for ; have > n; have-- {
			m.endOne(ctx, c, t.ID)
		}
		most -= int64(have) * t.MemoryBytes
		for ; have < n && room >= t.MemoryBytes && ctx.Err() == nil; have++ {
			rec := t.vm()
			hctx, cancel := context.WithTimeout(ctx, setCreateTimeout.Get(m.cfg, t.env().chain()))
			use := m.use(rec)
			use.Hold = true
			err := m.wait(hctx, c, t, rec, &containerv1.WorkloadSpec{RestoreFrom: t.Checkpoint, Snapshot: use})
			cancel()
			if err != nil {
				m.log.Warn("sandbox: starting a machine that waits", "template", t.ID, "err", err)
				m.end(context.WithoutCancel(ctx), c, rec)
				break
			}
			most, room = most-t.MemoryBytes, room-t.MemoryBytes
			m.pool.mu.Lock()
			m.pool.held[t.ID] = append(m.pool.held[t.ID], &heldVM{rec: rec, from: t.Checkpoint})
			m.pool.mu.Unlock()
			m.poolChanged()
		}
	}
	for i := len(ts) - 1; i >= 0 && room < 0; i-- { // memory is short: the one used longest ago ends first
		for room < 0 && m.endOne(ctx, c, ts[i].ID) {
			room += ts[i].MemoryBytes
		}
	}
}

func (m *Manager) endOne(ctx context.Context, c containerv1connect.ContainerServiceClient, id string) bool {
	return m.endIf(ctx, c, id, func(*heldVM) bool { return true })
}

func (m *Manager) endOld(ctx context.Context, c containerv1connect.ContainerServiceClient, t *template) bool {
	return m.endIf(ctx, c, t.ID, func(h *heldVM) bool { return h.from != t.Checkpoint })
}

// endIf ends the machine that waited shortest of those that are meant.
func (m *Manager) endIf(ctx context.Context, c containerv1connect.ContainerServiceClient, id string, meant func(*heldVM) bool) bool {
	m.pool.mu.Lock()
	hs := m.pool.held[id]
	i := len(hs) - 1
	for i >= 0 && !meant(hs[i]) {
		i--
	}
	if i < 0 {
		m.pool.mu.Unlock()
		return false
	}
	h := hs[i]
	m.pool.held[id] = slices.Concat(hs[:i], hs[i+1:])
	m.pool.mu.Unlock()
	m.end(ctx, c, h.rec)
	m.poolChanged()
	return true
}

// poolRoom is how much memory waiting machines may take on a backend's machine at
// most, and how much more there is now; negative: that much has to be given back.
// Without numbers there is no room.
func (m *Manager) poolRoom(backend string) (most, room int64) {
	if m.o.Memory == nil {
		return 0, 0
	}
	free, total, ok := m.o.Memory(nodeOf(backend))
	if !ok {
		return 0, 0
	}
	share := func(percent int) int64 { return int64(float64(total) * float64(percent) / 100) }
	return share(SetPoolMemory.Get(m.cfg, config.Instance)), int64(free) - share(setPoolKeepFree.Get(m.cfg, config.Instance)) //nolint:gosec // memory
}

// makeRoom ends waiting machines before a sandbox starts that would leave too little memory with them.
func (m *Manager) makeRoom(ctx context.Context, rec *record) {
	type one struct {
		id, backend string
		mem         int64
	}
	var on []one
	m.pool.mu.Lock()
	claimed := m.pool.claimed[rec.ID] // its memory is taken already
	for id, hs := range m.pool.held {
		for _, h := range hs {
			if nodeOf(h.rec.Backend) == nodeOf(rec.Backend) {
				on = append(on, one{id, h.rec.Backend, h.rec.MemoryBytes})
			}
		}
	}
	m.pool.mu.Unlock()
	if len(on) == 0 || claimed {
		return
	}
	_, room := m.poolRoom(rec.Backend)
	for room -= rec.MemoryBytes; room < 0 && len(on) > 0; on = on[1:] {
		c, err := m.comps.Container(on[0].backend) // often not rec's: gVisor beside microVMs, say
		if err == nil && m.endOne(ctx, c, on[0].id) {
			room += on[0].mem
		}
	}
}

// ---- for people ----

// Pool is what waits for the next sandboxes.
type Pool struct {
	Enabled bool   `json:"enabled" doc:"Sandboxes start from templates here."`
	Reason  string `json:"reason,omitempty" doc:"Why there are no warm starts, and how to get them."`
	// The settings behind it, so that one request draws the card.
	Snapshots        int         `json:"snapshots" doc:"sandbox.pool.snapshots"`
	Running          int         `json:"running" doc:"sandbox.pool.running"`
	MaxMemoryPercent int         `json:"maxMemoryPercent" doc:"sandbox.pool.max_memory"`
	MaxBytes         int64       `json:"maxBytes" doc:"sandbox.snapshot.max_bytes"`
	Served           int64       `json:"served" doc:"Starts from a template or a waiting machine, of the templates there are."`
	Missed           int64       `json:"missed" doc:"Cold starts of the same kinds."`
	Nodes            []PoolNode  `json:"nodes" nullable:"false" doc:"Each machine with a backend that has warm starts."`
	Templates        []*Template `json:"templates" nullable:"false" doc:"Used last first."`
}

// PoolNode is the pool of one machine.
type PoolNode struct {
	Backend     string `json:"backend"`
	Node        string `json:"node,omitempty" doc:"Absent: the server's own machine."`
	Name        string `json:"name"`
	Waiting     int    `json:"waiting" doc:"Machines that run and wait."`
	MemoryBytes int64  `json:"memoryBytes" doc:"What those take at most."`
	MemoryLimit int64  `json:"memoryLimit" doc:"What they may take (sandbox.pool.max_memory of this machine). 0: not known."`
	MemoryFree  int64  `json:"memoryFree" doc:"Free on the machine now, less what sandbox.pool.keep_free keeps. Below 0 waiting machines end."`
	SizeBytes   int64  `json:"sizeBytes" doc:"The templates on its disk."`
	Short       bool   `json:"short,omitempty" doc:"Fewer machines wait than sandbox.pool.running asks for, because of memory."`
}

// Pool shows the pool.
func (m *Manager) Pool(ctx context.Context) (*Pool, error) {
	list, err := all[template](ctx, m.st, KindTemplate, nil)
	if err != nil {
		return nil, err
	}
	i := config.Instance
	p := &Pool{Enabled: true, Snapshots: SetPoolSnapshots.Get(m.cfg, i), Running: SetPoolRunning.Get(m.cfg, i), MaxMemoryPercent: SetPoolMemory.Get(m.cfg, i),
		MaxBytes: int64(SetSnapshotMaxBytes.Get(m.cfg, i)), Nodes: []PoolNode{}, Templates: []*Template{}}
	backends := m.warmBackends(ctx)
	switch {
	case !FlagSnapshots.On(m.cfg, i):
		p.Enabled, p.Reason = false, "Warm sandboxes are switched off (flags.snapshots). Turn them on under Feature flags."
	case p.Snapshots == 0:
		p.Enabled, p.Reason = false, "sandbox.pool.snapshots is 0, so every sandbox starts cold. Set it to 1 or more."
	case len(backends) == 0 && len(list) == 0:
		p.Enabled, p.Reason = false, "Warm starts need a machine with KVM and the MicroVMs component. Add c/microvm in Settings, Components, then choose it as the sandbox backend (sandbox.backend)."
	}
	at := map[string]*PoolNode{}
	node := func(backend string) *PoolNode {
		if at[backend] == nil {
			n := &PoolNode{Backend: backend, Node: nodeOf(backend), Name: "Server"}
			if n.Node != "" && m.o.Nodes != nil {
				n.Name = m.o.Nodes.Name(n.Node)
			}
			most, room := m.poolRoom(backend)
			n.MemoryLimit, n.MemoryFree = most, room
			at[backend] = n
		}
		return at[backend]
	}
	for _, b := range backends {
		node(b)
	}
	m.pool.mu.Lock()
	defer m.pool.mu.Unlock()
	for _, t := range list {
		n := node(t.Backend)
		m.showTemplate(t, n.Name)
		n.Waiting += t.Waiting
		n.MemoryBytes += int64(t.Waiting) * t.MemoryBytes
		n.SizeBytes += t.SizeBytes
		n.Short = n.Short || t.State == TemplateReady && t.Waiting < p.Running && (n.MemoryFree < t.MemoryBytes || n.MemoryBytes+t.MemoryBytes > n.MemoryLimit)
		p.Served, p.Missed = p.Served+t.Served, p.Missed+t.Missed
		p.Templates = append(p.Templates, &t.Template)
	}
	for _, n := range at {
		p.Nodes = append(p.Nodes, *n)
	}
	slices.SortFunc(p.Nodes, func(a, b PoolNode) int { return cmp.Or(cmp.Compare(a.Node, b.Node), cmp.Compare(a.Backend, b.Backend)) })
	slices.SortFunc(p.Templates, func(a, b *Template) int { return cmp.Or(b.UsedAt.Compare(a.UsedAt), cmp.Compare(a.ID, b.ID)) })
	return p, nil
}

// showTemplate fills in what is not in the record; the caller has pool.mu.
func (m *Manager) showTemplate(t *template, node string) {
	if t.Node = nodeOf(t.Backend); t.Node != "" {
		t.NodeName = node
	}
	t.Making = m.pool.making[t.ID]
	if s := m.pool.seen[t.Checkpoint]; s != nil {
		t.SizeBytes, t.Copies, t.InUse = int64(s.SizeBytes), int(s.Copies), int(s.InUse) //nolint:gosec // sizes
	}
	t.Waiting = len(m.pool.held[t.ID])
	switch {
	case t.Checkpoint != "":
		t.State = TemplateReady
	case t.Error != "" && !t.Making:
		t.State = TemplateFailed
	default:
		t.State = TemplateMaking
	}
}

// DeleteTemplate deletes a template and the machines that wait on it. Sandboxes
// that run on it go on, and the next cold start of its kind makes another.
func (m *Manager) DeleteTemplate(ctx context.Context, id string) (*Template, error) {
	t, err := m.template(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(404, "not_found", "No such template", id+" does not exist: it was deleted, or nobody used it for sandbox.snapshot.max_age.")
	}
	if err != nil {
		return nil, err
	}
	c, err := m.comps.Container(t.Backend)
	if err != nil {
		return nil, backendErr("delete a template", t.Backend, err)
	}
	return &t.Template, m.dropTemplate(ctx, c, t)
}

// PokePool applies changed settings now.
func (m *Manager) PokePool() { m.pool.poke() }
