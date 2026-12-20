package statuspage

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"strings"
	"time"
)

// DayKind is the store record kind of the uptime day buckets: one record per
// day and server process (ID "2026-12-20.<proc>"), so servers sharing a
// database never overwrite each other. Readers merge them with Merge.
const DayKind = "status.day"

// Counts is seconds spent in each state during one day: operational,
// degraded, partial outage, major outage, maintenance, paused. Time not
// counted at all is "no data" (the server was not running or not sampling).
type Counts [6]int64

const (
	iOK = iota
	iDegraded
	iPartial
	iMajor
	iMaintenance
	iPaused
)

// Index is the Counts slot of a health.
func Index(h Health) int {
	switch h {
	case Degraded:
		return iDegraded
	case PartialOutage:
		return iPartial
	case MajorOutage:
		return iMajor
	case Maintenance:
		return iMaintenance
	case Paused:
		return iPaused
	}
	return iOK
}

// Observed is the time counted toward uptime: everything but paused, which
// is down on purpose and counts neither for nor against.
func (c Counts) Observed() int64 {
	return c[iOK] + c[iDegraded] + c[iPartial] + c[iMajor] + c[iMaintenance]
}

// Total is every second sampled, paused included.
func (c Counts) Total() int64 { return c.Observed() + c[iPaused] }

// Down is weighted downtime: major plus weight times partial (Atlassian
// Statuspage's formula; weight 1 is incident.io's). Degraded and maintenance
// count as up.
func (c Counts) Down(weight float64) float64 {
	return float64(c[iMajor]) + weight*float64(c[iPartial])
}

// DayDoc is the stored record of one day.
type DayDoc struct {
	Date  string            `json:"date"`
	TZ    string            `json:"tz"`
	Items map[string]Counts `json:"items"`
}

// Merge combines several servers' records of one day: per item, the one
// that sampled the most (they watched the same thing, so adding them would
// count it twice).
func Merge(docs ...map[string]Counts) map[string]Counts {
	out := map[string]Counts{}
	for _, d := range docs {
		for k, c := range d {
			if c.Total() > out[k].Total() {
				out[k] = c
			}
		}
	}
	return out
}

// Thresholds turn a day's counts into a bar colour.
type Thresholds struct {
	Weight     float64 // statuspage.uptime.partial_weight
	PartialMin int     // weighted minutes for an orange day
	MajorMin   int     // weighted minutes for a red day
	NoiseSec   int     // disruption under this leaves the day green
}

// Day codes, one letter per day in History.Days.
const (
	CodeNone     = 'n' // under a minute sampled
	CodeOK       = 'o'
	CodeDegraded = 'd'
	CodePartial  = 'p'
	CodeMajor    = 'x'
	CodePaused   = 'u' // mostly paused, nothing worse
)

// DayCode is the bar of one day.
func DayCode(c Counts, t Thresholds) byte {
	if c.Total() < 60 {
		return CodeNone
	}
	d := c.Down(t.Weight)
	switch {
	case d >= float64(t.MajorMin*60):
		return CodeMajor
	case d >= float64(t.PartialMin*60):
		return CodePartial
	case d >= float64(t.NoiseSec) || c[iDegraded] >= int64(t.NoiseSec):
		return CodeDegraded
	case c[iPaused] > c.Observed():
		return CodePaused
	}
	return CodeOK
}

// Percent is uptime over days, floored to two decimals so 99.999 never
// claims 100; nil when nothing was observed.
func Percent(days []Counts, weight float64) *float64 {
	var obs int64
	var down float64
	for _, c := range days {
		obs += c.Observed()
		down += c.Down(weight)
	}
	if obs == 0 {
		return nil
	}
	p := math.Floor(10000*(1-down/float64(obs))) / 100
	if p == 100 && down > 0 {
		p = 99.99
	}
	return &p
}

// Key is an item's stable, opaque id on the page (and in the day records):
// it survives renames and does not expose internal ids.
func Key(kind, id string) string {
	sum := sha256.Sum256([]byte("statuspage:" + kind + ":" + id))
	return hex.EncodeToString(sum[:5])
}

// Uptime is an item's uptime over the shown window.
type Uptime struct {
	Days         int              `json:"days" doc:"The window: statuspage.page.uptime_days."`
	ObservedDays int              `json:"observedDays" doc:"Days in the window with data."`
	Percent      *float64         `json:"percent" doc:"Floored to two decimals; null with no data."`
	windows      map[int]*float64 // the last 60 and 30 days, for narrow screens
}

// percent is the uptime over the last w days of the window.
func (u Uptime) percent(w int) *float64 {
	if w >= u.Days {
		return u.Percent
	}
	return u.windows[w]
}

// History is an item's day bars, oldest first.
type History struct {
	Start       string      `json:"start" doc:"The first day, YYYY-MM-DD in the page's time zone."`
	Days        string      `json:"days" doc:"One letter per day: o no disruption, d minor, p significant, x severe, u paused, n no data."`
	Disruptions []DayDetail `json:"disruptions" doc:"Only days that are not clean."`
}

// DayDetail is one day's counts in seconds.
type DayDetail struct {
	Date               string `json:"date"`
	DegradedSeconds    int64  `json:"degradedSeconds"`
	PartialSeconds     int64  `json:"partialSeconds"`
	MajorSeconds       int64  `json:"majorSeconds"`
	MaintenanceSeconds int64  `json:"maintenanceSeconds"`
	PausedSeconds      int64  `json:"pausedSeconds"`
	ObservedSeconds    int64  `json:"observedSeconds"`
}

// Window builds an item's uptime and bars from per-date counts (merged),
// for the days days ending today in loc.
func Window(byDate map[string]Counts, today time.Time, days int, t Thresholds) (Uptime, History) {
	start := today.AddDate(0, 0, -(days - 1))
	var b strings.Builder
	h := History{Start: start.Format(time.DateOnly), Disruptions: []DayDetail{}}
	u := Uptime{Days: days}
	list := make([]Counts, 0, days)
	for i := 0; i < days; i++ {
		date := start.AddDate(0, 0, i).Format(time.DateOnly)
		c := byDate[date]
		code := DayCode(c, t)
		b.WriteByte(code)
		if code != CodeNone {
			u.ObservedDays++
		}
		list = append(list, c)
		if code != CodeOK && code != CodeNone || c[iMaintenance] > 0 {
			h.Disruptions = append(h.Disruptions, DayDetail{Date: date, DegradedSeconds: c[iDegraded], PartialSeconds: c[iPartial], MajorSeconds: c[iMajor],
				MaintenanceSeconds: c[iMaintenance], PausedSeconds: c[iPaused], ObservedSeconds: c.Observed()})
		}
	}
	h.Days = b.String()
	u.Percent = Percent(list, t.Weight)
	u.windows = map[int]*float64{}
	for _, w := range []int{60, 30} {
		if w < days {
			u.windows[w] = Percent(list[days-w:], t.Weight)
		}
	}
	return u, h
}
