package timetravel

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// State is all there is to know about an environment's time travel.
type State struct {
	EnvironmentID string     `json:"environmentId"`
	Enabled       bool       `json:"enabled" doc:"false: an administrator turned time travel off for the server (timetravel.enabled)."`
	Abilities     []Ability  `json:"abilities" nullable:"false" doc:"What Kild can do with each resource that has data."`
	Points        []*Point   `json:"points" nullable:"false" doc:"Newest first."`
	UsedBytes     int64      `json:"usedBytes" doc:"What all points hold that nothing else does, as far as the volume drivers can tell."`
	Runs          []*Run     `json:"runs" nullable:"false" doc:"Newest first."`
	Schedule      Schedule   `json:"schedule"`
	NextAt        *time.Time `json:"nextAt" doc:"When the next point is due."`
	Paused        *Problem   `json:"paused" doc:"Why no points are taken for now."`
	Failed        *Problem   `json:"failed" doc:"Why the last point of the schedule could not be taken, or what it lacks."`

	// For whoever asks: the API fills these in.
	CanEdit   bool `json:"canEdit" doc:"You may take, change and delete points, and say when Kild takes them."`
	CanGoBack bool `json:"canGoBack" doc:"You may go back in place, and switch, stop and undo that."`
	CanCopy   bool `json:"canCopy" doc:"You may open a copy."`
}

// Schedule is when points of an environment are taken, of what, and how long they stay.
type Schedule struct {
	Schedule     string   `json:"schedule" doc:"hourly, daily, weekly, or five cron fields. Empty: only by hand."`
	Resources    []string `json:"resources" nullable:"false" doc:"Ids of those whose data a point has. With a - before each: all but those, also what is added later. None: all that can."`
	KeepLast     int      `json:"keepLast" doc:"How many of the newest points stay, however close together they were taken."`
	KeepHourly   int      `json:"keepHourly"`
	KeepDaily    int      `json:"keepDaily"`
	KeepWeekly   int      `json:"keepWeekly"`
	BeforeDeploy bool     `json:"beforeDeploy" doc:"Take one right before a deployment of a service, database or function starts."`
	UndoKeepMs   int64    `json:"undoKeepMs" doc:"How long the data from before stays after going back."`
	TimeZone     string   `json:"timeZone" doc:"The time zone the schedule is read in, and in which an hour, a day and a week of the points to keep begin (backup.schedule.timezone). Empty: the server's own, which has no name."`
}

func (m *Manager) schedule(c config.Chain) Schedule {
	s := Schedule{Schedule: SetSchedule.Get(m.Config, c), Resources: listed(SetResources.Get(m.Config, c)), BeforeDeploy: SetBeforeDeploy.Get(m.Config, c), UndoKeepMs: SetUndoKeep.Get(m.Config, c).Milliseconds(),
		KeepLast: SetKeepLast.Get(m.Config, c), KeepHourly: SetKeepHourly.Get(m.Config, c), KeepDaily: SetKeepDaily.Get(m.Config, c), KeepWeekly: SetKeepWeekly.Get(m.Config, c), TimeZone: zoneName(backup.Timezone(m.Config, c))}
	if s.Resources == nil {
		s.Resources = []string{}
	}
	return s
}

// zoneName is the IANA name of a time zone. Go calls the server's own "Local"
// when it comes from /etc/localtime, which is a link to it nearly everywhere.
func zoneName(l *time.Location) string {
	if name := l.String(); name != "Local" {
		return name
	}
	to, _ := os.Readlink("/etc/localtime")
	_, name, _ := strings.Cut(to, "zoneinfo/")
	return name
}

// State says how an environment's time travel is now.
func (m *Manager) State(ctx context.Context, envID string) (*State, error) {
	p, err := m.placeOf(ctx, m.Store, envID)
	if err != nil {
		return nil, err
	}
	head, err := m.Store.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, err
	}
	out := &State{EnvironmentID: envID, Enabled: SetEnabled.Get(m.Config, config.Instance), Abilities: []Ability{}, Schedule: m.schedule(p.chain)}
	things, err := m.look(ctx, p, head.Document, head.Document, nil, true)
	if err != nil {
		return nil, err
	}
	for _, t := range things {
		out.Abilities = append(out.Abilities, t.Ability)
	}
	if out.Runs, err = m.Runs(ctx, envID); err != nil {
		return nil, err
	}
	if out.Points, err = m.Points(ctx, envID); err != nil {
		return nil, err
	}
	there, _, err := m.snapshotsThere(ctx, p, out.Points)
	if err != nil {
		return nil, err
	}
	for _, pt := range out.Points {
		for i := range pt.Parts {
			x := &pt.Parts[i]
			if s := there[x.Snapshot]; s != nil {
				x.Bytes = int64(s.UsedBytes)
			}
			out.UsedBytes += x.Bytes
		}
	}
	if sc, _ := parseSchedule(out.Schedule.Schedule); sc != nil && out.Enabled {
		at := m.now().In(backup.Timezone(m.Config, p.chain))
		if !due(sc, out.Points, at) {
			at = sc.Next(at)
		}
		m.mu.Lock()
		at = maxTime(at, m.later[envID]).UTC()
		m.mu.Unlock()
		out.NextAt = &at
	}
	slices.Reverse(out.Points)
	n, err := get[note](ctx, m.Store, KindNote, envID)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Paused, out.Failed = n.Paused, n.Failed
	return out, nil
}

// snapshotsThere asks the drivers which snapshots of points still exist. silent
// says of a driver why it could not answer.
func (m *Manager) snapshotsThere(ctx context.Context, p *place, points []*Point) (there map[string]*volumev1.VolumeSnapshot, silent map[string]string, err error) {
	there, silent = map[string]*volumev1.VolumeSnapshot{}, map[string]string{}
	asked := map[string]bool{}
	for _, pt := range points {
		for _, x := range pt.Parts {
			if x.Driver == "" || asked[x.Driver] {
				continue
			}
			asked[x.Driver] = true
			list, err := m.listSnapshots(ctx, x.Driver, "", map[string]string{deploy.LabelEnvironment: p.env.ID})
			if err != nil {
				silent[x.Driver] = plain(err).Error()
				continue
			}
			for _, s := range list {
				there[s.SnapshotId] = s
			}
		}
	}
	return there, silent, ctx.Err()
}

// Retains reports whether a setting has a say in which points stay.
func Retains(key string) bool {
	return slices.Contains([]string{SetKeepLast.Key, SetKeepHourly.Key, SetKeepDaily.Key, SetKeepWeekly.Key}, key)
}

func retention(cfg *config.Resolver, c config.Chain) backup.Retention {
	return backup.Retention{KeepLast: SetKeepLast.Get(cfg, c), Hourly: SetKeepHourly.Get(cfg, c), Daily: SetKeepDaily.Get(cfg, c), Weekly: SetKeepWeekly.Get(cfg, c)}
}

// Less says which points go once the settings are as in now.
func (m *Manager) Less(ctx context.Context, now *config.Resolver) ([]keep.Loss, error) {
	list, err := all[Point](ctx, m.Store, KindPoint)
	if err != nil {
		return nil, err
	}
	runs, err := all[run](ctx, m.Store, KindRun)
	if err != nil {
		return nil, err
	}
	places, err := m.places(ctx)
	if err != nil {
		return nil, err
	}
	by := map[string][]*Point{}
	for _, p := range list {
		by[p.EnvironmentID] = append(by[p.EnvironmentID], p)
	}
	var out []keep.Loss
	for envID, pts := range by {
		p := places[envID]
		if p == nil {
			continue
		}
		inOrder(pts)
		gone := func(cfg *config.Resolver) []*Point {
			return expired(pts, retention(cfg, p.chain), backup.Timezone(cfg, p.chain), func(x *Point) bool { return m.needed(x, runs) })
		}
		anyway := gone(m.Config)
		l := keep.Loss{Env: envID, Name: "everything", One: "point in time", Many: "points in time"}
		for _, x := range gone(now) {
			if slices.Contains(anyway, x) {
				continue
			}
			if l.Count++; l.Oldest.IsZero() || x.At.Before(l.Oldest) {
				l.Oldest = x.At
			}
		}
		if l.Count > 0 {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b keep.Loss) int { return strings.Compare(a.Env, b.Env) })
	return out, nil
}
