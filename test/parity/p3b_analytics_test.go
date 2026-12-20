package parity

import (
	"testing"
)

// P3b router analytics (D202, D38, D239 to D242) through the public API on
// the dev instance: the fake router's synthetic access lines go through the
// telemetry pipeline into the counts, the page endpoint shows them (the
// current hour is read from memory, so no flush is waited for), presets list
// with versions, Test and Preview run a draft, a bad rule is refused when
// staged, and a recount runs to its end.

type analyticsPage struct {
	Totals struct {
		Requests int64 `json:"requests"`
		Visitors int64 `json:"visitors"`
	} `json:"totals"`
	Paths      []struct{ Key string } `json:"paths"`
	UserAgents []struct{ Key string } `json:"userAgents"`
	Status     struct {
		Defaulted bool `json:"defaulted"`
	} `json:"status"`
	Recount *struct {
		State string `json:"state"`
	} `json:"recount"`
}

func TestAnalyticsCounts(t *testing.T) {
	c := item(t, "analytics.counts")
	p := newProject(t, c)
	id, _ := domainService(t, p, "site")
	p.deployOne(t, id)

	var page analyticsPage
	eventually(t, func() string { return "counted requests: " + toJSON(page) }, func() bool {
		page = analyticsPage{}
		_ = c.call("GET", "/v1/services/"+id+"/analytics?range=24h", nil, &page)
		return page.Totals.Requests > 0 && page.Totals.Visitors > 0 && len(page.Paths) > 0
	})
	if !page.Status.Defaulted {
		t.Errorf("a service without filters follows the default presets: %s", toJSON(page.Status))
	}

	var presets struct {
		Presets []struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		} `json:"presets"`
		Defaults []string `json:"defaults"`
	}
	c.ok(t, "GET", "/v1/analytics/presets?project="+p.ID, nil, &presets)
	found := false
	for _, pr := range presets.Presets {
		found = found || (pr.ID == "ai-crawlers" && pr.Version != "")
	}
	if !found || len(presets.Defaults) == 0 {
		t.Fatalf("presets: %s", toJSON(presets))
	}

	type verdict struct {
		Counted bool   `json:"counted"`
		By      string `json:"by"`
		Why     string `json:"why"`
	}
	var v verdict
	c.ok(t, "POST", "/v1/services/"+id+"/analytics/test", map[string]any{"userAgent": "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"}, &v)
	if v.Counted || v.By != "search-engines" || v.Why == "" {
		t.Fatalf("Googlebot: %+v", v)
	}
	draft := map[string]any{"exclude": []map[string]any{{"kind": "ua", "value": "curl/"}}}
	c.ok(t, "POST", "/v1/services/"+id+"/analytics/test", map[string]any{"userAgent": "curl/8.7.1", "config": draft}, &v)
	if v.Counted {
		t.Fatalf("a draft exclusion of curl/: %+v", v)
	}
	var pv struct {
		Lines    int64 `json:"lines"`
		Proposed struct {
			Filtered int64 `json:"filtered"`
		} `json:"proposed"`
	}
	c.ok(t, "POST", "/v1/services/"+id+"/analytics/preview", map[string]any{"config": draft}, &pv)
	if pv.Lines == 0 {
		t.Fatalf("preview read no lines: %s", toJSON(pv))
	}

	// Refused when staged: a pattern RE2 cannot read.
	err := c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
		"analytics": map[string]any{"exclude": []map[string]any{{"kind": "ua-regex", "value": "("}}},
	}}}, nil)
	wantStatus(t, err, 422)

	// Recount runs over the hours the logs hold and ends.
	var rc struct {
		State string `json:"state"`
	}
	c.ok(t, "POST", "/v1/services/"+id+"/analytics/recount", map[string]any{}, &rc)
	eventually(t, func() string { return "recount: " + toJSON(page.Recount) }, func() bool {
		page = analyticsPage{}
		_ = c.call("GET", "/v1/services/"+id+"/analytics?range=24h", nil, &page)
		return page.Recount != nil && page.Recount.State == "done"
	})
}
