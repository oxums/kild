package issues

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings of errors that SDKs send (D384), and of source maps. Whether a service takes them is
// not here: it belongs to the service's key (core/api/ops_issues_ingest.go).
var (
	sdkSection = config.GroupOf("Errors from SDKs")
	mapSection = config.GroupOf("Source maps")

	SetSDKURL = config.NewString("issues.sdk.url", "", inst, sdkSection,
		config.Desc("Address for SDKs", "The address of this Kild that apps and browsers send errors to, such as https://kild.example.com. Empty: server.public_url. Set it when your services reach Kild under another address than you do."))
	SetSDKRate = config.NewInt("issues.sdk.rate", 20, inst, sdkSection, config.Range(1, 10_000), config.UnitOf("/s"),
		config.Desc("Errors per second and service", "What SDKs of one service may send. Past it they are told to wait, which they do. Large ones count more. Errors in the logs are counted apart and never have to wait."))
	SetSDKBurst = config.NewInt("issues.sdk.burst", 200, inst, sdkSection, config.IsAdvanced(), config.Range(1, 100_000),
		config.Desc("Errors at once per service", "How many may come at once before issues.sdk.rate counts."))
	SetSDKAddressRate = config.NewInt("issues.sdk.address_rate", 5, inst, sdkSection, config.Range(1, 10_000), config.UnitOf("/s"),
		config.Desc("Errors per second and visitor", "What one internet address may send. Private addresses, where your own services are, have only the limit per service."))
	SetSDKAddressBurst = config.NewInt("issues.sdk.address_burst", 50, inst, sdkSection, config.IsAdvanced(), config.Range(1, 100_000),
		config.Desc("Errors at once per visitor", "How many may come at once before issues.sdk.address_rate counts."))
	SetSDKAddresses = config.NewInt("issues.sdk.addresses.max", 50_000, inst, sdkSection, config.IsAdvanced(), config.Range(100, 10_000_000),
		config.Desc("Visitors counted apart", "How many addresses have a limit of their own at the same time. Past it, new ones share one."))
	SetSDKBody = config.NewInt("issues.sdk.max_body", 1<<20, inst, sdkSection, config.IsAdvanced(), config.Range(16<<10, 64<<20), config.UnitOf("bytes"),
		config.Desc("Largest request", "The most an SDK may send in one request, as it is sent."))
	SetSDKUnpacked = config.NewInt("issues.sdk.max_unpacked", 10<<20, inst, sdkSection, config.IsAdvanced(), config.Range(64<<10, 256<<20), config.UnitOf("bytes"),
		config.Desc("Largest request unpacked", "The most one request may be once it is unpacked. Kild stops unpacking there."))
	SetSDKEvent = config.NewInt("issues.sdk.max_event", 1<<20, inst, sdkSection, config.IsAdvanced(), config.Range(16<<10, 64<<20), config.UnitOf("bytes"),
		config.Desc("Largest error", "The most one error may be with everything it brings."))
	SetSDKParallel = config.NewInt("issues.sdk.parallel", 64, inst, sdkSection, config.IsAdvanced(), config.Range(4, 10_000),
		config.Desc("Requests at the same time", "How many requests of SDKs are read at the same time. One service has at most a quarter of them."))
	SetSDKReadTimeout = config.NewDuration("issues.sdk.read_timeout", 10*time.Second, inst, sdkSection, config.IsAdvanced(), config.Range(500, 300_000), config.UnitOf("ms"),
		config.Desc("Time to send a request", "A request that takes longer to arrive is ended."))
	SetSDKUnwanted = config.NewDuration("issues.sdk.unwanted", time.Hour, inst, sdkSection, config.IsAdvanced(), config.Range(60_000, 7*24*3_600_000), config.UnitOf("ms"),
		config.Desc("Tell SDKs to send errors only, for", "Kild keeps only errors. SDKs that also send traces, sessions or replays are told to stop that for this long, each time they ask."))
	SetSDKOverlap = config.NewDuration("issues.sdk.key_overlap", 7*24*time.Hour, inst, sdkSection, config.Range(0, 365*24*3_600_000), config.UnitOf("ms"),
		config.Desc("Old key works for", "After you renew a service's key the one before it still works this long, so that pages people have open and services not deployed again lose no errors. 0: not at all."))
	SetSDKQueue = config.NewInt("issues.sdk.queue.max", 2000, inst, sdkSection, config.IsAdvanced(), config.Range(10, 1_000_000),
		config.Desc("Errors waiting", "How many errors of SDKs may wait to be read. One service has at most a quarter of them. Past it SDKs are told to wait. The logs have a queue of their own."))
	SetSDKQueueBytes = config.NewInt("issues.sdk.queue.max_bytes", 32<<20, inst, sdkSection, config.IsAdvanced(), config.Range(1<<20, 1<<30), config.UnitOf("bytes"),
		config.Desc("Memory for errors waiting", "The same limit in bytes."))
	SetSDKMax = config.NewInt("issues.sdk.max", 2000, inst, sdkSection, config.IsAdvanced(), config.Range(10, 1_000_000),
		config.Desc("Errors from SDKs per project", "The most entries a project keeps that only SDKs reported. Past it the oldest of them go, never one from the logs. Counts within issues.max."))
	SetSDKShare = config.NewInt("issues.sdk.max_share", 50, inst, sdkSection, config.IsAdvanced(), config.Range(1, 100), config.UnitOf("%"),
		config.Desc("Share of the file", "When a project's file of errors is this full (of projdb.file.max_bytes), errors of SDKs are only counted, so that those from the logs always have room."))
	SetSDKBreadcrumbs = config.NewInt("issues.sdk.breadcrumbs", 30, inst, sdkSection, config.Range(0, 100),
		config.Desc("What happened before", "How many clicks, requests and messages before an error are kept with it. Addresses lose what is behind the question mark, and secrets are masked. 0: none."))
	SetSDKDetails = config.NewInt("issues.sdk.details.max_bytes", 48<<10, inst, sdkSection, config.IsAdvanced(), config.Range(4<<10, 1<<20), config.UnitOf("bytes"),
		config.Desc("Details per occurrence", "The most the stack trace, its code and what happened before may take up. The code goes first, then what happened before."))
	SetSDKAge = config.NewDuration("issues.sdk.max_age", 24*time.Hour, inst, sdkSection, config.IsAdvanced(), config.Range(60_000, 90*24*3_600_000), config.UnitOf("ms"),
		config.Desc("Oldest error", "The sender says when an error happened: a phone may have been offline. One that says it is older than this counts as of now."))
	SetSDKSame = config.NewDuration("issues.sdk.same_within", 2*time.Second, inst, sdkSection, config.IsAdvanced(), config.Range(0, 60_000), config.UnitOf("ms"),
		config.Desc("Logged and sent", "An error that a service prints and also sends counts once when both are this close in time. 0: both count."))
	SetSDKSettle = config.NewDuration("issues.sdk.settle", 10*time.Minute, inst, sdkSection, config.IsAdvanced(), config.Range(0, 7*24*3_600_000), config.UnitOf("ms"),
		config.Desc("Old pages after a deploy", "For this long after a deployment went live, an error that does not say which one it is from may be of the one before, and opens no resolved error again."))

	SetMaps = config.NewBool("issues.sourcemaps", true, config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), mapSection,
		config.Desc("Read source maps", "For services that take errors from SDKs: keep the source maps of each deployment and show errors in browsers with the original file, line and code. Visitors never get them."))
	SetMapPaths = config.NewString("issues.sourcemaps.paths", ".next/static, .output/public, .svelte-kit/output/client, build/client, dist, build, out, public", config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject), mapSection,
		config.Desc("Folders with files for browsers", "Where in a service's image source maps are looked for, separated by commas: the output folders of Next.js, Nuxt, SvelteKit, React Router, Vite and Astro. Folders of dependencies are left out."))
	SetMapBytes = config.NewInt("issues.sourcemaps.max_bytes", 50<<20, inst, mapSection, config.Range(1<<20, 10<<30), config.UnitOf("bytes"),
		config.Desc("Source maps per deployment", "The most all source maps of one deployment may have together. The rest is left out, and the error says so."))
	SetMapFileBytes = config.NewInt("issues.sourcemaps.max_file_bytes", 20<<20, inst, mapSection, config.IsAdvanced(), config.Range(1<<20, 256<<20), config.UnitOf("bytes"),
		config.Desc("Largest source map", "One larger than this is left out. Reading one takes up to three times its size in memory, for a moment."))
	SetMapFiles = config.NewInt("issues.sourcemaps.max_files", 5000, inst, mapSection, config.IsAdvanced(), config.Range(10, 1_000_000),
		config.Desc("Files per deployment", "How many scripts and source maps of one deployment are looked at."))
	SetMapSegments = config.NewInt("issues.sourcemaps.max_segments", 5_000_000, inst, mapSection, config.IsAdvanced(), config.Range(10_000, 100_000_000),
		config.Desc("Longest source map", "How many places of a source map are read before Kild gives up on it."))
	SetMapReads = config.NewInt("issues.sourcemaps.reads", 60, inst, mapSection, config.IsAdvanced(), config.Range(1, 10_000), config.UnitOf("/min"),
		config.Desc("Source maps read per minute", "How many a service's errors may make Kild read. The same place again costs nothing."))
	SetMapKeep = config.NewInt("issues.sourcemaps.keep", 10, inst, mapSection, config.Range(1, 1000), config.UnitOf("deployments"),
		config.Desc("Keep source maps of", "The newest deployments of a service whose source maps are kept, for pages that people opened before the last deploy."))
	SetMapWait = config.NewDuration("issues.sourcemaps.wait", time.Minute, inst, mapSection, config.IsAdvanced(), config.Range(0, 600_000), config.UnitOf("ms"),
		config.Desc("Wait for source maps", "Errors that arrive while a new deployment's source maps are still being read wait at most this long for them."))
	SetMapTimeout = config.NewDuration("issues.sourcemaps.read_timeout", 5*time.Minute, inst, mapSection, config.IsAdvanced(), config.Range(10_000, 3_600_000), config.UnitOf("ms"),
		config.Desc("Time to read an image", "How long looking for source maps in a service's image may take."))
	SetMapUploadTimeout = config.NewDuration("issues.sourcemaps.upload_timeout", 5*time.Minute, inst, mapSection, config.IsAdvanced(), config.Range(1000, 3_600_000), config.UnitOf("ms"),
		config.Desc("Time to upload a source map", "An upload that takes longer is ended, so that others get their turn."))
	SetMapParallel = config.NewInt("issues.sourcemaps.parallel", 2, inst, mapSection, config.IsAdvanced(), config.Range(1, 32),
		config.Desc("Images read at the same time", "How many deployments source maps are looked for in at the same time, one of each project. Each may take up to 300 MB of memory for a moment."))
	SetMapContext = config.NewInt("issues.sourcemaps.context", 3, inst, mapSection, config.Range(0, 20), config.UnitOf("lines"),
		config.Desc("Code around an error", "How many lines of code before and after the one that failed are kept with an occurrence, for your own code."))
)
