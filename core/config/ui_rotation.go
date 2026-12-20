package config

// Secret rotation in the web app (web/src/rotation, D205). The server's own
// settings live in core/rotation. After changing this file run
// `bun run gen:settings` in web/.

var UIRotationIntervals = NewString("ui.rotation.interval_presets", "30,60,90,180,365", ui(Desc("Rotation intervals", "The schedules the Schedule rotation dialog offers, in days, comma-separated; Custom takes any other count."))...)
