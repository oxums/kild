package scan

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// grypeDoc is the part of `grype -o json` Kild reads (grype/presenter/models,
// v0.124.0). Golden files in testdata pin it: a version bump that changes the
// shape fails TestParseGrypeGolden instead of producing an empty report.
type grypeDoc struct {
	Matches *[]struct {
		Vulnerability struct {
			ID         string   `json:"id"`
			DataSource string   `json:"dataSource"`
			Severity   string   `json:"severity"`
			URLs       []string `json:"urls"`
			Fix        struct {
				Versions []string `json:"versions"`
				State    string   `json:"state"`
			} `json:"fix"`
		} `json:"vulnerability"`
		Artifact struct {
			Name      string `json:"name"`
			Version   string `json:"version"`
			Type      string `json:"type"`
			Locations []struct {
				Path string `json:"path"`
			} `json:"locations"`
		} `json:"artifact"`
	} `json:"matches"`
	Descriptor struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		DB      struct {
			Status struct {
				Built string `json:"built"`
			} `json:"status"`
		} `json:"db"`
	} `json:"descriptor"`
}

// ParseGrype reads grype's JSON report.
func ParseGrype(r io.Reader) (*Match, error) {
	var d grypeDoc
	if err := json.NewDecoder(r).Decode(&d); err != nil {
		return nil, &Problem{What: "the matcher's report could not be read", Why: err.Error(),
			Fix: "check that helpers.grype.version is the version this Kild pins (kild helpers list), or update Kild"}
	}
	if d.Matches == nil || d.Descriptor.Name != "grype" {
		v := d.Descriptor.Version
		if v == "" {
			v = "an unknown version"
		}
		return nil, &Problem{What: "grype " + v + " answered in a shape this Kild does not know",
			Why: "its report has no matches list or no grype descriptor: the output format changed in that version",
			Fix: "use the grype version this Kild pins (clear helpers.grype.version, .url and .sha256), or update Kild"}
	}
	m := &Match{Scanner: "grype " + d.Descriptor.Version}
	if t, err := time.Parse(time.RFC3339, d.Descriptor.DB.Status.Built); err == nil {
		m.DBBuilt = t
	}
	for _, x := range *d.Matches {
		f := Finding{ID: x.Vulnerability.ID, Severity: normSeverity(x.Vulnerability.Severity), Package: x.Artifact.Name, Version: x.Artifact.Version,
			Type: x.Artifact.Type, FixState: x.Vulnerability.Fix.State, URL: x.Vulnerability.DataSource}
		if x.Vulnerability.Fix.State == "fixed" || len(x.Vulnerability.Fix.Versions) > 0 {
			f.FixedIn = x.Vulnerability.Fix.Versions
		}
		if f.URL == "" && len(x.Vulnerability.URLs) > 0 {
			f.URL = x.Vulnerability.URLs[0]
		}
		if len(x.Artifact.Locations) > 0 {
			f.Location = x.Artifact.Locations[0].Path
		}
		m.Findings = append(m.Findings, f)
	}
	return m, nil
}

func normSeverity(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, v := range Severities {
		if s == v {
			return v
		}
	}
	return SevUnknown
}

// countPackages counts the artifacts of a syft-json bill of materials.
func countPackages(path string) (int, error) {
	f, err := os.Open(path) //nolint:gosec // our own scan directory
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	var doc struct {
		Artifacts *[]json.RawMessage `json:"artifacts"`
	}
	if err := json.NewDecoder(f).Decode(&doc); err != nil {
		return 0, fmt.Errorf("the bill of materials is not syft-json: %w", err)
	}
	if doc.Artifacts == nil {
		return 0, fmt.Errorf("the bill of materials has no artifacts list (not syft-json?)")
	}
	return len(*doc.Artifacts), nil
}

// summarize fills a report's counts, per-id totals and capped rows (most
// severe first, fixable first within a severity, then by id and package).
func summarize(r *Report, findings []Finding, max int) {
	r.Counts, r.Vulns = Counts{}, map[string]Vuln{}
	for _, f := range findings {
		fix := 0
		if f.Fixable() {
			fix = 1
		}
		r.Counts.add(f.Severity, 1, fix)
		v := r.Vulns[f.ID]
		if v.N == 0 || Rank(f.Severity) < Rank(v.Severity) {
			v.Severity = f.Severity
		}
		v.N, v.Fixable = v.N+1, v.Fixable+fix
		r.Vulns[f.ID] = v
	}
	rows := append([]Finding(nil), findings...)
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if Rank(a.Severity) != Rank(b.Severity) {
			return Rank(a.Severity) < Rank(b.Severity)
		}
		if a.Fixable() != b.Fixable() {
			return a.Fixable()
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return a.Package < b.Package
	})
	r.Truncated = len(rows) > max
	if r.Truncated {
		rows = rows[:max]
	}
	if rows == nil {
		rows = []Finding{}
	}
	r.Findings = rows
}
