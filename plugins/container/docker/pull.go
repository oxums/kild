package docker

import (
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Image pull progress per workload (Workload.pull), from the daemon's
// POST /images/create JSON stream: one message per layer event,
// {"id":"<12 hex>","status":"Downloading","progressDetail":{"current":n,"total":m}}.
// Kept until the workload is deleted so the core sees how a pull ended.

// pullMsg is one message of the daemon's pull stream.
type pullMsg struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	ProgressDetail struct {
		Current uint64 `json:"current"`
		Total   uint64 `json:"total"`
	} `json:"progressDetail"`
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// layerStatus maps the daemon's per-layer statuses (Docker and Podman's
// compat API word them the same) to the contract's; "" is not a layer event
// ("Pulling from library/x" carries the tag as id, "Digest: …" none).
var layerStatus = map[string]string{
	"Pulling fs layer":   "waiting",
	"Waiting":            "waiting",
	"Downloading":        "downloading",
	"Verifying Checksum": "verifying",
	"Download complete":  "downloaded",
	"Extracting":         "extracting",
	"Pull complete":      "done",
	"Already exists":     "exists",
}

// pullFold folds pull messages into an ImagePull.
type pullFold struct {
	p    *containerv1.ImagePull
	byID map[string]*containerv1.PullLayer
}

func newPullFold(ref string, start time.Time) *pullFold {
	return &pullFold{p: &containerv1.ImagePull{Ref: ref, Phase: "resolving", StartedAtMs: start.UnixMilli()}, byID: map[string]*containerv1.PullLayer{}}
}

func (f *pullFold) add(m pullMsg) {
	st := layerStatus[m.Status]
	if strings.HasPrefix(m.Status, "Retrying") {
		st = "downloading" // "Retrying in 5 seconds"
	}
	if st == "" || m.ID == "" {
		return
	}
	l := f.byID[m.ID]
	if l == nil {
		l = &containerv1.PullLayer{Id: m.ID}
		f.byID[m.ID] = l
		f.p.Layers = append(f.p.Layers, l)
	}
	l.Status = st
	if t := m.ProgressDetail.Total; t > 0 && (st == "downloading" || l.Total == 0) {
		l.Total = t // while extracting the daemon counts the same compressed bytes
	}
	switch st {
	case "downloading", "extracting":
		l.Current = m.ProgressDetail.Current
	case "verifying", "downloaded", "done":
		l.Current = l.Total
	}
	f.p.Phase = foldPhase(f.p.Layers)
}

// foldPhase: downloading while any layer still downloads, then extracting.
func foldPhase(ls []*containerv1.PullLayer) string {
	if len(ls) == 0 {
		return "resolving"
	}
	for _, l := range ls {
		if l.Status == "waiting" || l.Status == "downloading" || l.Status == "verifying" {
			return "downloading"
		}
	}
	return "extracting"
}

func (f *pullFold) finish(err error) {
	f.p.FinishedAtMs = time.Now().UnixMilli()
	if err != nil {
		f.p.Phase, f.p.Error = "failed", err.Error()
		return
	}
	f.p.Phase = "done"
	for _, l := range f.p.Layers {
		if l.Status != "exists" {
			l.Status, l.Current = "done", l.Total
		}
	}
}

// setPull records a copy of handle's pull.
func (b *backend) setPull(handle string, p *containerv1.ImagePull) {
	c := proto.Clone(p).(*containerv1.ImagePull)
	b.mu.Lock()
	b.pulls[handle] = c
	b.mu.Unlock()
}

// attachPulls sets Workload.pull on the listed workloads (the caller must not hold b.mu).
func (b *backend) attachPulls(ws map[string]*containerv1.Workload) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for h, w := range ws {
		if p := b.pulls[h]; p != nil {
			w.Pull = proto.Clone(p).(*containerv1.ImagePull)
		}
	}
}
