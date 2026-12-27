// Package scan is image vulnerability scanning (P3b, D203): after a build or
// before an image deploys, a bill of materials (SBOM) is made once per image
// digest and platform, matched against a vulnerability database, kept as a
// report, re-matched daily against a fresh database without rescanning the
// image, and judged by each project's policy (ignore, warn, or block at or
// above a severity) through the deploy gate.
//
// Designs followed (docs/30-p3b-build.md "scan", re-checked 2026-12-20):
//   - Grype matching a stored SBOM (`grype sbom:<file>`) so the daily
//     re-check never pulls the image again; Syft makes the SBOM (syft-json is
//     Grype's first-choice input). https://github.com/anchore/grype,
//     https://oss.anchore.com/docs/guides/vulnerability/scan-targets/
//   - Grype's own database update is not an atomic swap (curator.go: RemoveAll
//     then Rename), so Kild updates into a fresh directory and switches a
//     pointer file by rename: a cut or corrupt download keeps the old one.
//   - Harbor's scan results (one row per image: worst severity, counts,
//     fixable count, queued and scanning states), AWS Inspector's "fix
//     available" filter, Dependabot's dismissal with a reason (here an ignore
//     needs a reason and an expiry), Docker Scout's per-image view.
//   - A scan that could not run is never shown as clean: states unavailable,
//     skipped, failed and empty ("nothing to scan") are distinct from done.
package scan

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

const group = "Image scanning"

var projectScoped = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject)

var (
	SetEnabled = config.NewBool("scan.enabled", false, config.GroupOf(group),
		config.Desc("Scan images", "Make a bill of materials and match it against a vulnerability database for every image that deploys. "+
			"Turning it on downloads Syft, Grype and Grype's database (about 300 MB to download, 3.5 GB on disk) unless they are already there."))
	SetPolicy = config.NewEnum("scan.policy", PolicyWarn, []string{PolicyIgnore, PolicyWarn, PolicyBlock}, projectScoped, config.GroupOf(group),
		config.Desc("Policy", "What findings at or above scan.policy.severity do: ignore (shown only), warn (a shield on the service and a warning in the deploy log) "+
			"or block (the deployment waits for its scan and fails when the image has such findings; rollbacks are never blocked)."))
	SetSeverity = config.NewEnum("scan.policy.severity", SevHigh, []string{SevCritical, SevHigh, SevMedium, SevLow}, projectScoped, config.GroupOf(group),
		config.Desc("Policy severity", "The lowest severity the policy acts on."))
	SetConcurrency = config.NewInt("scan.concurrency", 1, config.GroupOf(group), config.Range(1, 16),
		config.Desc("Scans at a time", "Image scans running at once on this server. Each one reads the whole image and can use up to scan.memory.max."))
	SetTimeout = config.NewDuration("scan.timeout", 10*time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(10_000, 6*3_600_000),
		config.Desc("Scan time limit", "A scan (bill of materials and match together) taking longer is stopped and shown as skipped, naming this setting."))
	SetMemory = config.NewInt("scan.memory.max", 1<<30, config.GroupOf(group), config.UnitOf("bytes"), config.Range(64<<20, 1<<40),
		config.Desc("Scan memory limit", "Memory a scanner process may use (its own, not the database file it maps). Over it, the scan is stopped and shown as skipped, naming this setting."))
	SetImageMax = config.NewInt("scan.image.max_bytes", 10<<30, config.GroupOf(group), config.UnitOf("bytes"), config.Range(1<<20, 1<<44),
		config.Desc("Largest image scanned", "Images bigger than this (compressed layers of the deployed platform) are skipped, naming this setting."))
	SetMaxFindings = config.NewInt("scan.report.max_findings", 2000, config.GroupOf(group), config.Range(10, 1_000_000), config.IsAdvanced(),
		config.Desc("Findings kept per report", "Rows kept per image report, most severe first. Counts are always exact; the report says when rows were cut."))
	SetDBInterval = config.NewDuration("scan.db.interval", 24*time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(3_600_000, 30*24*3_600_000),
		config.Desc("Database refresh", "How often the vulnerability database is refreshed and every image in use is matched against it again (without scanning the image again)."))
	SetDBMaxAge = config.NewDuration("scan.db.max_age_warn", 7*24*time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(3_600_000, 365*24*3_600_000),
		config.Desc("Database age warning", "Reports say the database is stale when it was built longer ago than this (offline servers keep using the last one)."))
	SetDBURL = config.NewString("scan.db.url", "", config.GroupOf(group), config.IsAdvanced(),
		config.Desc("Database address", "Where Grype's database listing is fetched from. Empty: Anchore's (https://grype.anchore.io/databases). "+
			"Air-gapped servers: a mirror of that directory, or a URL ending in latest.json."))
	SetDBSpace = config.NewInt("scan.db.space_needed", 4<<30, config.GroupOf(group), config.UnitOf("bytes"), config.Range(64<<20, 1<<40), config.IsAdvanced(),
		config.Desc("Space a database update needs", "Free disk an update needs next to the current database (the new one is about 3.3 GB unpacked). Below it, the update is skipped and says so."))
	SetDBDownloadTimeout = config.NewDuration("scan.db.download_timeout", 30*time.Minute, config.GroupOf(group), config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Database download limit", "How long the database download (about 250 MB) may take."))
	SetGateTimeout = config.NewDuration("scan.gate.timeout", 10*time.Minute, projectScoped, config.GroupOf(group), config.UnitOf("ms"), config.Range(10_000, 24*3_600_000),
		config.Desc("Block: longest wait for a scan", "With policy block, how long a deployment waits for its image's scan before scan.gate.on_timeout applies."))
	SetGateOnTimeout = config.NewEnum("scan.gate.on_timeout", "allow", []string{"allow", "block"}, projectScoped, config.GroupOf(group),
		config.Desc("Block: when the scan takes too long", "allow: the deployment goes on with a warning. block: it fails, saying so."))
	SetRetention = config.NewDuration("scan.retention", 30*24*time.Hour, config.GroupOf(group), config.UnitOf("ms"), config.Range(3_600_000, 3650*24*3_600_000), config.IsAdvanced(),
		config.Desc("Unused reports kept", "Reports and bills of materials of images no deployment uses any more are deleted after this."))
)

// The scan.enabled switch is listed with the platform flags (D100).
var _ = flags.Adopt(SetEnabled, flags.Beta)

// Policies.
const (
	PolicyIgnore = "ignore"
	PolicyWarn   = "warn"
	PolicyBlock  = "block"
)

// Severities, most severe first (Grype's names, lower case).
const (
	SevCritical   = "critical"
	SevHigh       = "high"
	SevMedium     = "medium"
	SevLow        = "low"
	SevNegligible = "negligible"
	SevUnknown    = "unknown"
)

// Severities lists every severity, most severe first.
var Severities = []string{SevCritical, SevHigh, SevMedium, SevLow, SevNegligible, SevUnknown}

// Rank orders severities: 0 is critical; unknown words rank as unknown.
func Rank(sev string) int {
	if i := slices.Index(Severities, strings.ToLower(sev)); i >= 0 {
		return i
	}
	return len(Severities) - 1
}

// AtLeast reports whether sev is at or above min.
func AtLeast(sev, min string) bool { return Rank(sev) <= Rank(min) && Rank(sev) < Rank(SevNegligible) }

// State is where an image's scan is.
type State string

const (
	StateQueued      State = "queued"
	StateScanning    State = "scanning"
	StateDone        State = "done"        // matched; Counts are exact
	StateEmpty       State = "empty"       // no package database in the image (scratch, a static binary): nothing to scan, not clean
	StateUnavailable State = "unavailable" // the scanner or its database is missing, or scanning is off
	StateSkipped     State = "skipped"     // over a limit (size, time, memory): Problem names the setting
	StateFailed      State = "failed"
)

// Problem is why a scan did not give a result: what happened, why, the fix.
type Problem struct {
	What    string `json:"what"`
	Why     string `json:"why,omitempty"`
	Fix     string `json:"fix,omitempty" doc:"The exact command or setting that fixes it."`
	Setting string `json:"setting,omitempty" doc:"The config entry to raise, when a limit stopped it."`
}

func (p *Problem) Error() string {
	s := p.What
	if p.Why != "" {
		s += ": " + p.Why
	}
	if p.Fix != "" {
		s += ". Fix: " + p.Fix
	}
	return s
}

// Problem makes the API answer 422 with what, why and the fix.
func (p *Problem) Problem() (int, string, string, string) {
	d := p.Why
	if p.Fix != "" {
		d = strings.TrimPrefix(d+". Fix: "+p.Fix, ". ")
	}
	title := p.What
	if title != "" {
		title = strings.ToUpper(title[:1]) + title[1:]
	}
	return 422, "scan", title, d
}

// AsProblem returns err's Problem, or one built from its text.
func AsProblem(err error) *Problem {
	var p *Problem
	if errors.As(err, &p) {
		return p
	}
	return &Problem{What: "the scan failed", Why: err.Error(), Fix: "run it again from the deployment's Security section (kild scan run <deployment>); if it keeps failing, see the server log"}
}

// Finding is one vulnerability matched in one package.
type Finding struct {
	ID       string   `json:"id" doc:"CVE, GHSA or distribution advisory id."`
	Severity string   `json:"severity" enum:"critical,high,medium,low,negligible,unknown"`
	Package  string   `json:"package"`
	Version  string   `json:"version"`
	Type     string   `json:"type,omitempty" doc:"Package type: deb, apk, rpm, go-module, npm, python…"`
	FixedIn  []string `json:"fixedIn,omitempty" doc:"Versions that fix it; empty: no fix known."`
	FixState string   `json:"fixState,omitempty" enum:"fixed,not-fixed,wont-fix,unknown,"`
	URL      string   `json:"url,omitempty" doc:"The advisory."`
	Location string   `json:"location,omitempty" doc:"Where in the image the package was found."`
}

// Fixable reports whether a fixed version exists.
func (f Finding) Fixable() bool { return len(f.FixedIn) > 0 }

// Vuln is one vulnerability id's totals, kept for every id however many rows
// are cut, so counts after ignores stay exact.
type Vuln struct {
	Severity string `json:"s"`
	N        int    `json:"n"`
	Fixable  int    `json:"f"`
}

// Counts are findings per severity.
type Counts struct {
	Critical   int `json:"critical"`
	High       int `json:"high"`
	Medium     int `json:"medium"`
	Low        int `json:"low"`
	Negligible int `json:"negligible"`
	Unknown    int `json:"unknown"`
	Fixable    int `json:"fixable" doc:"Findings with a fixed version."`
	Total      int `json:"total"`
}

func (c *Counts) add(sev string, n, fixable int) {
	switch strings.ToLower(sev) {
	case SevCritical:
		c.Critical += n
	case SevHigh:
		c.High += n
	case SevMedium:
		c.Medium += n
	case SevLow:
		c.Low += n
	case SevNegligible:
		c.Negligible += n
	default:
		c.Unknown += n
	}
	c.Fixable += fixable
	c.Total += n
}

// AtOrAbove counts findings at or above min.
func (c Counts) AtOrAbove(min string) int {
	n := 0
	for i, v := range []int{c.Critical, c.High, c.Medium, c.Low} {
		if i <= Rank(min) {
			n += v
		}
	}
	return n
}

// Report is one image's scan (record scan.report, id: digest and platform).
type Report struct {
	ID        string          `json:"id" doc:"<digest>|<os>/<arch>."`
	Digest    string          `json:"digest"`
	Platform  string          `json:"platform" doc:"The platform scanned: the one that deploys (linux/amd64…)."`
	Image     string          `json:"image" doc:"The reference it was first scanned as."`
	State     State           `json:"state" enum:"queued,scanning,done,empty,unavailable,skipped,failed"`
	Problem   *Problem        `json:"problem,omitempty"`
	Counts    Counts          `json:"counts" doc:"Every finding, exact, before ignores."`
	Findings  []Finding       `json:"findings" doc:"Most severe first, at most scan.report.max_findings."`
	Truncated bool            `json:"truncated" doc:"Rows were cut: counts still cover every finding."`
	Vulns     map[string]Vuln `json:"vulns,omitempty" doc:"Totals per vulnerability id, for counts after ignores."`
	Packages  int             `json:"packages" doc:"Packages in the bill of materials."`
	Scanner   string          `json:"scanner,omitempty" doc:"Tool versions: syft 1.58.0, grype 0.124.0."`
	DBBuilt   time.Time       `json:"dbBuilt,omitzero" doc:"When the vulnerability database it was matched against was built."`
	New       []string        `json:"new,omitempty" doc:"Ids first seen at the last match (the daily re-check)."`
	Envs      []string        `json:"envs,omitempty" doc:"Environments that ran this image (live updates go there)."`
	QueuedAt  time.Time       `json:"queuedAt,omitzero"`
	ScannedAt time.Time       `json:"scannedAt,omitzero" doc:"When the bill of materials was made."`
	MatchedAt time.Time       `json:"matchedAt,omitzero" doc:"When it was last matched against the database."`
}

// ReportID is the record id of a digest's report for platform.
func ReportID(digest, platform string) string { return digest + "|" + platform }

// Finished reports whether the scan will not change without a new run.
func (r *Report) Finished() bool { return r.State != StateQueued && r.State != StateScanning }

// Image is what to scan: where Syft reads it from and what it is.
type Image struct {
	Ref      string // what Syft reads, digest-pinned (registry:<this>)
	Digest   string
	Platform string // os/arch
	Size     int64  // compressed layer bytes of that platform; 0: unknown
	Insecure bool   // the registry speaks plain HTTP (the embedded one)
	Username string `json:"-"` // basic auth for Ref's registry (registry.auth.* of the embedded one); never logged nor stored: Options.Login
	Password string `json:"-"`
}

// Scanner makes bills of materials and matches them. Implementations are
// safe for concurrent use; the Service limits how many run at once.
type Scanner interface {
	// SBOM writes img's bill of materials (syft-json) to out.
	SBOM(ctx context.Context, img Image, out string) error
	// Match matches a stored bill of materials against the current database.
	Match(ctx context.Context, sbom string) (*Match, error)
	// UpdateDB refreshes the vulnerability database. A failed update keeps the old one.
	UpdateDB(ctx context.Context, progress func(Progress)) error
	// DB reports the database in use; ok false when there is none.
	DB() (built time.Time, ok bool)
	// Version names the tools: "syft 1.58.0, grype 0.124.0".
	Version() string
}

// Match is a matcher's result.
type Match struct {
	Findings []Finding
	Packages int // packages in the bill of materials
	DBBuilt  time.Time
	Scanner  string
}

// ErrUnavailable means the scanner or its database is not installed.
var ErrUnavailable = errors.New("the scanner is not installed")
