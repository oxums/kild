package timetravel

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

// Where the data of a resource comes from.
const (
	FromMoment = "moment"
	FromPoint  = "point"
	FromBackup = "backup"
	FromNone   = "none" // it had none then, or there is none: it starts empty
)

// have is what Kild has of the data of one resource.
type have struct {
	resource string
	volumes  []domain.VolumeAttachment // then; none: a key-value store
	group    bool                      // of a high-availability group: its points name a member's volume
	points   []*Point                  // in the order they were taken
	windows  []pitr.Window
	backups  []*store.Backup
	others   bool // there are older windows or backups, of another volume
	engine   bool
	fits     func(Part) bool // that part is of the past of what was there then, and what ran then can read it; nil: always
}

// source is the data chosen for one resource.
type source struct {
	from    string
	at      time.Time
	point   *Point
	parts   []Part // from a point: one per volume, in their order
	chain   string
	backups []*store.Backup // one per volume, or the one dump
}

// partsOf is what a point has of a resource. All of it, or nothing. A volume that
// was still empty is a part without a snapshot.
func (h *have) partsOf(p *Point) []Part {
	if p.State != PointDone {
		return nil
	}
	of := func(volume string) (out []Part) {
		for _, x := range p.Parts {
			if x.Resource == h.resource && (volume == "" || x.Volume == volume) {
				out = append(out, x)
			}
		}
		return out
	}
	if len(h.volumes) == 0 || h.group {
		if out := of(""); len(out) == 1 && h.ok(out[0]) {
			return out
		}
		return nil
	}
	var out []Part
	any := false
	for _, v := range h.volumes {
		if slices.Contains(p.Empty, v.Volume) {
			out = append(out, Part{Resource: h.resource, Volume: v.Volume})
			continue
		}
		x := of(v.Volume)
		if len(x) != 1 || !h.ok(x[0]) {
			return nil
		}
		out, any = append(out, x[0]), true
	}
	if !any {
		return nil
	}
	return out
}

func (h *have) ok(p Part) bool { return h.fits == nil || h.fits(p) }

// partsAt is of when the parts are: nothing in them is newer.
func partsAt(parts []Part) (at time.Time) {
	for _, p := range parts {
		at = maxTime(at, p.At)
	}
	return at
}

// pick chooses the data for the moment t: never newer than t, and else as close
// to it as there is. A point that was taken exactly then is copied, which takes
// seconds; an archive is replayed to t. before and after are the nearest moments
// that can be reached when t itself can't, in the milliseconds t comes in: a part
// of one that is cut off would make a moment at which they are not there yet.
func pick(t time.Time, h *have) (s *source, before, after *time.Time) {
	defer func() { before, after = whole(before), whole(after) }()
	try := func(c source) {
		if c.at.After(t) {
			if after == nil || c.at.Before(*after) {
				after = &c.at
			}
			return
		}
		if s == nil || c.at.After(s.at) {
			s = &c
		}
	}
	last := len(h.points) - 1 // the last one that is not newer than t: by order, not by time
	for last >= 0 && h.points[last].At.After(t) {
		last--
	}
	for i := last; i >= 0 && s == nil; i-- { // whether one fits can take a look at who wrote it, so no more than needed
		p := h.points[i]
		parts := h.partsOf(p)
		if parts == nil {
			continue
		}
		c := source{from: FromPoint, at: partsAt(parts), point: p, parts: parts}
		if p.At.Equal(t) {
			return &c, nil, nil
		}
		try(c)
	}
	for i := last + 1; i < len(h.points) && after == nil; i++ {
		if parts := h.partsOf(h.points[i]); parts != nil {
			at := maxTime(h.points[i].At, partsAt(parts))
			after = &at
		}
	}
	for _, w := range h.windows {
		switch {
		case !t.Before(w.From) && !t.After(w.To):
			return &source{from: FromMoment, at: t, chain: w.ChainID}, nil, nil
		case w.To.Before(t):
			try(source{from: FromMoment, at: w.To, chain: w.ChainID})
		default:
			try(source{from: FromMoment, at: w.From, chain: w.ChainID})
		}
	}
	if len(h.volumes) > 0 {
		if c := h.backup(func(at time.Time) bool { return !at.After(t) }); c != nil {
			try(*c)
		}
		if len(h.volumes) == 1 || h.engine {
			for _, b := range h.backups { // newest first: the last one after t is the nearest
				if b.FinishedAt.After(t) {
					try(source{from: FromBackup, at: *b.FinishedAt})
				}
			}
		}
	}
	if s != nil && !s.at.Equal(t) {
		before = &s.at
	}
	return s, before, after
}

// whole rounds up to milliseconds.
func whole(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	up := t.Add(time.Millisecond - 1).Truncate(time.Millisecond)
	return &up
}

// backup is the newest backup of each volume that is good, or nil when one has none.
func (h *have) backup(good func(time.Time) bool) *source {
	c := source{from: FromBackup}
	if h.engine {
		for _, b := range h.backups {
			if b.ResourceID == h.resource && b.Engine != "" && good(*b.FinishedAt) {
				c.at, c.backups = *b.FinishedAt, []*store.Backup{b}
				return &c
			}
		}
		return nil
	}
	for i, v := range h.volumes {
		var best *store.Backup
		for _, b := range h.backups {
			if (b.ResourceID == v.Volume || i == 0 && b.ResourceID == h.resource) && b.Engine == "" && good(*b.FinishedAt) && (best == nil || b.FinishedAt.After(*best.FinishedAt)) {
				best = b
			}
		}
		if best == nil {
			return nil
		}
		if c.backups = append(c.backups, best); c.at.IsZero() || best.FinishedAt.Before(c.at) {
			c.at = *best.FinishedAt // the oldest part says how old it is
		}
	}
	return &c
}

// sameMoment is the newest point at or before t that has the data of all of
// them, in one go: what an app expects of its files and its rows.
func sameMoment(t time.Time, all []*have) *Point {
	if len(all) == 0 {
		return nil
	}
	for _, p := range slices.Backward(all[0].points) {
		if !p.At.After(t) && !slices.ContainsFunc(all, func(h *have) bool { return h.partsOf(p) == nil }) {
			return p
		}
	}
	return nil
}

var reMajor = regexp.MustCompile(`^(\d+)`)

// majorOf is the major version in an image's tag: 16 in postgres:16.4-alpine. "": it does not say.
func majorOf(image string) string {
	image, _, _ = strings.Cut(image, "@")
	tag := image[strings.LastIndexByte(image, '/')+1:]
	_, tag, _ = strings.Cut(tag, ":")
	return reMajor.FindString(strings.TrimPrefix(tag, "v"))
}

// sameServer says whether the files of a database that one deployment wrote can
// be read by another: the same image, or the same major version of it.
func sameServer(wrote, reads *domain.Deployment, image func(*domain.Deployment) string) bool {
	if wrote == nil || reads == nil {
		return false
	}
	a, b := image(wrote), image(reads)
	if wrote.ID == reads.ID || a != "" && a == b {
		return true
	}
	name := func(s string) string {
		s, _, _ = strings.Cut(s, "@")
		if i := strings.LastIndexByte(s, ':'); i > strings.LastIndexByte(s, '/') {
			s = s[:i]
		}
		return s
	}
	return name(a) == name(b) && majorOf(a) != "" && majorOf(a) == majorOf(b)
}
