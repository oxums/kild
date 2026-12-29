package pitr

import (
	"fmt"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/store"
)

// Window is a stretch of time in which every moment can be restored.
type Window struct {
	ChainID string    `json:"chainId"`
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Live    bool      `json:"live" doc:"The archive is still growing: its right end moves."`
	// Volumes are the driver's names of the ones the archive is or was of: a
	// group's changes with the primary. None: it was on others and does not say which.
	Volumes []string `json:"-"`
	pinned  bool     // one kept base backup past the window: a single moment
}

// Gap is a stretch between two windows that no archive holds.
type Gap struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Code   string    `json:"code" doc:"Why the archive ended, stable for machines (slot_lost, disk_low, volume_changed, turned_off…)."`
	Reason string    `json:"reason"`
}

// split takes an archive's cuts out of its window.
func (w Window) split(cuts []Cut) (out []Window) {
	live := w.Live
	w.Live = false
	for _, x := range cuts {
		rest := x.To.IsZero()
		if x.Maybe || !rest && !x.To.After(w.From) || !x.From.Before(w.To) {
			continue
		}
		if !x.From.Before(w.From) {
			out = append(out, Window{ChainID: w.ChainID, From: w.From, To: x.From, Volumes: w.Volumes})
		}
		if w.From = x.To; rest {
			w.From = w.To.Add(1) // nothing is left of it
			break
		}
	}
	if !w.From.After(w.To) {
		out = append(out, w)
	}
	if len(out) > 0 {
		out[len(out)-1].Live = live
	}
	return out
}

// windows is what can be restored, oldest first, and the gaps in between.
// Windows of two chains overlap when the clock was set back: each moment then
// exists in both, and chainId says which one is meant.
func windows(chains []*Chain, bases []*store.Backup) (ws []Window, gaps []Gap) {
	for _, c := range chains {
		of := append(slices.Clone(c.Past), c.VolumeKey)
		if c.unnamed() {
			of = nil
		}
		var w *Window
		for _, b := range basesOf(c, bases) {
			switch {
			case b.Start.segStart(c.SegmentSize) < c.KeepFrom:
				// A pinned base past the window keeps only its own log: one moment.
				ws = append(ws, Window{ChainID: c.ID, From: b.EndTime, To: b.EndTime, Volumes: of, pinned: true})
			case w == nil:
				w = &Window{ChainID: c.ID, From: b.EndTime, To: c.CoveredAt, Live: c.EndedAt == nil, Volumes: of}
			}
		}
		if w != nil {
			ws = append(ws, w.split(c.Cuts)...)
		}
	}
	slices.SortStableFunc(ws, func(a, b Window) int { return a.From.Compare(b.From) })
	reason := map[string]*Chain{}
	for _, c := range chains {
		reason[c.ID] = c
	}
	var end time.Time
	var last *Chain
	for _, w := range ws {
		if last != nil && w.From.After(end) {
			g := Gap{From: end, To: w.From, Code: last.EndCode, Reason: last.EndReason}
			if i := slices.IndexFunc(last.Cuts, func(x Cut) bool { return !x.Maybe && x.From.Equal(end) }); i >= 0 {
				g.Code, g.Reason = last.Cuts[i].Code, last.Cuts[i].Reason
			} else if g.Code == "" || last.ID == w.ChainID {
				g.Code, g.Reason = "expired", "Only a pinned base backup is kept from before this."
			}
			gaps = append(gaps, g)
		}
		if w.To.After(end) || last == nil {
			end, last = w.To, reason[w.ChainID]
		}
	}
	return ws, gaps
}

// pick finds the archive and base backup for a restore to at. chainID "" is
// the newest archive that holds the moment.
func pick(chains []*Chain, bases []*store.Backup, chainID string, at, now time.Time) (*Chain, baseInfo, error) {
	const f = time.RFC3339
	ws, gaps := windows(chains, bases)
	if chainID != "" {
		ws = slices.DeleteFunc(ws, func(w Window) bool { return w.ChainID != chainID })
	}
	if len(ws) == 0 {
		return nil, baseInfo{}, backup.NewProblem("no_archive", "There is nothing to restore to a moment yet", "Point-in-time recovery needs a finished base backup and the log since then, and this database has none.",
			"Turn it on (kild backup pitr on <database>) and wait for the first base backup, or restore a dump (kild backup list).", nil)
	}
	for i := len(ws) - 1; i >= 0; i-- {
		w := ws[i]
		if at.Before(w.From) || at.After(w.To) {
			continue
		}
		c := chains[slices.IndexFunc(chains, func(c *Chain) bool { return c.ID == w.ChainID })]
		var best *baseInfo
		for _, b := range basesOf(c, bases) {
			if !b.EndTime.After(at) && w.pinned == (b.Start.segStart(c.SegmentSize) < c.KeepFrom) {
				best = &b
			}
		}
		if best != nil {
			return c, *best, nil
		}
	}
	if at.After(now) { // only here: the database's clock may be ahead of ours, and its moments count
		return nil, baseInfo{}, backup.NewProblem("target_in_future", "That moment is in the future", fmt.Sprintf("You asked for %s and it is %s now.", at.UTC().Format(f), now.UTC().Format(f)),
			"Pick a moment in the past. Times need their offset (2026-12-21T14:02:00+01:00): check it is the right one.", nil)
	}
	if first := ws[0].From; at.Before(first) {
		return nil, baseInfo{}, backup.NewProblem("target_before_window", "That moment is older than the archive", fmt.Sprintf("You asked for %s. The earliest moment that can be restored is %s, when the first kept base backup ended.", at.UTC().Format(f), up(first).Format(f)),
			"Restore to "+up(first).Format(f)+" or later, or restore an older dump (kild backup list).", nil)
	}
	for _, g := range gaps {
		if at.After(g.From) && at.Before(g.To) {
			return nil, baseInfo{}, backup.NewProblem("target_in_gap", "The archive has a gap at that moment", fmt.Sprintf("No moment between %s and %s can be restored. %s", g.From.UTC().Format(f), up(g.To).Format(f), g.Reason),
				fmt.Sprintf("Restore to the last moment before it (%s) or the first after it (%s).", g.From.UTC().Format(f), up(g.To).Format(f)), nil)
		}
	}
	end := ws[0].To
	for _, w := range ws {
		if w.To.After(end) {
			end = w.To
		}
	}
	return nil, baseInfo{}, backup.NewProblem("target_not_archived", "The archive does not reach that moment yet", fmt.Sprintf("You asked for %s and it holds everything until %s.", at.UTC().Format(f), end.UTC().Format(f)),
		"Restore to "+end.UTC().Format(f)+" (when the database slept or was stopped since then, that is the same data), or wait until the archive has caught up (kild backup pitr status <database>).", nil)
}

// up rounds to the next whole second, so a moment printed in a message is
// inside the window when it is typed back.
func up(t time.Time) time.Time {
	if r := t.Truncate(time.Second); !r.Equal(t) {
		return r.Add(time.Second).UTC()
	}
	return t.UTC()
}

// needed picks the pieces that restore base b to at: from the base's first
// segment to the first piece that holds every commit before at, and one more,
// where Postgres normally finds the later commit it stops at. Not one of a later
// timeline: the recovery goes to the last piece's, and that is the moment's.
func needed(c *Chain, b baseInfo, all []piece, at time.Time) ([]piece, error) {
	from := b.Start.segStart(c.SegmentSize)
	joined, end, hole := run(all, from)
	last := slices.IndexFunc(joined, func(p piece) bool { return p.End >= b.End && !p.Clock.Before(at) })
	switch {
	case last >= 0:
		if last+1 < len(joined) && joined[last+1].Tli == joined[last].Tli {
			last++
		}
		return joined[:last+1], nil
	case end >= b.End && !at.After(b.EndTime): // only the base's own moment: a pinned base past the window
		return joined[:1+slices.IndexFunc(joined, func(p piece) bool { return p.End >= b.End })], nil
	case !hole && end >= c.End && !at.After(c.CoveredAt): // nothing was written between the last piece and at
		return joined, nil
	}
	return nil, backup.NewProblem("archive_incomplete", "A part of the archive is missing", fmt.Sprintf("The log from %s on is not at the destination, and the restore needs it up to %s. Nothing was restored.", end, at.UTC().Format(time.RFC3339)),
		fmt.Sprintf("Restore to %s or earlier. Check whether something deletes objects under %s (a lifecycle rule on the bucket).", lastClock(joined, b.EndTime).UTC().Format(time.RFC3339), c.Prefix), nil)
}

func lastClock(ps []piece, or time.Time) time.Time {
	for _, p := range slices.Backward(ps) {
		if !p.Clock.IsZero() {
			return p.Clock
		}
	}
	return or
}
