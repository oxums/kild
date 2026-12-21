package deploy

// Blue-green and canary releases (D196, docs/30-p3b-build.md "release").
//
// A release is a split between two deployments of one service in the route
// (HttpRoute.split): the router picks the group by its share first and an
// endpoint of it second, so replica counts never skew the share (Argo
// Rollouts' traffic routing, argo-rollouts.readthedocs.io/en/stable/features/canary/).
// The rollout is a record (kind release.rollout, id = the new deployment)
// moved by compare-and-swap on its generation inside one store transaction;
// every timer is a job whose args carry the generation it was made for, so
// a restart resumes from the stored step start and a job that runs twice
// finds a newer generation and does nothing (release_machine.go).
//
// The share always moves before anything starts or stops: on promote the
// new version is scaled up and healthy before its share rises; on abort the
// share goes to 0 and the router confirms it before the new version drains
// (the existing endpoint-removal-before-SIGTERM drain).

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
)

// Strategies (config.release.strategy).
const (
	StrategyRolling   = "rolling"
	StrategyBlueGreen = "blue-green"
	StrategyCanary    = "canary"
)

// FlagRelease switches blue-green and canary releases on or off.
var FlagRelease = flags.Define("release", true, flags.Beta, "Blue-green and canary releases",
	"Services may release a new version next to the old one and move traffic in steps (Settings → Deploy → Release). Off: every deploy is rolling.")

var relGroup = config.GroupOf("Releases")

var (
	SetStepsMax = config.NewInt("release.steps.max", 20, relGroup, scoped,
		config.Desc("Canary steps: most", "The most steps a canary release may have."), config.Range(1, 100))
	SetStepMin = config.NewDuration("release.step.min_duration", 10*time.Second, relGroup, scoped,
		config.Desc("Canary steps: shortest", "The shortest a timed step may last. Shorter steps are refused when the change is staged."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000))
	setAnalysisInterval = config.NewDuration("release.analysis.interval", time.Minute, relGroup, scoped,
		config.Desc("Analysis interval", "How often a release compares the new version with the old one while a step runs."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000))
	setMinRequests = config.NewInt("release.analysis.min_requests", 50, relGroup, scoped,
		config.Desc("Analysis: fewest requests", "Fewer requests to the new version than this in the window is inconclusive, never a pass."), config.Range(1, 1_000_000))
	setInconclusiveLimit = config.NewDuration("release.analysis.inconclusive_limit", 30*time.Minute, relGroup, scoped,
		config.Desc("Analysis: longest wait for traffic", "How long a step is extended while analysis is inconclusive before release.on_inconclusive applies."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000))
	setOnInconclusive = config.NewEnum("release.on_inconclusive", "pause", []string{"pause", "promote", "abort"}, relGroup, scoped,
		config.Desc("When analysis stays inconclusive", "pause: wait for someone (default). promote: go on as if it passed. abort: take the new version out."))
	setGateTimeout = config.NewDuration("release.gate.timeout", 24*time.Hour, relGroup, scoped,
		config.Desc("Approval steps: timeout", "An \"until approved\" step nobody answers runs the release's failure action after this long."),
		config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000))
	setGateNotice = config.NewDuration("release.gate.notice", time.Hour, relGroup, scoped,
		config.Desc("Approval steps: reminder", "How long before an approval step times out the project is told. 0: no reminder."),
		config.UnitOf("ms"), config.Range(0, 30*24*3_600_000))
	setOnNewDeploy = config.NewEnum("release.on_new_deploy", "supersede", []string{"supersede", "wait"}, relGroup, scoped,
		config.Desc("A new deploy during a release", "supersede: the running release is aborted (its new version gets no more traffic) and the new deploy starts from the old version. wait: the new deploy waits until the release ends."))
	setCanaryScale = config.NewEnum("release.canary.scale", "proportional", []string{"proportional", "full"}, relGroup, scoped,
		config.Desc("Canary replicas", "proportional: the new version runs a share of the replicas that follows its traffic share, at least one (saves memory). full: all replicas from the start."))
	setBlueGreenKeep = config.NewDuration("release.bluegreen.keep", time.Hour, relGroup, scoped,
		config.Desc("Blue-green: keep the old version", "After the switch the old version keeps running, with no traffic, this long so you can switch back."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000))
	setStickyCookie = config.NewString("release.sticky.cookie", "kild_release", relGroup, scoped,
		config.Desc("Sticky cookie name", "The cookie that keeps a visitor on the version they first got during a release. Letters, digits and _."),
		config.CheckedBy(func(v string) error {
			if !cookieName(v) {
				return fmt.Errorf("a cookie name is 1 to 64 letters, digits and _")
			}
			return nil
		}))
	setStickyMaxAge = config.NewDuration("release.sticky.max_age", time.Hour, relGroup, scoped,
		config.Desc("Sticky cookie lifetime", "How long a visitor stays on one version. 0: until the browser closes."),
		config.UnitOf("ms"), config.Range(0, 365*24*3_600_000))
	setApplyRetryMax = config.NewDuration("release.apply.retry_max", 5*time.Minute, relGroup, scoped,
		config.Desc("Router retry: longest wait", "A router that refuses or times out on a share change is retried with backoff up to this long between tries."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
	setRunsKept = config.NewInt("release.analysis.runs_kept", 50, relGroup,
		config.Desc("Analysis runs kept", "How many analysis results a release keeps for its page."), config.Range(1, 1000), config.IsAdvanced())
	setRolloutRetention = config.NewDuration("release.retention", 90*24*time.Hour, relGroup,
		config.Desc("Release history", "How long finished releases are kept."), config.UnitOf("ms"), config.Range(3_600_000, 3650*24*3_600_000))
)

// ReleaseConfig is a service's config.release (staged, in the IaC file).
type ReleaseConfig struct {
	Strategy  string           `json:"strategy,omitempty"` // rolling (default) | blue-green | canary
	Steps     []ReleaseStep    `json:"steps,omitempty"`    // canary
	Analysis  []AnalysisSpec   `json:"analysis,omitempty"`
	OnFailure string           `json:"onFailure,omitempty"` // abort (default) | pause
	Sticky    *bool            `json:"sticky,omitempty"`    // a visitor keeps the version they got; default on
	Header    *ReleaseHeader   `json:"header,omitempty"`    // a tester header that reaches the new version at any share
	BlueGreen *BlueGreenConfig `json:"blueGreen,omitempty"`
}

// ReleaseStep is one canary step: a share held for a while or until approved.
type ReleaseStep struct {
	Weight   float64 `json:"weight"`             // percent of new requests, 0.1 to 100
	Duration float64 `json:"duration,omitempty"` // seconds the step lasts
	Approval bool    `json:"approval,omitempty"` // until someone promotes it (Duration is ignored)
}

// ReleaseHeader is the tester header.
type ReleaseHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// BlueGreenConfig tunes a blue-green release.
type BlueGreenConfig struct {
	Keep       float64 `json:"keep,omitempty"`       // seconds the old version is kept after the switch; 0: release.bluegreen.keep
	AutoSwitch bool    `json:"autoSwitch,omitempty"` // switch once healthy, without approval
	Preview    *bool   `json:"preview,omitempty"`    // the tester header reaches the new version before the switch; default on
}

// AnalysisSpec is one metric a release compares between the new version
// and the old one over the same window (Argo Rollouts' background analysis,
// Flagger's metric checks).
type AnalysisSpec struct {
	Metric     string   `json:"metric"`               // error_rate | latency | restarts | query
	Percentile float64  `json:"percentile,omitempty"` // latency: 50 to 99.9 (default 95)
	Query      string   `json:"query,omitempty"`      // query: a query in the query language (D155), grouped by deployment
	SavedQuery string   `json:"savedQuery,omitempty"` // query: or a saved query's id (core/queries, D280), read when the analysis runs
	Threshold  *float64 `json:"threshold,omitempty"`  // how much worse than the old version it may be (see thresholdOf)
	Max        *float64 `json:"max,omitempty"`        // an absolute ceiling, whatever the old version does
	FromStep   int      `json:"fromStep,omitempty"`   // 1-based step it starts at; 0: the first
}

// Analysis metrics.
const (
	MetricErrorRate = "error_rate" // percent of 5xx answers; threshold in percentage points (default 1)
	MetricLatency   = "latency"    // a percentile of total duration in ms; threshold in percent (default 20)
	MetricRestarts  = "restarts"   // restarts since the release began; threshold in restarts (default 0)
	MetricQuery     = "query"      // the query's value per deployment; threshold in percent (default 20)
)

// thresholdOf is the allowed difference, in the metric's own terms.
func (a AnalysisSpec) thresholdOf() float64 {
	if a.Threshold != nil {
		return *a.Threshold
	}
	switch a.Metric {
	case MetricErrorRate:
		return 1
	case MetricRestarts:
		return 0
	}
	return 20
}

// releaseOf reads a resource's release config (rolling when absent or malformed: TestDefaultRolling).
func releaseOf(r *domain.Resource) ReleaseConfig {
	var s struct {
		Config struct {
			Release *ReleaseConfig `json:"release"`
		} `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // malformed reads as rolling, as every other setting reads as its default
	}
	if s.Config.Release == nil || s.Config.Release.Strategy == "" {
		return ReleaseConfig{Strategy: StrategyRolling}
	}
	return *s.Config.Release
}

// ReleaseOf is a resource's release config, rolling when it sets none.
func ReleaseOf(r *domain.Resource) ReleaseConfig { return releaseOf(r) }

// FieldError is one refused field of config.release, by its path.
type FieldError struct {
	Path    string `json:"path"` // config.release.steps.2.duration
	Message string `json:"message"`
}

func (f FieldError) Error() string { return f.Path + ": " + f.Message }

// ReleaseLimits are the settings a release config is checked against.
type ReleaseLimits struct {
	MaxSteps int
	MinStep  time.Duration
}

// ReleaseBounds are the limits no scope can relax (the ranges of
// release.steps.max and release.step.min_duration): what a check that knows
// no project applies. The project's own limits are checked when it is staged.
var ReleaseBounds = ReleaseLimits{MaxSteps: 100, MinStep: time.Second}

// ReleaseLimitsFor reads the limits for a project and environment.
func ReleaseLimitsFor(cfg *config.Resolver, projectID, envID string) ReleaseLimits {
	ch := (&Engine{}).chain(projectID, envID)
	return ReleaseLimits{MaxSteps: SetStepsMax.Get(cfg, ch), MinStep: SetStepMin.Get(cfg, ch)}
}

// ValidateRelease checks config.release field by field (TestStepsValidation).
func ValidateRelease(rc ReleaseConfig, lim ReleaseLimits) []FieldError {
	var out []FieldError
	bad := func(path, format string, a ...any) {
		out = append(out, FieldError{Path: "config.release" + path, Message: fmt.Sprintf(format, a...)})
	}
	switch rc.Strategy {
	case "", StrategyRolling, StrategyBlueGreen, StrategyCanary:
	default:
		bad(".strategy", "%q is not a strategy: use rolling, blue-green or canary", rc.Strategy)
	}
	if rc.Strategy == StrategyCanary {
		if len(rc.Steps) == 0 {
			bad(".steps", "a canary release needs at least one step, e.g. 5%% for 10 minutes, then 25%%, 50%% and 100%%")
		}
		if lim.MaxSteps > 0 && len(rc.Steps) > lim.MaxSteps {
			bad(".steps", "%d steps, more than the %d allowed (release.steps.max): merge some steps", len(rc.Steps), lim.MaxSteps)
		}
		prev := 0.0
		for i, s := range rc.Steps {
			p := fmt.Sprintf(".steps.%d", i)
			switch {
			case math.IsNaN(s.Weight) || s.Weight < 0.1 || s.Weight > 100:
				bad(p+".weight", "a step sends 0.1 to 100 percent of requests to the new version, got %g", s.Weight)
			case math.Round(s.Weight*10) != s.Weight*10:
				bad(p+".weight", "a share has at most one decimal (0.1%% steps), got %g", s.Weight)
			case s.Weight < prev:
				bad(p+".weight", "%g%% is below the step before it (%g%%): a canary only moves up; abort to move back", s.Weight, prev)
			}
			prev = max(prev, s.Weight)
			if !s.Approval {
				d := time.Duration(s.Duration * float64(time.Second))
				switch {
				case math.IsNaN(s.Duration) || s.Duration <= 0:
					bad(p+".duration", "a step lasts a number of seconds, or set approval to wait until someone promotes it")
				case d < lim.MinStep:
					bad(p+".duration", "%s is shorter than the %s minimum (release.step.min_duration)", d, lim.MinStep)
				case s.Duration > 30*24*3600:
					bad(p+".duration", "a step lasts at most 30 days; use approval to wait for someone instead")
				}
			}
		}
	}
	if rc.Strategy == StrategyBlueGreen && rc.BlueGreen != nil && (rc.BlueGreen.Keep < 0 || rc.BlueGreen.Keep > 7*24*3600) {
		bad(".blueGreen.keep", "the old version is kept 0 seconds to 7 days after the switch, got %g", rc.BlueGreen.Keep)
	}
	switch rc.OnFailure {
	case "", "abort", "pause":
	default:
		bad(".onFailure", "%q is not a failure action: use abort or pause", rc.OnFailure)
	}
	if h := rc.Header; h != nil {
		if !cookieName(strings.ReplaceAll(h.Name, "-", "_")) {
			bad(".header.name", "a header name is 1 to 64 letters, digits, - and _, got %q", h.Name)
		}
		if v := h.Value; len(v) < 8 || len(v) > 256 || strings.ContainsFunc(v, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			bad(".header.value", "the tester header's value is 8 to 256 visible characters with no spaces, so nobody guesses it")
		}
	}
	for i, a := range rc.Analysis {
		p := fmt.Sprintf(".analysis.%d", i)
		switch a.Metric {
		case MetricErrorRate, MetricRestarts:
		case MetricLatency:
			if a.Percentile != 0 && (a.Percentile < 50 || a.Percentile > 99.9) {
				bad(p+".percentile", "a latency percentile is 50 to 99.9, got %g", a.Percentile)
			}
		case MetricQuery:
			if strings.TrimSpace(a.Query) == "" && a.SavedQuery == "" {
				bad(p+".query", "a query metric needs a query grouped by deployment, e.g. http{http_status>=500} rollup count by deployment, or a savedQuery id")
			}
		default:
			bad(p+".metric", "%q is not a metric: use error_rate, latency, restarts or query", a.Metric)
		}
		if a.Threshold != nil && (*a.Threshold < 0 || math.IsNaN(*a.Threshold)) {
			bad(p+".threshold", "the threshold is how much worse than the old version it may be: 0 or more")
		}
		if a.Max != nil && (*a.Max < 0 || math.IsNaN(*a.Max)) {
			bad(p+".max", "the ceiling is 0 or more")
		}
		if a.FromStep < 0 || rc.Strategy == StrategyCanary && a.FromStep > len(rc.Steps) {
			bad(p+".fromStep", "analysis starts at a step from 1 to %d, got %d", len(rc.Steps), a.FromStep)
		}
	}
	return out
}

func cookieName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// StrategySupport says whether a strategy can run for a service, and why not.
type StrategySupport struct {
	Strategy  string `json:"strategy"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"` // why not, and what to change
}

// RouterCaps is what the bound router can do for releases.
type RouterCaps struct {
	Name             string // the router's component, for messages: "n/ts"
	WeightedBackends bool
	SplitSticky      bool
}

// Strategies says which strategies a service can use with its router (TestStrategyNeedsCapability, TestCanaryNeedsAlwaysOn).
func Strategies(r *domain.Resource, caps RouterCaps) []StrategySupport {
	out := []StrategySupport{{Strategy: StrategyRolling, Available: true}}
	why := releaseBlocker(r, caps)
	cfg := specOf(r).Config
	l4 := false
	for _, d := range cfg.Domains {
		l4 = l4 || d.Kind == "tcp" || d.Kind == "udp"
	}
	bg := StrategySupport{Strategy: StrategyBlueGreen, Available: why == "", Reason: why}
	can := StrategySupport{Strategy: StrategyCanary, Available: why == "", Reason: why}
	if why == "" && l4 {
		can.Available, can.Reason = false, "TCP and UDP ports cannot split traffic by share: a canary needs HTTP only. Use blue-green, or move the port to its own service"
	}
	return append(out, bg, can)
}

// releaseBlocker is why a service cannot release next to its old version ("" when it can).
func releaseBlocker(r *domain.Resource, caps RouterCaps) string {
	if r == nil || r.Kind != domain.KindService {
		return "only services release side by side: functions, databases and the rest deploy rolling"
	}
	cfg := specOf(r).Config
	name := firstOf(caps.Name, "the router")
	switch {
	case strings.TrimSpace(cfg.CronSchedule) != "":
		return "a cron service runs only on its schedule, so it has no traffic to split; it deploys rolling"
	case cfg.SleepWhenIdle:
		return "a service that sleeps when idle wakes one deployment on the next request, so two cannot share traffic. Turn off Sleep when idle to release side by side"
	case !caps.WeightedBackends:
		return name + " cannot split traffic between two versions (it lacks the weighted_backends capability). Bind the service to n/caddy, n/nginx, n/traefik or n/envoy, or update the router's package"
	}
	return ""
}

// stickyNeedsCap: a release with a sticky cookie or a tester header needs split_sticky.
func (rc ReleaseConfig) needsSticky() bool {
	return rc.sticky() || rc.Header != nil || rc.Strategy == StrategyBlueGreen && rc.preview()
}

func (rc ReleaseConfig) sticky() bool { return rc.Sticky == nil || *rc.Sticky }

func (rc ReleaseConfig) preview() bool {
	return rc.BlueGreen == nil || rc.BlueGreen.Preview == nil || *rc.BlueGreen.Preview
}

// CheckRelease refuses at stage what cannot run: the strategy with this
// router and service, then the fields (TestStrategyNeedsCapability).
func CheckRelease(r *domain.Resource, caps RouterCaps, lim ReleaseLimits) []FieldError {
	rc := releaseOf(r)
	out := ValidateRelease(rc, lim)
	if rc.Strategy == StrategyRolling {
		return out
	}
	for _, s := range Strategies(r, caps) {
		if s.Strategy == rc.Strategy && !s.Available {
			return append(out, FieldError{Path: "config.release.strategy", Message: s.Reason})
		}
	}
	if rc.needsSticky() && !caps.SplitSticky {
		out = append(out, FieldError{Path: "config.release.sticky", Message: firstOf(caps.Name, "the router") +
			" cannot keep visitors on one version or honour a tester header (it lacks the split_sticky capability). Turn sticky and the tester header off, or bind a router that has it"})
	}
	return out
}
