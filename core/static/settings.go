package static

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

// Flag turns static sites on or off (features.static, D208).
var Flag = flags.Define("static", true, flags.Beta, "Static sites",
	"Static site resources: content-addressed file sets served by kild static-serve, with instant rollback, _redirects and _headers.")

const group = "Static sites"

var scoped = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)

// Limits and behaviour (docs/30-p3b-build.md, static).
var (
	SetFilesMax = config.NewInt("static.files.max", 20_000, scoped, config.Range(1, 1_000_000), config.GroupOf(group),
		config.Desc("Files per site", "The most files one deployment of a static site may have. Uploads and builds over it are refused before anything is sent, with the numbers."))
	SetFileMax = config.NewInt("static.file.max_bytes", 25<<20, scoped, config.UnitOf("B"), config.Range(1, 1<<34), config.GroupOf(group),
		config.Desc("Largest file", "The largest single file a static site may serve. Put larger media in a bucket."))
	SetSiteMax = config.NewInt("static.site.max_bytes", 1<<30, scoped, config.UnitOf("B"), config.Range(1, 1<<40), config.GroupOf(group),
		config.Desc("Site size", "The most bytes one deployment of a static site may hold, its files together."))
	SetRedirectsMax = config.NewInt("static.redirects.max", 2000, scoped, config.Range(1, 100_000), config.GroupOf(group),
		config.Desc("Redirect rules", "The most _redirects rules a site may have; later ones are dropped with a warning."))
	SetHeadersMax = config.NewInt("static.headers.max", 100, scoped, config.Range(1, 10_000), config.GroupOf(group),
		config.Desc("Header rules", "The most _headers path blocks a site may have; later ones are dropped with a warning."))
	SetKeep = config.NewInt("static.deployments.keep", 20, scoped, config.Range(1, 1000), config.GroupOf(group),
		config.Desc("Deployments kept", "How many recent deployments of each site keep their files, so they can be rolled back to at once. Older ones are cleaned up."))
	SetCompressMin = config.NewInt("static.compress.min_bytes", 1024, scoped, config.UnitOf("B"), config.Range(0, 1<<30), config.GroupOf(group),
		config.Desc("Compress from", "Text files at least this large get a gzip copy when a deployment is made (unless the site ships its own .gz or .br). 0: compress every text file."))
	SetCompressTypes = config.NewString("static.compress.types", "text/,application/javascript,application/json,application/xml,application/wasm,application/manifest+json,image/svg+xml,font/ttf,font/otf",
		scoped, config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Compressed types", "Comma-separated content type prefixes that get a gzip copy. Images, video and woff2 fonts are compressed already."))
	SetCacheAssets = config.NewDuration("static.cache.assets", 365*24*time.Hour, scoped, config.UnitOf("ms"), config.Range(0, 10*365*24*3600*1000), config.GroupOf(group),
		config.Desc("Hashed asset lifetime", "How long browsers keep files whose names carry a content hash (app.3f2a1b9c.js), marked immutable. Everything else is revalidated on each visit."))
	SetImmutableDirs = config.NewString("static.cache.immutable_dirs", "assets,_astro,_next/static,_app/immutable,static/js,static/css,static/media", scoped,
		config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Hashed asset folders", "Comma-separated folders (from the site root) whose files with a hash-like name part count as hashed, even when the hash has no digit."))
	SetDotfiles = config.NewEnum("static.dotfiles", "well-known", []string{"none", "well-known", "all"}, scoped, config.GroupOf(group),
		config.Desc("Dot files", "Which files whose path has a part starting with a dot are served: none, only those under .well-known (default), or all. The rest are left out of the deployment with a warning."))
	SetManifestsCache = config.NewInt("static.manifests.cache", 256, config.Range(1, 100_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Manifests in memory", "How many deployments' file lists kild static-serve keeps in memory. Each is a few hundred kilobytes for a large site."))
	SetServeAddr = config.NewString("static.serve.addr", "127.0.0.1:7391", config.GroupOf(group), config.IsAdvanced(), config.NeedsRestart(),
		config.Desc("Serve address", "Where kild static-serve listens. Routers send static sites' requests there, so it must be reachable from them (loopback for routers on this server)."))
	SetServeCheck = config.NewDuration("static.serve.check_interval", 5*time.Second, config.UnitOf("ms"), config.Range(500, 600_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Serve health check", "How often Kild checks that kild static-serve answers, and starts it again when it does not."))
	SetServeBackoff = config.NewDuration("static.serve.restart_backoff", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Restart backoff", "The longest wait between two starts of kild static-serve when it keeps exiting."))
	SetSweepEvery = config.NewDuration("static.sweep.interval", time.Hour, config.UnitOf("ms"), config.Range(60_000, 7*24*3600*1000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Cleanup interval", "How often files no kept deployment uses are removed."))
	SetSweepGrace = config.NewDuration("static.sweep.grace", 24*time.Hour, config.UnitOf("ms"), config.Range(60_000, 30*24*3600*1000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Cleanup grace", "A stored file younger than this is never removed, so uploads and builds in progress keep theirs."))
	SetUploadTTL = config.NewDuration("static.upload.ttl", 24*time.Hour, config.UnitOf("ms"), config.Range(60_000, 30*24*3600*1000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Upload lifetime", "How long an upload that was started but not committed can be resumed."))
	SetBuildImage = config.NewString("static.build.image", "node:22-bookworm-slim", config.GroupOf(group),
		config.Desc("Build image", "The image a static site's build command runs in. It needs a shell; corepack (pnpm, yarn) and npm come with the Node images."))
	SetPreviews = config.NewBool("static.previews.enabled", true, scoped, config.GroupOf(group),
		config.Desc("Deployment previews", "Every deployment of a static site gets its own address, https://<deployment>--<site>.<ui.forms.domains.base>, that always serves that deployment's files, so it can be checked before or after it goes live. Previews keep the site's access rules and tell search engines not to index them (X-Robots-Tag: noindex)."))
	SetPreviewMaxAge = config.NewDuration("static.previews.max_age", 30*24*time.Hour, scoped, config.UnitOf("ms"), config.Range(0, 3650*24*3600*1000), config.GroupOf(group),
		config.Desc("Preview lifetime", "Deployments older than this have no preview address any more (their files may still be kept for rollbacks). 0: as long as the files are kept (static.deployments.keep)."))
	SetPreviewHost = config.NewString("static.previews.host_pattern", "{deployment}--{site}", scoped, config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Preview host", "A preview's host, before .<ui.forms.domains.base>. {deployment} is the deployment's id without dep_, {site} the first label of the site's generated domain (else its name). Keep it one label so the base's wildcard DNS record and certificate cover it; {site} is shortened to fit 63 characters."))
	SetStatsTimeout = config.NewDuration("static.serve.stats_timeout", 2*time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Request count read timeout", "How long Kild waits for kild static-serve's request counts. They are read at most once per live metrics tick and per telemetry store interval."))
	SetBuildRead = config.NewDuration("static.build.read_timeout", 5*time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Reading the build output", "How long copying a static site's built files out of the build image may take (the build itself is bound by deploy.build.timeout)."))
)

// Limits are the sizes a deployment must stay within.
type Limits struct {
	Files     int   `json:"files" doc:"static.files.max"`
	FileBytes int64 `json:"fileBytes" doc:"static.file.max_bytes"`
	SiteBytes int64 `json:"siteBytes" doc:"static.site.max_bytes"`
}

// LimitsOf reads the limits under chain.
func LimitsOf(r *config.Resolver, chain config.Chain) Limits {
	return Limits{Files: SetFilesMax.Get(r, chain), FileBytes: int64(SetFileMax.Get(r, chain)), SiteBytes: int64(SetSiteMax.Get(r, chain))}
}
