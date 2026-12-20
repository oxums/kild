package static

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings for the static site screens (web/src/static, D208): the browser
// upload, the Deployments and Files tabs. The server never reads these. After
// changing this file run `bun run gen:settings` in web/.

func ui(o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser), config.GroupOf(group)}, o...)
}

var (
	_ = config.NewInt("ui.static.upload.concurrency", 6, ui(
		config.Desc("Parallel file uploads", "How many files of a site the browser sends at once when you drop a folder. Lower it on a slow or shared connection."),
		config.Range(1, 32))...)
	_ = config.NewInt("ui.static.upload.retries", 4, ui(
		config.Desc("Upload retries", "How many times one file is sent again after a network error or a server hiccup before the upload stops. A stopped upload resumes from where it was: drop the same folder again."),
		config.Range(0, 20), config.IsAdvanced())...)
	_ = config.NewDuration("ui.static.upload.backoff", 500*time.Millisecond, ui(
		config.Desc("Retry wait", "The first wait before a file is sent again; each further retry waits twice as long, up to the longest retry wait."),
		config.Range(50, 60_000), config.StepOf(50), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.static.upload.backoff_max", 10*time.Second, ui(
		config.Desc("Longest retry wait", "The longest wait between two tries of one file."),
		config.Range(100, 600_000), config.StepOf(100), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewInt("ui.static.hash.concurrency", 4, ui(
		config.Desc("Files hashed at once", "How many files the browser reads and fingerprints (SHA-256) at a time before an upload. Higher is faster on large folders and uses more memory."),
		config.Range(1, 32), config.IsAdvanced())...)
	_ = config.NewDuration("ui.static.time_refresh", 30*time.Second, ui(
		config.Desc("Deployment times refresh", "How often relative times on a site's Deployments tab (5m ago) are brought up to date."),
		config.Range(1000, 600_000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewBool("ui.static.rules_open", true, ui(
		config.Desc("Show redirect and header rules", "A site's Deployments tab lists the live deployment's _redirects and _headers rules under the deployments. Toggling the section in the tab remembers your choice here."))...)
	_ = config.NewInt("ui.static.files.row_height", 30, ui(
		config.Desc("Site file row height", "Height of one row in a static site's Files tab."),
		config.Range(22, 48), config.UnitOf("px"), config.IsAdvanced())...)
)
