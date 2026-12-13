package config

import "time"

// Bucket node, panel and object browser, and volume snapshots (web/src/buckets).
// The server's bucket settings live with core/s3gw. After changing this file
// run `bun run gen:settings` in web/.

var (
	UIBucketsPageSize       = NewInt("ui.buckets.page_size", 500, ui(Desc("Objects per page", "Objects the object browser lists at a time; scrolling to the end loads the next page."), Range(50, 1000))...)
	UIBucketsUploads        = NewInt("ui.buckets.upload_concurrency", 4, ui(Desc("Parallel uploads", "How many files the object browser uploads at the same time."), Range(1, 16))...)
	UIBucketsPreviewMax     = NewInt("ui.buckets.preview_max_bytes", 10<<20, ui(Desc("Largest preview", "Largest object the browser previews inline (images, text, JSON, video); bigger ones offer a download."), Range(0, 1<<30), UnitOf("bytes"))...)
	UIBucketsFilterDebounce = NewDuration("ui.buckets.filter_debounce", 120*time.Millisecond, ui(Desc("Object filter delay", "How long the object filter waits after you stop typing before it filters."), Range(0, 2000), UnitOf("ms"), IsAdvanced())...)
	UIBucketsTypedDelete    = NewInt("ui.buckets.typed_delete_threshold", 25, ui(Desc("Typed confirmation above", "Deleting more objects than this at once, or any folder, asks you to type the bucket name."), Range(1, 100000))...)
	UIBucketsPresignExpiry  = NewString("ui.buckets.presign_expiries", "15m, 1h, 1d, 7d", ui(Desc("Presigned link lifetimes", "Lifetimes offered by Copy presigned link, comma-separated (s, m, h, d). The gateway caps them at s3.gateway.presign.max_expiry."))...)
	UIBucketsRowHeight      = NewInt("ui.buckets.row_height", 34, ui(Desc("Object row height", "Height of one row in the object browser."), Range(24, 64), UnitOf("px"), IsAdvanced())...)
	UIBucketsUsageWarn      = NewFloat("ui.buckets.usage_warn", 0.9, ui(Desc("Usage warning at", "Usage bars turn red above this share of a bucket's max size (0–1)."), Range(0.1, 1), StepOf(0.05))...)
	UIBucketsUsageRefresh   = NewDuration("ui.buckets.usage_refresh", 30*time.Second, ui(Desc("Bucket usage refresh", "How often bucket usage in the panel refreshes while shown; 0 means only when opened. The canvas graphs are live."), Range(0, 600000), UnitOf("ms"), IsAdvanced())...)
	UIColorStorage          = NewColor("ui.color.storage", "#a372f6", ui(Desc("Stored data", "Total data stored, on bucket cards and charts."))...)
	UISnapshotsUndo         = NewDuration("ui.snapshots.undo_window", 6*time.Second, ui(Desc("Snapshot undo window", "How long the toast after Take snapshot offers Undo, which deletes the snapshot again."), Range(0, 60000), UnitOf("ms"))...)
)
