package deploy

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

// Analysis compares the new version with the old one over the same window
// (relative, as Kayenta and Flagger's canary analysis do), so a slow
// database that hurts both versions fails neither (TestAnalysisRelativeToStable).

// Sample is one metric of one version over a window.
type Sample struct {
	Value    float64 `json:"value"`
	Requests int64   `json:"requests" doc:"Requests in the window (0 for restarts)."`
	OK       bool    `json:"ok" doc:"False: no data at all."`
}

// Analyzer measures a metric for both versions of r over [from, to). The
// API supplies it (it runs the query language, D155); nil: no metrics, every
// request-based metric is inconclusive.
type Analyzer func(ctx context.Context, r *Rollout, a AnalysisSpec, from, to time.Time) (canary, stable Sample, err error)

// SetReleaseAnalyzer installs the metrics source of release analysis.
func (e *Engine) SetReleaseAnalyzer(f Analyzer) { e.rel.analyze = f }

// Verdicts.
const (
	VerdictPass         = "pass"
	VerdictFail         = "fail"
	VerdictInconclusive = "inconclusive" // not enough traffic to judge
)

// MetricResult is one metric of one analysis run.
type MetricResult struct {
	Metric  string  `json:"metric"`
	Canary  float64 `json:"canary"`
	Stable  float64 `json:"stable"`
	Limit   float64 `json:"limit" doc:"The worst the new version may be."`
	Verdict string  `json:"verdict" enum:"pass,fail,inconclusive"`
	Why     string  `json:"why,omitempty"`
}

// AnalysisRun is one analysis of every metric at a step.
type AnalysisRun struct {
	At      time.Time      `json:"at"`
	Step    int            `json:"step"`
	Results []MetricResult `json:"results"`
	Verdict string         `json:"verdict" enum:"pass,fail,inconclusive"`
	Why     string         `json:"why,omitempty"`
}

// judge decides one metric. Request metrics with fewer than minReq requests
// on either side are inconclusive (TestAnalysisInconclusiveOnLowTraffic).
func judge(a AnalysisSpec, canary, stable Sample, minReq int64) MetricResult {
	res := MetricResult{Metric: a.Metric, Canary: canary.Value, Stable: stable.Value}
	if a.Metric == MetricQuery && a.Query != "" {
		res.Metric = "query"
	}
	counted := a.Metric != MetricRestarts
	if !canary.OK || counted && (canary.Requests < minReq || stable.OK && stable.Requests < minReq) {
		res.Verdict = VerdictInconclusive
		res.Why = fmt.Sprintf("%s: %d requests on the new version, %d on the old; %d each are needed (release.analysis.min_requests)",
			a.Metric, canary.Requests, stable.Requests, minReq)
		return res
	}
	t := a.thresholdOf()
	switch {
	case !stable.OK:
		res.Limit = math.Inf(1) // nothing to compare with: only max applies
	case a.Metric == MetricErrorRate || a.Metric == MetricRestarts:
		res.Limit = stable.Value + t
	default:
		res.Limit = stable.Value * (1 + t/100)
	}
	if a.Max != nil {
		res.Limit = min(res.Limit, *a.Max)
	}
	if canary.Value > res.Limit {
		res.Verdict = VerdictFail
		res.Why = fmt.Sprintf("%s is %s on the new version and %s on the old; the most allowed is %s",
			a.Metric, num(canary.Value), num(stable.Value), num(res.Limit))
		return res
	}
	res.Verdict = VerdictPass
	if math.IsInf(res.Limit, 1) {
		res.Limit = 0
	}
	return res
}

func num(v float64) string { return strings.TrimSuffix(fmt.Sprintf("%.3g", v), ".0") }

// analyse runs every metric that applies at r's step over the whole step so
// far (short windows are noise).
func (e *Engine) analyse(ctx context.Context, r *Rollout, now time.Time) AnalysisRun {
	ch := e.chain(r.ProjectID, r.EnvironmentID)
	minReq := int64(setMinRequests.Get(e.cfg, ch))
	from := r.StepStart
	if from.IsZero() || from.After(now) {
		from = now.Add(-setAnalysisInterval.Get(e.cfg, ch))
	}
	run := AnalysisRun{At: now.UTC(), Step: r.Step, Verdict: VerdictPass}
	var why []string
	for _, a := range r.Analysis {
		if a.FromStep > r.Step+1 {
			continue
		}
		var c, s Sample
		var err error
		switch {
		case a.Metric == MetricRestarts:
			c, s, err = e.restarts(ctx, r)
		case e.rel.analyze != nil:
			c, s, err = e.rel.analyze(ctx, r, a, from, now)
		}
		res := judge(a, c, s, minReq)
		if err != nil {
			res = MetricResult{Metric: a.Metric, Verdict: VerdictInconclusive, Why: a.Metric + ": the metrics could not be read (" + err.Error() + ")"}
		}
		run.Results = append(run.Results, res)
		switch {
		case res.Verdict == VerdictFail:
			run.Verdict = VerdictFail
		case res.Verdict == VerdictInconclusive && run.Verdict == VerdictPass:
			run.Verdict = VerdictInconclusive
		}
		if res.Verdict == run.Verdict && res.Why != "" {
			why = append(why, res.Why)
		}
	}
	run.Why = strings.Join(why, "; ")
	return run
}

// restarts counts each version's restarts since the release began.
func (e *Engine) restarts(ctx context.Context, r *Rollout) (Sample, Sample, error) {
	d, err := e.st.GetDeployment(ctx, r.ID)
	if err != nil {
		return Sample{}, Sample{}, err
	}
	c := Sample{Value: float64(d.Attempt), OK: true}
	s := Sample{OK: false}
	if old, err := e.st.GetDeployment(ctx, r.Stable); err == nil {
		s = Sample{Value: float64(max(old.Attempt-r.StableRestarts, 0)), OK: true}
	}
	return c, s, nil
}
