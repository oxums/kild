package autoupdate

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/config"
)

// Project defaults: a service whose setting is "default" (or empty) takes
// these, resolved through the config chain (instance → workspace → project →
// environment), the way Renovate's packageRules layer over its defaults.
var defaultScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	setDefMode = config.NewEnum("autoupdate.default.mode", ModeOff, []string{ModeOff, ModeNotify, ModeStage, ModeAuto},
		config.Desc("Updates: default mode", "What services whose Updates setting is Project default do: off, notify, stage a changeset for review, or apply automatically."), defaultScopes)
	setDefTrack = config.NewEnum("autoupdate.default.track", TrackDigest, []string{TrackDigest, TrackPatch, TrackMinor, TrackMajor},
		config.Desc("Updates: default track", "How far an update may move: digest (same tag, rebuilt image), patch (1.2.3 → 1.2.9), minor (→ 1.9.0) or major."), defaultScopes)
	setDefBefore = config.NewEnum("autoupdate.default.before", BeforeNone, []string{BeforeNone, BeforeSnapshot, BeforeBackup, BeforeBoth},
		config.Desc("Updates: before updating", "What to save before an update deploys: a volume snapshot, a backup, both, or nothing."), defaultScopes)
	setDefWindow = config.NewString("autoupdate.default.window", "",
		config.Desc("Updates: maintenance window", "Cron expression (UTC) for when the window opens, e.g. 0 3 * * 0 for Sundays at 03:00. Automatic updates deploy only inside it. Empty: any time."), defaultScopes)
	setDefWindowLength = config.NewDuration("autoupdate.default.window_length", 2*time.Hour,
		config.Desc("Updates: window length", "How long the maintenance window stays open after it opens."), config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), defaultScopes)
	setDefSkip = config.NewString("autoupdate.default.skip", "",
		config.Desc("Updates: skip list", "Versions never applied automatically, comma separated; globs work (2.*, *-rc*)."), defaultScopes)
	setDBMajor = config.NewBool("autoupdate.database_major_auto", false,
		config.Desc("Apply database major versions automatically", "Off: an automatic update that changes a database's major version (Postgres 17 → 18) is staged for review instead, because its data usually needs a dump and restore."), defaultScopes)
	setTagsMax = config.NewInt("autoupdate.tags_max", 5000,
		config.Desc("Tags read per check", "Most tags read from a registry per check (pages of 1000). Raise it for repositories with very many tags."), config.Range(100, 1_000_000), config.IsAdvanced())
	setPrepareTimeout = config.NewDuration("autoupdate.prepare_timeout", time.Hour,
		config.Desc("Backup-before-update timeout", "An update whose backup has not finished after this is given up (the version is not skipped; the next check tries again)."),
		config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.IsAdvanced())
)

// What to save before an update.
const (
	BeforeNone     = "none"
	BeforeSnapshot = "snapshot"
	BeforeBackup   = "backup"
	BeforeBoth     = "both"
)

// ModeDefault in a service setting means "the project default".
const ModeDefault = "default"

// Settings are a service's update settings as stored in its config
// (core/api's Updates group); empty or "default" values inherit.
type Settings struct {
	Mode         string  `json:"imageUpdates"`
	Source       string  `json:"imageUpdateSource"`
	Track        string  `json:"imageUpdateTrack"`
	Pattern      string  `json:"imageUpdatePattern"`
	Schedule     string  `json:"imageUpdateSchedule"`
	Window       string  `json:"imageUpdateWindow"`
	WindowLength float64 `json:"imageUpdateWindowLength"` // minutes; 0 = default
	Before       string  `json:"imageUpdateBefore"`
	Soak         float64 `json:"imageUpdateSoak"` // seconds; 0 = autoupdate.soak
	Rollback     *bool   `json:"imageUpdateRollback"`
	Restore      bool    `json:"imageUpdateRestore"`
	Skip         string  `json:"imageUpdateSkip"`
}

func inherit(v string, s config.StringSetting, cfg *config.Resolver, ch config.Chain) string {
	if v = strings.TrimSpace(v); v == "" || v == ModeDefault {
		return s.Get(cfg, ch)
	}
	return v
}

// Policy resolves the settings against the defaults of chain.
func (s Settings) Policy(cfg *config.Resolver, ch config.Chain) Policy {
	p := Policy{
		Mode:         inherit(s.Mode, setDefMode, cfg, ch),
		Source:       strings.TrimSpace(s.Source),
		Track:        inherit(s.Track, setDefTrack, cfg, ch),
		Pattern:      strings.TrimSpace(s.Pattern),
		Schedule:     strings.TrimSpace(s.Schedule),
		Window:       inherit(s.Window, setDefWindow, cfg, ch),
		Before:       inherit(s.Before, setDefBefore, cfg, ch),
		Soak:         time.Duration(s.Soak * float64(time.Second)),
		Rollback:     s.Rollback == nil || *s.Rollback,
		Restore:      s.Restore,
		Skip:         splitList(s.Skip + "," + setDefSkip.Get(cfg, ch)),
		WindowLength: setDefWindowLength.Get(cfg, ch),
		DBMajor:      setDBMajor.Get(cfg, ch),
	}
	if s.WindowLength > 0 {
		p.WindowLength = time.Duration(s.WindowLength * float64(time.Minute))
	}
	if p.Soak == 0 {
		p.Soak = setSoak.Get(cfg, ch)
	}
	return p
}

func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// windowState says whether now is inside the maintenance window (an empty
// window is always open) and, when not, when it next opens.
func windowState(expr string, length time.Duration, now time.Time) (open bool, next time.Time, err error) {
	if expr == "" {
		return true, time.Time{}, nil
	}
	sch, err := cron.ParseStandard(expr)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("the maintenance window %q is not a cron expression (%v): fix imageUpdateWindow or autoupdate.default.window, e.g. 0 3 * * 0", expr, err)
	}
	now = now.UTC()
	// The first opening after now-length is at or before now exactly when a window is open.
	if start := sch.Next(now.Add(-length)); !start.After(now) {
		return true, start, nil
	}
	return false, sch.Next(now), nil
}
