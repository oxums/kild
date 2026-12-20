package scan

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// SetScanner picks the scanner: Syft and Grype, or the fake the dev
// instance and the parity tests use (no downloads, canned findings).
var SetScanner = config.NewEnum("scan.scanner", "syft-grype", []string{"syft-grype", "fake"}, config.GroupOf(group), config.IsAdvanced(),
	config.Desc("Scanner", "syft-grype: the real scanner. fake: canned results for development and tests: an image whose reference contains "+
		"\"critical\" or \"high\" has one finding of that severity (CVE-FAKE-0001 or CVE-FAKE-0002), any other has none. Never use fake in production."))

// Fake is the canned scanner (scan.scanner fake): it reads nothing and
// downloads nothing.
type Fake struct{}

var fakeFindings = map[string]Finding{
	SevCritical: {ID: "CVE-FAKE-0001", Severity: SevCritical, Package: "openssl", Version: "3.0.0", Type: "deb", FixedIn: []string{"3.0.1"}, FixState: "fixed",
		URL: "https://example.invalid/CVE-FAKE-0001"},
	SevHigh: {ID: "CVE-FAKE-0002", Severity: SevHigh, Package: "zlib", Version: "1.2.13", Type: "deb", FixState: "not-fixed",
		URL: "https://example.invalid/CVE-FAKE-0002"},
}

// SBOM writes three packages and the reference, for Match.
func (Fake) SBOM(_ context.Context, img Image, out string) error {
	raw, _ := json.Marshal(map[string]any{"artifacts": []map[string]string{{"name": "openssl"}, {"name": "zlib"}, {"name": "busybox"}},
		"source": map[string]string{"ref": img.Ref}})
	return os.WriteFile(out, raw, 0o600)
}

// Match gives the canned findings for the reference in the bill of materials.
func (Fake) Match(_ context.Context, sbom string) (*Match, error) {
	b, err := os.ReadFile(sbom) //nolint:gosec // our own scan directory
	if err != nil {
		return nil, err
	}
	var doc struct {
		Source struct{ Ref string } `json:"source"`
	}
	_ = json.Unmarshal(b, &doc) // a bill of materials without a source has no findings
	m := &Match{Packages: 3, DBBuilt: time.Now().UTC().Truncate(24 * time.Hour), Scanner: "fake"}
	for _, sev := range []string{SevCritical, SevHigh} {
		if strings.Contains(doc.Source.Ref, sev) {
			m.Findings = append(m.Findings, fakeFindings[sev])
		}
	}
	return m, nil
}

func (Fake) UpdateDB(context.Context, func(Progress)) error { return nil }
func (Fake) DB() (time.Time, bool)                          { return time.Now().UTC().Truncate(24 * time.Hour), true }
func (Fake) Version() string                                { return "fake" }

// Pick is the scanner scan.scanner names, read on every call.
type Pick struct {
	Config *config.Resolver
	Real   Scanner
}

func (p Pick) cur() Scanner {
	if SetScanner.Get(p.Config, config.Instance) == "fake" {
		return Fake{}
	}
	return p.Real
}

func (p Pick) SBOM(ctx context.Context, img Image, out string) error {
	return p.cur().SBOM(ctx, img, out)
}
func (p Pick) Match(ctx context.Context, sbom string) (*Match, error) {
	return p.cur().Match(ctx, sbom)
}
func (p Pick) UpdateDB(ctx context.Context, progress func(Progress)) error {
	return p.cur().UpdateDB(ctx, progress)
}
func (p Pick) DB() (time.Time, bool) { return p.cur().DB() }
func (p Pick) Version() string       { return p.cur().Version() }
