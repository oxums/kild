package deploy

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// The image pull of a starting deployment (D83): backends report each
// workload's pull per layer (container.v1 Workload.pull); the engine folds the
// replicas' reports into one deployment-level state with bytes, a smoothed
// speed and an ETA, publishes it live (kind "deployment.pull" on env.<id>) and
// serves it on GET /v1/deployments/{id}. The deploy log gets one line when the
// pull starts and one when it ends, instead of "Still preparing" every interval.

var (
	setPullPublishEvery = config.NewDuration("deploy.pull.publish_interval", 500*time.Millisecond,
		config.Desc("Pull progress interval", "While a deployment pulls its image, how often its progress (bytes, speed, time left) is sent to the people watching. Phase changes are sent at once."),
		config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(), scoped)
	setPullSpeedWindow = config.NewDuration("deploy.pull.speed_window", 5*time.Second,
		config.Desc("Pull speed smoothing", "Time constant of the moving average behind a pull's speed and time left: longer is steadier, shorter follows changes faster."),
		config.UnitOf("ms"), config.Range(500, 120_000), config.IsAdvanced(), scoped)
	setPullKeep = config.NewDuration("deploy.pull.keep", 15*time.Minute,
		config.Desc("Finished pull kept", "How long a deployment's finished or failed image pull stays readable on GET /v1/deployments/{id} (it is kept in memory)."),
		config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.IsAdvanced())
)

// Pull phases and layer statuses (container.v1 ImagePull).
const (
	PullResolving   = "resolving"
	PullDownloading = "downloading"
	PullExtracting  = "extracting"
	PullDone        = "done"
	PullFailed      = "failed"
)

var phaseRank = map[string]int{PullResolving: 0, PullDownloading: 1, PullExtracting: 2, PullDone: 3}

var layerRank = map[string]int{"waiting": 0, "downloading": 1, "verifying": 2, "downloaded": 3, "extracting": 4, "done": 5, "exists": 5}

// PullState is a deployment's image pull.
type PullState struct {
	DeploymentID  string      `json:"deploymentId"`
	ResourceID    string      `json:"resourceId"`
	Image         string      `json:"image" doc:"The image, as the deployment names it. Empty while it comes from the machine that built it."`
	To            string      `json:"to,omitempty" doc:"Which machine it is sent to, when it comes from Kild's own registry or from the machine that built it."`
	Phase         string      `json:"phase" enum:"resolving,downloading,extracting,done,failed"`
	DoneBytes     uint64      `json:"doneBytes" doc:"Bytes downloaded, over the layers that were not already on the server."`
	TotalBytes    uint64      `json:"totalBytes" doc:"Sum of the known layer sizes (compressed)."`
	SavedBytes    uint64      `json:"savedBytes,omitempty" doc:"Smart layer transfer: how many of totalBytes came from the registry of the base image, and not from another machine."`
	SavedFrom     string      `json:"savedFrom,omitempty" doc:"The registry they came from: docker.io. More than one are joined with and."`
	LayersUnknown int         `json:"layersUnknown" doc:"Layers whose size is not known yet: while above 0, totalBytes is a lower bound."`
	BytesPerSec   float64     `json:"bytesPerSec" doc:"Download speed, a moving average (deploy.pull.speed_window). 0 outside the downloading phase."`
	EtaMs         int64       `json:"etaMs" doc:"Download time left in milliseconds; -1 while unknown (sizes still unknown, no speed yet, or not downloading)."`
	Layers        []PullLayer `json:"layers"`
	Cached        bool        `json:"cached" doc:"The image was already on the server: nothing was pulled."`
	StartedAt     time.Time   `json:"startedAt"`
	FinishedAt    *time.Time  `json:"finishedAt,omitempty"`
	Error         string      `json:"error,omitempty" doc:"Phase failed: what happened, why, and how to fix it."`
	Reason        string      `json:"reason,omitempty" enum:"auth,not_found,platform,rate_limit,no_space,stalled,network,tls,other" doc:"Phase failed: the kind of failure."`
}

// PullLayer is one filesystem layer of a pull.
type PullLayer struct {
	ID      string `json:"id" doc:"Short digest."`
	Status  string `json:"status" enum:"waiting,downloading,verifying,downloaded,extracting,done,exists"`
	Current uint64 `json:"current" doc:"Bytes downloaded; while extracting, bytes extracted."`
	Total   uint64 `json:"total" doc:"Compressed size; 0 while unknown."`
	From    string `json:"from,omitempty" doc:"The registry it came from, when that is not the image's own (Smart layer transfer)."`
}

// pullTracker folds the reports of one deployment's pull over time.
type pullTracker struct {
	mu sync.Mutex
	st PullState // Layers is replaced on every observe, never changed in place

	speedSet bool
	at       time.Time // last sample
	atDone   uint64
}

func newPullTracker(d *domain.Deployment, image string) *pullTracker {
	return &pullTracker{st: PullState{DeploymentID: d.ID, ResourceID: d.ResourceID, Image: image, EtaMs: -1}}
}

// PullTracker folds one workload's pull reports for callers outside the
// engine: a starting sandbox (core/sandbox), whose id is the ResourceID.
type PullTracker struct{ t *pullTracker }

// NewPullTracker tracks the pull of image by resourceID.
func NewPullTracker(resourceID, image string) *PullTracker {
	return &PullTracker{newPullTracker(&domain.Deployment{ResourceID: resourceID}, image)}
}

// Observe folds a report at now (window: the speed's time constant) and returns the phase before and after.
func (p *PullTracker) Observe(now time.Time, window time.Duration, ps ...*containerv1.ImagePull) (was, is string) {
	return p.t.observe(now, window, ps)
}

// State returns the current state; ok is false until a backend reported a pull.
func (p *PullTracker) State() (PullState, bool) { return p.t.state() }

// state returns the current state; ok is false until a backend reported a pull.
func (t *pullTracker) state() (PullState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.st, t.st.Phase != ""
}

// observe folds the replicas' reports at now (window: the speed's time
// constant) and returns the phase before and after.
func (t *pullTracker) observe(now time.Time, window time.Duration, ps []*containerv1.ImagePull) (was, is string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	was = t.st.Phase
	if len(ps) == 0 {
		return was, was
	}
	phase, cached, errMsg := "", true, ""
	var started, finished int64
	byID := map[string]*PullLayer{}
	sent := map[string]bool{} // layers that one of the machines got from the image's own registry
	var order []string
	for _, p := range ps {
		switch {
		case p.Phase == PullFailed:
			phase = PullFailed
			errMsg = firstOf(errMsg, p.Error)
		case phase == PullFailed:
		case phase == "" || phaseRank[p.Phase] < phaseRank[phase]:
			phase = p.Phase // the replica furthest behind
		}
		cached = cached && p.Cached
		if p.StartedAtMs > 0 && (started == 0 || p.StartedAtMs < started) {
			started = p.StartedAtMs
		}
		finished = max(finished, p.FinishedAtMs)
		for _, l := range p.Layers {
			cur := byID[l.Id]
			if cur == nil {
				cur = &PullLayer{ID: l.Id}
				byID[l.Id] = cur
				order = append(order, l.Id)
			}
			if cur.Status == "" || layerRank[l.Status] > layerRank[cur.Status] || l.Status == cur.Status && l.Current > cur.Current {
				cur.Status, cur.Current = l.Status, l.Current
			}
			cur.From = firstOf(cur.From, l.From)
			cur.Total = max(cur.Total, l.Total)
			sent[l.Id] = sent[l.Id] || l.From == "" && l.Status != "waiting" && l.Status != "exists"
		}
	}
	if _, ok := phaseRank[phase]; !ok && phase != PullFailed {
		phase = PullDownloading // a backend's own word for it
	}
	st := &t.st
	st.Phase, st.Cached, st.Error = phase, cached, errMsg
	if started > 0 {
		st.StartedAt = time.UnixMilli(started)
	} else if st.StartedAt.IsZero() {
		st.StartedAt = now
	}
	st.FinishedAt, st.Reason = nil, ""
	if phase == PullDone || phase == PullFailed {
		f := now
		if finished > 0 {
			f = time.UnixMilli(finished)
		}
		st.FinishedAt = &f
	}
	if phase == PullFailed {
		st.Reason = pullReason(errMsg)
	}
	st.Layers = make([]PullLayer, 0, len(order))
	st.DoneBytes, st.TotalBytes, st.LayersUnknown, st.SavedBytes, st.SavedFrom = 0, 0, 0, 0, ""
	var from []string
	for _, id := range order {
		l := *byID[id]
		if sent[id] {
			l.From = ""
		}
		st.Layers = append(st.Layers, l)
		if l.Status == "exists" {
			continue
		}
		if l.Total == 0 && layerRank[l.Status] < layerRank["verifying"] {
			st.LayersUnknown++
		}
		st.TotalBytes += l.Total
		if l.From != "" {
			st.SavedBytes += l.Total
			if !slices.Contains(from, l.From) {
				from = append(from, l.From)
			}
		}
		if layerRank[l.Status] >= layerRank["verifying"] {
			st.DoneBytes += l.Total // downloaded; Current counts extraction from here on
		} else {
			st.DoneBytes += l.Current
		}
	}
	slices.Sort(from)
	st.SavedFrom = strings.Join(from, " and ")
	st.TotalBytes = max(st.TotalBytes, st.DoneBytes)
	t.sample(now, window)
	return was, phase
}

// sample updates the speed (an exponentially weighted moving average with
// time constant window, so uneven poll intervals weigh correctly) and the ETA.
func (t *pullTracker) sample(now time.Time, window time.Duration) {
	st := &t.st
	if st.Phase != PullDownloading {
		st.BytesPerSec, st.EtaMs, t.speedSet = 0, -1, false
		t.at, t.atDone = now, st.DoneBytes
		return
	}
	if dt := now.Sub(t.at).Seconds(); !t.at.IsZero() && dt > 0 {
		inst := 0.0
		if st.DoneBytes > t.atDone {
			inst = float64(st.DoneBytes-t.atDone) / dt
		}
		if !t.speedSet {
			st.BytesPerSec, t.speedSet = inst, true
		} else {
			a := 1 - math.Exp(-dt/max(window.Seconds(), 0.001))
			st.BytesPerSec += a * (inst - st.BytesPerSec)
		}
	}
	t.at, t.atDone = now, st.DoneBytes
	st.EtaMs = -1
	if st.LayersUnknown == 0 && st.TotalBytes > 0 && st.BytesPerSec >= 1 {
		st.EtaMs = int64(float64(st.TotalBytes-st.DoneBytes) / st.BytesPerSec * 1000)
	}
}

// pullReason classifies a backend's pull error (image.Explain, c/docker's
// explainPull) for the UI; the message itself carries the fix.
func pullReason(msg string) string {
	m := strings.ToLower(msg)
	has := func(xs ...string) bool {
		for _, x := range xs {
			if strings.Contains(m, x) {
				return true
			}
		}
		return false
	}
	switch {
	case has("the download stalled"): // image.Stalled; it may name a registry that says anything
		return "stalled"
	case has("no match for platform", "no matching manifest", "other architectures only"):
		return "platform"
	case has("toomanyrequests", "rate-limit", "rate limit"):
		return "rate_limit"
	case has("no space left", "disk filled", "disk is full", "free on the disk"):
		return "no_space"
	case has("unauthorized", "denied", "authentication required", "basic auth credentials", "refused access", "401", "403"):
		return "auth"
	case has("not found", "manifest unknown", "name unknown"):
		return "not_found"
	case has("x509", "certificate"):
		return "tls"
	case has("no such host", "i/o timeout", "connection refused", "network is unreachable", "cannot reach", "cannot resolve", "handshake timeout", "connection reset"):
		return "network"
	}
	return "other"
}

// pullLine is the deploy log line for a pull that ended (phase done).
func pullLine(st PullState) string {
	if st.To != "" {
		return sentLine(st)
	}
	if st.Cached {
		return fmt.Sprintf("Image %s is already on this server: nothing to pull", st.Image)
	}
	took := time.Duration(0)
	if st.FinishedAt != nil {
		took = st.FinishedAt.Sub(st.StartedAt)
	}
	s := fmt.Sprintf("Pulled %s (%s) in %s", st.Image, humanize.Bytes(st.TotalBytes), max(took, 0).Round(time.Second))
	return s + reusedLayers(st, "here")
}

func reusedLayers(st PullState, where string) string {
	reused := 0
	for _, l := range st.Layers {
		if l.Status == "exists" {
			reused++
		}
	}
	if reused == 0 {
		return ""
	}
	return fmt.Sprintf("; %d of %d layers were already %s", reused, len(st.Layers), where)
}

// ---- engine side ----

// startPull begins tracking d's pull; again is true when an earlier wait of
// this deployment (a restart) tracked one. to names the machine it is sent to.
func (e *Engine) startPull(d *domain.Deployment, image, to string) (t *pullTracker, again bool) {
	t = newPullTracker(d, image)
	t.st.To = to
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pulls == nil {
		e.pulls = map[string]*pullTracker{}
	}
	_, again = e.pulls[d.ID]
	e.pulls[d.ID] = t
	return t, again
}

// endPull keeps a reported pull readable for deploy.pull.keep, then drops it.
func (e *Engine) endPull(d *domain.Deployment, snap *Snapshot, t *pullTracker) {
	drop := func() {
		e.mu.Lock()
		if e.pulls[d.ID] == t {
			delete(e.pulls, d.ID)
		}
		e.mu.Unlock()
	}
	if _, ok := t.state(); !ok {
		drop()
		return
	}
	time.AfterFunc(setPullKeep.Get(e.cfg, e.chain(snap.ProjectID, "")), drop)
}

// Pull returns a deployment's image pull, if one is tracked.
func (e *Engine) Pull(deploymentID string) (PullState, bool) {
	e.mu.Lock()
	t := e.pulls[deploymentID]
	e.mu.Unlock()
	if t == nil {
		return PullState{}, false
	}
	return t.state()
}

// pullWatch is waitReady's view of a pull: it feeds the tracker, writes the
// start and end lines, and publishes progress.
type pullWatch struct {
	t      *pullTracker
	again  bool
	every  time.Duration
	window time.Duration
	sent   time.Time
	logged bool // "Pulling …" written
}

func (e *Engine) watchPull(d *domain.Deployment, snap *Snapshot) *pullWatch {
	image := firstOf(d.ImageDigest, snap.Image)
	t, again := e.startPull(d, image, e.sentTo(d.ID, image))
	c := e.chain(snap.ProjectID, "")
	return &pullWatch{t: t, again: again, every: setPullPublishEvery.Get(e.cfg, c), window: setPullSpeedWindow.Get(e.cfg, c)}
}

// observePull takes one poll's reports. It returns true while a reported pull
// is under way (the vague "Still preparing" lines are not needed then).
func (e *Engine) observePull(d *domain.Deployment, w *pullWatch, ps []*containerv1.ImagePull, now time.Time) bool {
	was, is := w.t.observe(now, w.window, ps)
	if is == "" {
		return false
	}
	st, _ := w.t.state()
	switch {
	case is == was:
	case is == PullDone:
		if !st.Cached || !w.again { // a restart need not say the image is still here
			e.logs(d.ResourceID, d.ID, "system", pullLine(st))
		}
	case (is == PullDownloading || is == PullExtracting) && !w.logged: // not on resolving: it may turn out cached
		w.logged = true
		if st.To != "" {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("Sending the image to "+st.To))
		} else {
			e.logs(d.ResourceID, d.ID, "system", logmark.Step("Pulling "+st.Image))
		}
	}
	if is != was || now.Sub(w.sent) >= w.every {
		w.sent = now
		if e.onPull != nil {
			e.onPull(d.EnvironmentID, st)
		}
	}
	return is != PullDone && is != PullFailed
}
