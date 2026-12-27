package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

const dg = "sha256:4f5c0000000000000000000000000000000000000000000000000000000000aa"

// A job waits in the database: no token in it.
func TestScanJobHoldsNoToken(t *testing.T) {
	b, err := json.Marshal(scanArgs{ID: "x", Image: Image{Ref: "ghcr.io/acme/x", Username: "octocat", Password: "s3cret"}, Project: "prj_1"})
	if err != nil || strings.Contains(string(b), "s3cret") || !strings.Contains(string(b), "prj_1") {
		t.Errorf("%s %v", b, err)
	}
}

// fakeScanner stands in for Syft and Grype.
type fakeScanner struct {
	mu        sync.Mutex
	sboms     int
	packages  int
	findings  []Finding
	sbomErr   error
	matchErr  error
	noDB      bool
	platforms []string
}

func (f *fakeScanner) SBOM(_ context.Context, img Image, out string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sboms++
	f.platforms = append(f.platforms, img.Platform)
	if f.sbomErr != nil {
		return f.sbomErr
	}
	arts := make([]map[string]string, f.packages)
	for i := range arts {
		arts[i] = map[string]string{"name": fmt.Sprintf("pkg%d", i)}
	}
	raw, _ := json.Marshal(map[string]any{"artifacts": arts})
	return os.WriteFile(out, raw, 0o600)
}

func (f *fakeScanner) Match(context.Context, string) (*Match, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.matchErr != nil {
		return nil, f.matchErr
	}
	return &Match{Findings: slices.Clone(f.findings), DBBuilt: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), Scanner: "grype 0.124.0"}, nil
}

func (f *fakeScanner) UpdateDB(context.Context, func(Progress)) error { return nil }
func (f *fakeScanner) DB() (time.Time, bool) {
	return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), !f.noDB
}
func (f *fakeScanner) Version() string { return "" }

// depStore adds running deployments to a real store (the daily job and the
// environment summary list them).
type depStore struct {
	store.Store
	deps []*domain.Deployment
}

func (d *depStore) ListDeployments(_ context.Context, f store.DeploymentFilter, _ store.Page) (store.List[*domain.Deployment], error) {
	var out store.List[*domain.Deployment]
	for _, x := range d.deps {
		if (f.EnvironmentID == "" || x.EnvironmentID == f.EnvironmentID) && (len(f.States) == 0 || slices.Contains(f.States, x.State)) {
			out.Items = append(out.Items, x)
		}
	}
	return out, nil
}

type harness struct {
	s     *Service
	f     *fakeScanner
	st    *depStore
	cfg   *config.Resolver
	now   time.Time
	lines []string
	size  int64
}

func (h *harness) set(t *testing.T, key string, v any) {
	t.Helper()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		t.Fatal(err)
	}
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := config.NewResolver(config.NewMemStore(), map[string]any{"scan.enabled": true})
	st, err := sqlite.Open(context.Background(), sqlite.Options{Path: filepath.Join(t.TempDir(), "kild.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &harness{f: &fakeScanner{packages: 3}, st: &depStore{Store: st}, cfg: cfg, now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	var mu sync.Mutex
	h.s = New(Options{Store: h.st, Config: cfg, Jobs: jobs.New(st, cfg), Scanner: h.f, DataDir: t.TempDir(), Now: func() time.Time { return h.now },
		Locate: func(_ context.Context, image, platform string) (Image, error) {
			_, d, ok := strings.Cut(image, "@")
			if !ok {
				return Image{}, &Problem{What: "the image's digest could not be read", Why: "dial tcp: no route to host"}
			}
			return Image{Ref: image, Digest: d, Platform: platform, Size: h.size}, nil
		},
		DeployLog: func(_, _, _ string, lines ...string) { mu.Lock(); h.lines = append(h.lines, lines...); mu.Unlock() }})
	return h
}

func dep(id string) (*domain.Deployment, *deploy.Snapshot) {
	return &domain.Deployment{ID: id, EnvironmentID: "env1", ResourceID: "res-" + id}, &deploy.Snapshot{ProjectID: "p1", Image: "nginx@" + dg, Architecture: "amd64"}
}

// scanned runs d's scan to the end, as the job would.
func (h *harness) scanned(t *testing.T, d *domain.Deployment, snap *deploy.Snapshot) *Report {
	t.Helper()
	ctx := context.Background()
	rep, err := h.s.Ensure(ctx, d, snap, snap.Image, false)
	if err != nil {
		t.Fatal(err)
	}
	img, _ := h.s.o.Locate(ctx, snap.Image, PlatformOf(snap))
	if err := h.s.RunScan(ctx, rep.ID, img); err != nil {
		t.Fatal(err)
	}
	rep, err = h.s.Get(ctx, rep.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func findings(n int, sev string) []Finding {
	out := make([]Finding, n)
	for i := range out {
		out[i] = Finding{ID: fmt.Sprintf("CVE-2026-%05d", i), Severity: sev, Package: "openssl", Version: "3.0.0"}
	}
	return out
}

func TestScanUnavailableNeverFailsDeploy(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]func(h *harness){
		"not installed": func(h *harness) { h.f.sbomErr = fmt.Errorf("%w: syft is not downloaded", ErrUnavailable) },
		"no database":   func(h *harness) { h.f.noDB = true },
		"no scanner":    func(h *harness) { h.s.o.Scanner = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.set(t, SetPolicy.Key, PolicyBlock)
			setup(h)
			d, snap := dep("d1")
			rep := h.scanned(t, d, snap)
			if rep.State != StateUnavailable || rep.Problem == nil || !strings.Contains(rep.Problem.Fix, "kild scan tools download") || !strings.Contains(rep.Problem.Fix, "Offline") {
				t.Fatalf("want unavailable with the fetch command and the offline path, got %s %+v", rep.State, rep.Problem)
			}
			v, err := h.s.Verdict(ctx, d, snap)
			if err != nil || v.Fail != "" || v.Wait {
				t.Fatalf("an unavailable scan never holds or fails a deploy: %+v %v", v, err)
			}
		})
	}
	t.Run("no internet", func(t *testing.T) {
		h := newHarness(t)
		h.set(t, SetPolicy.Key, PolicyBlock)
		d, snap := dep("d1")
		snap.Image = "nginx:latest" // the digest needs the registry, which cannot be reached
		v, err := h.s.Verdict(ctx, d, snap)
		if err != nil || v.Fail != "" || v.Wait {
			t.Fatalf("verdict %+v %v", v, err)
		}
		if len(h.lines) != 1 || !strings.Contains(h.lines[0], "not scanned") {
			t.Fatalf("the deploy log says why: %q", h.lines)
		}
	})
}

// A scan that could not run is retried by the next deployment of the image,
// once: gate re-checks of the same deployment never queue it again.
func TestScanRetriedPerDeployment(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.f.sbomErr = fmt.Errorf("%w: syft is not downloaded", ErrUnavailable)
	d, snap := dep("d1")
	if rep := h.scanned(t, d, snap); rep.State != StateUnavailable {
		t.Fatalf("want unavailable, got %s", rep.State)
	}
	if rep, err := h.s.Ensure(ctx, d, snap, snap.Image, false); err != nil || rep.State != StateUnavailable {
		t.Fatalf("a re-check of the same deployment keeps the result: %v %v", rep, err)
	}
	h.f.sbomErr = nil // the tools are downloaded now
	d2, snap2 := dep("d2")
	d2.CreatedAt = h.now.Add(time.Minute)
	if rep, err := h.s.Ensure(ctx, d2, snap2, snap2.Image, false); err != nil || rep.State != StateQueued {
		t.Fatalf("the next deployment retries it: %v %v", rep, err)
	}
}

func TestScanOncePerDigest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var id string
	for i := range 5 {
		d, snap := dep(fmt.Sprint("d", i))
		rep, err := h.s.Ensure(ctx, d, snap, snap.Image, false)
		if err != nil {
			t.Fatal(err)
		}
		id = rep.ID
	}
	l, err := h.st.ListJobs(ctx, store.JobFilter{Kinds: []string{JobScan}}, store.Page{})
	if err != nil || len(l.Items) != 1 {
		t.Fatalf("five services on one digest queue one scan: %d jobs, %v", len(l.Items), err)
	}
	d, snap := dep("d0")
	h.scanned(t, d, snap)
	d6, snap6 := dep("d6")
	if rep, _ := h.s.Ensure(ctx, d6, snap6, snap6.Image, false); rep.State != StateDone || rep.ID != id {
		t.Fatalf("a scanned digest is not scanned again: %+v", rep)
	}
	if h.f.sboms != 1 {
		t.Fatalf("bills of materials made: %d", h.f.sboms)
	}
	uses, _ := h.s.UsesOf(ctx, []string{"d0", "d1", "d2", "d3", "d4", "d6"})
	if len(uses) != 6 {
		t.Fatalf("every deployment records what it runs: %d", len(uses))
	}
}

func TestScanRerunCleans(t *testing.T) {
	h := newHarness(t)
	d, snap := dep("d1")
	id := ReportID(dg, "linux/amd64")
	work := h.s.dir("work", hashID(id))
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(work, "sbom.syft.json")
	if err := os.WriteFile(stale, []byte("{half"), 0o600); err != nil { // a scan cut by a restart
		t.Fatal(err)
	}
	if rep := h.scanned(t, d, snap); rep.State != StateDone {
		t.Fatalf("state %s %+v", rep.State, rep.Problem)
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatalf("the work directory is cleaned: %v", err)
	}
	if _, err := h.s.SBOM(id); err != nil {
		t.Fatalf("the bill of materials is kept: %v", err)
	}
}

func TestReportCap(t *testing.T) {
	h := newHarness(t)
	h.f.findings = append(findings(49_990, SevLow), findings(10, SevCritical)...)
	h.f.findings[0].FixedIn = []string{"3.0.1"}
	d, snap := dep("d1")
	rep := h.scanned(t, d, snap)
	if len(rep.Findings) != 2000 || !rep.Truncated {
		t.Fatalf("rows capped at scan.report.max_findings: %d truncated %v", len(rep.Findings), rep.Truncated)
	}
	if rep.Counts.Total != 50_000 || rep.Counts.Critical != 10 || rep.Counts.Low != 49_990 || rep.Counts.Fixable != 1 {
		t.Fatalf("counts stay exact: %+v", rep.Counts)
	}
	if rep.Findings[0].Severity != SevCritical || rep.Findings[10].FixedIn == nil {
		t.Fatalf("most severe first, then fixable: %+v %+v", rep.Findings[0], rep.Findings[10])
	}
	v, err := h.s.View(context.Background(), d, "p1")
	if err != nil || v.Report == nil || !v.Report.Truncated || v.Report.Vulns != nil {
		t.Fatalf("the view says it is cut and leaves out the per-id totals: %+v %v", v, err)
	}
}

func TestIgnoreExpires(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.set(t, SetPolicy.Key, PolicyBlock)
	h.f.findings = []Finding{{ID: "CVE-2026-1", Severity: SevHigh, Package: "openssl"}, {ID: "CVE-2026-2", Severity: SevLow, Package: "zlib"}}
	d, snap := dep("d1")
	h.scanned(t, d, snap)
	for _, bad := range []Ignore{
		{ProjectID: "p1", Vuln: "CVE-2026-1", Reason: "because", Expires: h.now.Add(time.Hour)},
		{ProjectID: "p1", Vuln: "CVE-2026-1", Reason: "not_used", Expires: h.now.Add(-time.Hour)},
		{ProjectID: "p1", Vuln: "CVE-2026-1", Reason: "not_used", Expires: h.now.AddDate(2, 0, 0)},
		{ProjectID: "p1", Reason: "not_used", Expires: h.now.Add(time.Hour)},
	} {
		if _, err := h.s.AddIgnore(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if _, err := h.s.AddIgnore(ctx, Ignore{ProjectID: "p1", Vuln: "CVE-2026-1", Reason: "tolerable_risk", Expires: h.now.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if v, _ := h.s.Verdict(ctx, d, snap); v.Fail != "" {
		t.Fatalf("an active ignore leaves the finding out: %+v", v)
	}
	view, _ := h.s.View(ctx, d, "p1")
	if view.Flagged != 0 || view.Effective.Total != 1 || view.Ignored["CVE-2026-1"].Reason != "tolerable_risk" {
		t.Fatalf("view %+v", view)
	}
	h.now = h.now.Add(25 * time.Hour)
	if v, _ := h.s.Verdict(ctx, d, snap); !strings.Contains(v.Fail, "1 finding at or above high") {
		t.Fatalf("an expired ignore counts again: %+v", v)
	}
	if l, _ := h.s.Ignores(ctx, "p1"); len(l) != 1 || l[0].Active(h.now) {
		t.Fatalf("expired ignores stay listed: %+v", l)
	}
}

func TestRollbackBypassesScanGate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	d, snap := dep("d1")
	h.scanned(t, d, snap) // deployed clean
	d.State = domain.DeployActive
	h.st.deps = append(h.st.deps, d)
	h.set(t, SetPolicy.Key, PolicyBlock)
	// An advisory published after the deploy: the daily re-check finds it.
	h.f.findings = []Finding{{ID: "CVE-2026-9", Severity: SevCritical, Package: "openssl", FixedIn: []string{"3.0.9"}}}
	if err := h.s.Daily(ctx); err != nil {
		t.Fatal(err)
	}
	rep, _ := h.s.Get(ctx, ReportID(dg, "linux/amd64"))
	if rep.Counts.Critical != 1 || !slices.Equal(rep.New, []string{"CVE-2026-9"}) || h.f.sboms != 1 {
		t.Fatalf("re-matched without a new bill of materials: %+v sboms %d", rep, h.f.sboms)
	}
	if env, _ := h.s.Environment(ctx, "env1", "p1"); len(env.Services) != 1 || env.Services[0].Flagged != 1 {
		t.Fatalf("the running service shows the shield: %+v", env)
	}
	d2, snap2 := dep("d2")
	if v, _ := h.s.Verdict(ctx, d2, snap2); !strings.HasPrefix(v.Fail, "Blocked by the scan policy") {
		t.Fatalf("the next deploy is blocked: %+v", v)
	}
	d3, snap3 := dep("d3")
	snap3.Trigger = deploy.TriggerRollback
	v, err := h.s.Verdict(ctx, d3, snap3)
	if err != nil || v.Fail != "" || v.Wait {
		t.Fatalf("a rollback is never blocked: %+v %v", v, err)
	}
	if !slices.ContainsFunc(h.lines, func(l string) bool { return strings.Contains(l, "Rollbacks are never blocked") }) {
		t.Fatalf("the rollback warns: %q", h.lines)
	}
}

type sent []notify.Notification

func (s *sent) Send(_ context.Context, n notify.Notification) error { *s = append(*s, n); return nil }

// A fork's preview brings its own images: what is found in them is not said to be yours (automations start on it).
func TestDailyLeavesForksOut(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	out := &sent{}
	h.s.o.Notify = out
	d, snap := dep("d1")
	h.scanned(t, d, snap)
	d.State = domain.DeployActive
	h.st.deps = append(h.st.deps, d)
	pv, _ := json.Marshal(previews.Preview{EnvironmentID: "env1", ProjectID: "p1", Fork: true})
	rec := &store.Record{Kind: previews.RecordKind, ID: "env1", Scope: "project", ScopeID: "p1", Data: pv}
	if err := h.st.PutRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	for i, vuln := range []string{"CVE-2026-9", "CVE-2026-10"} {
		h.f.findings = append(h.f.findings, Finding{ID: vuln, Severity: SevCritical, Package: "openssl"})
		if err := h.s.Daily(ctx); err != nil {
			t.Fatal(err)
		}
		if len(*out) != i {
			t.Fatalf("round %d: %+v", i, *out)
		}
		if err := h.st.DeleteRecord(ctx, previews.RecordKind, "env1"); err != nil && i == 0 { // no fork any more
			t.Fatal(err)
		}
	}
}

// A virtual machine runs no container image: it is not counted as one that was
// not scanned, and who asks reads why.
func TestMachineIsNotScanned(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	d, _ := dep("d1")
	d.State = domain.DeployActive
	d.Snapshot, _ = json.Marshal(deploy.Snapshot{ProjectID: "p1", Image: "debian/13/cloud", Resource: &domain.Resource{Kind: domain.KindVM}})
	h.st.deps = append(h.st.deps, d)
	if env, err := h.s.Environment(ctx, "env1", "p1"); err != nil || len(env.Services) != 0 {
		t.Errorf("%+v %v", env, err)
	}
	_, err := h.s.Rescan(ctx, d)
	if v, verr := h.s.View(ctx, d, "p1"); verr != nil || v.Problem == nil || err == nil || err.Error() != v.Problem.Error() || !strings.Contains(err.Error(), "apt-get upgrade") {
		t.Errorf("%v %v", err, verr)
	}
}

func TestScanGateWaits(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.set(t, SetPolicy.Key, PolicyBlock)
	d, snap := dep("d1")
	v, _ := h.s.Verdict(ctx, d, snap)
	if !v.Wait || !strings.Contains(v.Reason, "Waiting for the image scan") {
		t.Fatalf("block waits for a queued scan: %+v", v)
	}
	h.now = h.now.Add(11 * time.Minute)
	if v, _ := h.s.Verdict(ctx, d, snap); v.Wait || v.Fail != "" {
		t.Fatalf("past scan.gate.timeout, on_timeout allow goes on: %+v", v)
	}
	h.set(t, SetGateOnTimeout.Key, "block")
	if v, _ := h.s.Verdict(ctx, d, snap); !strings.Contains(v.Fail, "scan.gate.on_timeout") {
		t.Fatalf("on_timeout block fails naming the setting: %+v", v)
	}
}

func TestScanPlatform(t *testing.T) {
	h := newHarness(t)
	d, snap := dep("d1")
	snap.Architecture = "arm64"
	rep := h.scanned(t, d, snap)
	if rep.Platform != "linux/arm64" || rep.ID != ReportID(dg, "linux/arm64") || !slices.Equal(h.f.platforms, []string{"linux/arm64"}) {
		t.Fatalf("the deployed platform is scanned: %+v %v", rep, h.f.platforms)
	}
	d2, snap2 := dep("d2")
	h.scanned(t, d2, snap2)
	if h.f.sboms != 2 {
		t.Fatalf("each platform of one digest has its own report: %d", h.f.sboms)
	}
}

func TestScanEmpty(t *testing.T) {
	h := newHarness(t)
	h.f.packages = 0
	d, snap := dep("d1")
	rep := h.scanned(t, d, snap)
	if rep.State != StateEmpty || rep.Problem == nil || !strings.Contains(rep.Problem.Why, "not known to be clean") {
		t.Fatalf("nothing to scan is not clean: %s %+v", rep.State, rep.Problem)
	}
	if v, _ := h.s.View(context.Background(), d, "p1"); v.State != StateEmpty || v.Problem == nil {
		t.Fatalf("view %+v", v)
	}
}

func TestParseGrypeGolden(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "grype-0.124.0.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	m, err := ParseGrype(f)
	if err != nil {
		t.Fatal(err)
	}
	want := []Finding{
		{ID: "CVE-2024-45491", Severity: SevCritical, Package: "libexpat1", Version: "2.5.0-1", Type: "deb", FixedIn: []string{"2.5.0-1+deb12u1"}, FixState: "fixed",
			URL: "https://security-tracker.debian.org/tracker/CVE-2024-45491", Location: "/usr/share/doc/libexpat1/copyright"},
		{ID: "GHSA-v6h2-p8h4-qcjw", Severity: SevMedium, Package: "golang.org/x/net", Version: "v0.25.0", Type: "go-module", FixState: "not-fixed",
			URL: "https://github.com/advisories/GHSA-v6h2-p8h4-qcjw", Location: "/app/server"},
		{ID: "CVE-2023-4039", Severity: SevNegligible, Package: "libgcc-s1", Version: "12.2.0-14", Type: "deb", FixState: "wont-fix",
			URL: "https://security-tracker.debian.org/tracker/CVE-2023-4039"},
		{ID: "CVE-2099-0001", Severity: SevUnknown, Package: "left-pad", Version: "1.3.0", Type: "npm", FixState: "unknown",
			URL: "https://nvd.nist.gov/vuln/detail/CVE-2099-0001", Location: "/app/node_modules/left-pad/package.json"},
	}
	got, _ := json.Marshal(m.Findings)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("findings\n got %s\nwant %s", got, exp)
	}
	if m.Scanner != "grype 0.124.0" || !m.DBBuilt.Equal(time.Date(2026, 12, 19, 1, 30, 42, 0, time.UTC)) {
		t.Fatalf("descriptor: %q %v", m.Scanner, m.DBBuilt)
	}
	_, err = ParseGrype(strings.NewReader(`{"results":[],"descriptor":{"name":"grype","version":"0.200.0"}}`))
	var p *Problem
	if !errors.As(err, &p) || !strings.Contains(p.What, "0.200.0") {
		t.Fatalf("a changed shape fails naming the version: %v", err)
	}
	if _, err := ParseGrype(strings.NewReader(`not json`)); err == nil {
		t.Fatal("garbage parsed")
	}
}

func TestScanLimits(t *testing.T) {
	h := newHarness(t)
	h.size = 11 << 30
	d, snap := dep("d1")
	rep := h.scanned(t, d, snap)
	if rep.State != StateSkipped || rep.Problem.Setting != SetImageMax.Key || h.f.sboms != 0 {
		t.Fatalf("over scan.image.max_bytes: %s %+v", rep.State, rep.Problem)
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if st, p := h.s.failure(context.DeadlineExceeded, expired, time.Minute); st != StateSkipped || p.Setting != SetTimeout.Key {
		t.Fatalf("over scan.timeout: %s %+v", st, p)
	}
	if st, p := h.s.failure(fmt.Errorf("syft: %w", ErrMemory), context.Background(), time.Minute); st != StateSkipped || p.Setting != SetMemory.Key {
		t.Fatalf("over scan.memory.max: %s %+v", st, p)
	}
	if st, _ := h.s.failure(errors.New("exit 1"), context.Background(), time.Minute); st != StateFailed {
		t.Fatalf("other errors fail: %s", st)
	}
}

// fakeGrype answers `grype db update` and `grype db status` for Exec.UpdateDB.
type fakeGrype struct {
	updateErr error
	valid     bool
	built     string
	runs      int
}

func (g *fakeGrype) run(_ context.Context, _ string, args, env []string, stdout io.Writer) error {
	g.runs++
	dir := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "GRYPE_DB_CACHE_DIR="); ok {
			dir = v
		}
	}
	switch strings.Join(args, " ") {
	case "db update -q":
		if err := os.MkdirAll(filepath.Join(dir, "6"), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "6", "vulnerability.db"), []byte("db"), 0o600); err != nil {
			return err
		}
		return g.updateErr
	case "db status -o json":
		return json.NewEncoder(stdout).Encode(map[string]any{"schemaVersion": "v6.1.3", "built": g.built, "valid": g.valid, "path": dir})
	}
	return fmt.Errorf("unexpected grype %v", args)
}

func newExec(t *testing.T, g *fakeGrype, free uint64) *Exec {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	return &Exec{Config: cfg, Dir: t.TempDir(), Run: g.run, Bin: func(string) (string, error) { return "grype", nil },
		FreeSpace: func(string) (uint64, error) { return free, nil }}
}

func TestDBUpdateKeepsOld(t *testing.T) {
	ctx := context.Background()
	g := &fakeGrype{valid: true, built: "2026-12-18T01:00:00Z"}
	x := newExec(t, g, 100<<30)
	if err := x.UpdateDB(ctx, nil); err != nil {
		t.Fatal(err)
	}
	first, _ := x.current()
	check := func(why string) {
		t.Helper()
		x2 := &Exec{Config: x.Config, Dir: x.Dir} // a restart reads the pointer file
		cur, ok := x2.current()
		built, _ := x2.DB()
		if !ok || cur != first || !built.Equal(time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s: the old database must stay: %q %v", why, cur, built)
		}
		ents, _ := os.ReadDir(filepath.Join(x.Dir, "db"))
		if len(ents) != 2 { // the database directory and the pointer
			t.Fatalf("%s: staging left behind: %v", why, ents)
		}
	}
	g.updateErr, g.built = errors.New("unexpected EOF"), "2026-12-19T01:00:00Z"
	if err := x.UpdateDB(ctx, nil); err == nil {
		t.Fatal("a cut download must fail")
	}
	check("cut download")
	g.updateErr, g.valid = nil, false
	if err := x.UpdateDB(ctx, nil); err == nil || !strings.Contains(err.Error(), "old one stays") {
		t.Fatalf("a corrupt database must fail its check: %v", err)
	}
	check("corrupt")
	g.valid = true
	if err := x.UpdateDB(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if cur, _ := x.current(); cur == first {
		t.Fatal("a good update becomes current")
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("the replaced database is removed: %v", err)
	}
}

func TestDBUpdateDiskCheck(t *testing.T) {
	g := &fakeGrype{valid: true, built: "2026-12-18T01:00:00Z"}
	x := newExec(t, g, 1<<30)
	err := x.UpdateDB(context.Background(), nil)
	var de *DiskError
	if !errors.As(err, &de) || de.Need != 4<<30 || de.Free != 1<<30 || g.runs != 0 {
		t.Fatalf("low disk skips the update before downloading: %v runs %d", err, g.runs)
	}
	p := toolProblem(ToolDB, err)
	if p.Setting != SetDBSpace.Key || !strings.Contains(p.Why, "GiB") {
		t.Fatalf("the problem names the space and the setting: %+v", p)
	}
}
