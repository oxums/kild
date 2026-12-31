package config

import "time"

// The time line of an environment's history (web/src/envs/travel, D379). When
// points are taken and how long they stay are the server's own settings, with
// core/timetravel. After changing this file run `bun run gen:settings` in web/.

var (
	UITravelPicks   = NewString("ui.travel.quick_picks", "deploy, 1h, 1d", ui(Desc("Quick picks for going back", "Moments offered under the time line of an environment's history, separated by commas: deploy (right before the last deployment), or how long ago (m, h, d, w)."))...)
	UITravelUndoBar = NewBool("ui.travel.undo_bar", true, ui(Desc("Undo on the canvas", "After an environment went back in time, a small bar on its canvas offers the undo for as long as there is one."))...)
	UITravelNews    = NewDuration("ui.travel.news_for", 24*time.Hour, ui(Desc("News on the canvas", "How long the bar on the canvas tells that a copy is ready, or that going back did not work, until somebody closes it."), Range(0, 604_800_000), StepOf(3_600_000), UnitOf("ms"), IsAdvanced())...)
	UITravelSnap    = NewInt("ui.travel.snap", 8, ui(Desc("Snap to points", "How close to a point in time the playhead snaps to it. Hold Alt, Ctrl or ⌘ to move it freely."), Range(0, 40), UnitOf("px"), IsAdvanced())...)
	UITravelCluster = NewInt("ui.travel.cluster", 11, ui(Desc("Join close points", "Points nearer to each other than this on the time line are drawn as one, with their number. A click on it zooms in."), Range(4, 60), UnitOf("px"), IsAdvanced())...)
)
