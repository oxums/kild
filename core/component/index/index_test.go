package index

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// ---- a small world: a server, an index in a folder, a publisher ----

// memRecords is the part of the store the index uses.
type memRecords struct {
	mu   sync.Mutex
	rows map[string]Record
}

func (m *memRecords) PutRecord(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[r.Kind+" "+r.ID] = r
	return nil
}

func (m *memRecords) GetRecord(_ context.Context, kind, id string) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[kind+" "+id]; ok {
		return r, nil
	}
	return Record{}, domain.ErrNotFound
}

func (m *memRecords) ListRecords(_ context.Context, kind, after string) (page []Record, next string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range slices.Sorted(maps.Keys(m.rows)) {
		if r := m.rows[k]; r.Kind == kind && k > after {
			if len(page) == 1 { // pages of one: a reader that stops at the first misses the rest
				return page, kind + " " + page[0].ID, nil
			}
			page = append(page, r)
		}
	}
	return page, "", nil
}

func (m *memRecords) DeleteRecord(_ context.Context, kind, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, kind+" "+id)
	return nil
}

type repo struct {
	t   *testing.T
	dir string
	key *component.MinisignSigner
	doc Doc
}

func signer(t *testing.T) *component.MinisignSigner {
	t.Helper()
	s, err := component.NewMinisignSigner()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newRepo(t *testing.T, name string, pub *component.MinisignSigner) *repo {
	r := &repo{t: t, dir: t.TempDir(), key: signer(t)}
	r.doc = Doc{Type: DocType, Format: Format, Name: name, Publishers: map[string]Publisher{"acme": {Name: "Acme"}}}
	if pub != nil {
		r.doc.Publishers["acme"] = Publisher{Name: "Acme", Key: pub.Key.String()}
	}
	return r
}

func (r *repo) url() string { return r.dir + " " + r.key.Key.String() }

// publish signs the list as it is now, valid for a week, under the next number.
func (r *repo) publish(at time.Time) {
	r.t.Helper()
	r.doc.Version++
	r.doc.Created, r.doc.Expires = at, at.Add(7*24*time.Hour)
	r.write(r.doc)
}

func (r *repo) write(d Doc) {
	r.t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		r.t.Fatal(err)
	}
	for name, data := range map[string][]byte{FileName: b, SigName: r.key.Sign(b, "test")} {
		if err := os.WriteFile(filepath.Join(r.dir, name), data, 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
}

type release struct {
	version   string
	perms     []component.Permission
	bin       []byte
	signer    *component.MinisignSigner
	manifest  func(*component.PackageManifest)
	hidePerms bool // the index does not show them
}

// add packs a version, puts the file into the folder and lists it.
func (r *repo) add(rel release) *Version {
	r.t.Helper()
	data := build(r.t, rel)
	sum := fullHash(data)
	if err := errors.Join(os.MkdirAll(filepath.Join(r.dir, "packages"), 0o750), os.WriteFile(filepath.Join(r.dir, "packages", sum+component.PackageExt), data, 0o600)); err != nil {
		r.t.Fatal(err)
	}
	if len(r.doc.Components) == 0 {
		r.doc.Components = []Entry{{ID: "e/hello", Kind: "egress", Name: "Hello", Summary: "Says hello.", Publisher: "acme"}}
	}
	v := Version{Version: rel.version, Published: time.Now().Add(-48 * time.Hour), Contracts: map[string]string{"component": "1", "egress": ">=1.0 <2"},
		Permissions: rel.perms, Packages: []Package{{Platforms: []string{component.Platform()}, SHA256: sum, Size: int64(len(data))}}}
	if rel.hidePerms {
		v.Permissions = nil
	}
	e := &r.doc.Components[0]
	e.Versions = append(e.Versions, v)
	return &e.Versions[len(e.Versions)-1]
}

var helloFile = map[bool]string{true: "bin/e-hello.exe", false: "bin/e-hello"}[runtime.GOOS == "windows"]

func build(t *testing.T, rel release) []byte {
	t.Helper()
	m := component.PackageManifest{ID: "e/hello", Kind: "egress", Version: rel.version, Publisher: "Acme", Permissions: rel.perms,
		Contracts: map[string]string{"component": "1", "egress": ">=1.0 <2"}}
	m.Run.Mode, m.Run.Binaries = component.ModeProcess, map[string]string{component.Platform(): helloFile}
	if rel.manifest != nil {
		rel.manifest(&m)
	}
	bin := rel.bin
	if bin == nil {
		bin = []byte("not a program")
	}
	var b bytes.Buffer
	if err := component.Pack(&b, m, []component.PackFile{{Path: helloFile, Data: bin, Mode: 0o755}}, rel.signer); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// program builds the test component once per variant.
var programs sync.Map

func program(t *testing.T, broken bool) []byte {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a binary")
	}
	f, _ := programs.LoadOrStore(broken, sync.OnceValues(func() ([]byte, error) {
		dir, err := os.MkdirTemp("", "kild-hello-*")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		out := filepath.Join(dir, "e-hello.exe")
		args := []string{"build", "-o", out}
		if broken {
			args = append(args, "-ldflags", "-X main.broken=1")
		}
		if msg, err := exec.Command("go", append(args, "github.com/lu2000luk/kild/core/component/testdata/e-hello")...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return os.ReadFile(out)
	}))
	b, err := f.(func() ([]byte, error))()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type server struct {
	*Service
	t       *testing.T
	dir     string
	cfg     *config.Resolver
	st      *memRecords
	comps   *component.MemStore
	host    *component.Host
	client  func(*config.Resolver) *http.Client
	version string
	mu      sync.Mutex
	now     time.Time
	notes   []Notice
}

func newServer(t *testing.T, urls ...string) *server {
	t.Helper()
	s := &server{t: t, dir: t.TempDir(), cfg: config.NewResolver(config.NewMemStore(), nil), st: &memRecords{rows: map[string]Record{}},
		comps: component.NewMemStore(), now: time.Now(), version: "0.13.0"}
	s.set("component.index.urls", strings.Join(urls, "\n"))
	for k, v := range map[string]any{"component.supervisor.backoff.base": 10, "component.supervisor.backoff.max": 50, "component.supervisor.crashloop.restarts": 2,
		"component.stop.timeout": 200, "component.index.settle": 100, "component.index.start_timeout": 20_000, "component.index.progress_interval": 50} {
		s.set(k, v)
	}
	s.boot()
	t.Cleanup(func() { s.halt() })
	return s
}

// boot is a start of Kild: the packages in the folder, the instances, the index.
func (s *server) boot() {
	s.host = component.New(component.Options{Store: s.comps, Config: s.cfg, StateDir: s.dir, Pins: Pins(s.st)})
	s.host.LoadPackages(context.Background())
	if err := s.host.Start(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	s.Service = New(Options{Store: s.st, Config: s.cfg, Host: s.host, Version: s.version, Client: s.client,
		Seal: func(_ context.Context, b []byte) (string, error) { return "sealed " + string(b), nil },
		Open: func(_ context.Context, v string) ([]byte, error) {
			return []byte(strings.TrimPrefix(v, "sealed ")), nil
		},
		Now:    func() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.now },
		Notify: func(_ context.Context, n Notice) { s.mu.Lock(); defer s.mu.Unlock(); s.notes = append(s.notes, n) }})
}

func (s *server) halt() {
	s.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.host.Close(ctx)
}

func (s *server) set(key string, v any) {
	s.t.Helper()
	if err := s.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, "test"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) later(d time.Duration) { s.mu.Lock(); s.now = s.now.Add(d); s.mu.Unlock() }

func (s *server) notices(kind string) (out []Notice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.notes {
		if n.Kind == kind {
			out = append(out, n)
		}
	}
	return out
}

func (s *server) refresh() List {
	s.t.Helper()
	s.Refresh(context.Background())
	return s.list()
}

func (s *server) list() List {
	s.t.Helper()
	l, err := s.List(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	return l
}

func (s *server) item(id string) Item {
	s.t.Helper()
	for _, i := range s.list().Items {
		if i.ID == id {
			return i
		}
	}
	s.t.Fatalf("%s is not listed: %+v", id, s.list())
	return Item{}
}

// install agrees to what is shown and waits for the end.
func (s *server) install(version string) Operation {
	s.t.Helper()
	d, err := s.Get(context.Background(), "e/hello", "")
	if err != nil {
		s.t.Fatal(err)
	}
	for _, v := range d.Versions {
		if v.Version == version {
			if _, err := s.Install(context.Background(), "e/hello", Request{Version: version, Consent: v.Consent}); err != nil {
				s.t.Fatalf("install %s: %v", version, err)
			}
			return s.wait()
		}
	}
	s.t.Fatalf("no version %s in %+v", version, d.Versions)
	return Operation{}
}

func (s *server) wait() Operation {
	s.t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		s.Service.mu.Lock()
		r := s.ops["e/hello"]
		var op Operation
		if r != nil {
			op = r.op
		}
		s.Service.mu.Unlock()
		if op.FinishedAt != nil {
			return op
		}
	}
	s.t.Fatal("the installation did not end")
	return Operation{}
}

func (s *server) refusedInstall(req Request, code string) {
	s.t.Helper()
	_, err := s.Install(context.Background(), "e/hello", req)
	var p *Problem
	if !errors.As(err, &p) || p.Code != code {
		s.t.Fatalf("got %v, want the refusal %s", err, code)
	}
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("%q does not say %q", text, p)
		}
	}
}

// nothingInstalled: no file, no record, no registered component.
func (s *server) nothingInstalled() {
	s.t.Helper()
	if p := s.host.Packages(); len(p) != 0 {
		s.t.Errorf("packages were left behind: %+v", p)
	}
	if in, _ := s.installed(context.Background()); len(in) != 0 {
		s.t.Errorf("records were left behind: %+v", in[0])
	}
	if _, err := s.host.Describe(context.Background(), "e/hello"); err == nil {
		s.t.Error("e/hello is registered")
	}
	if q, _ := os.ReadDir(filepath.Join(s.Service.dir, "quarantine")); len(q) != 0 {
		s.t.Errorf("the quarantine holds %d files", len(q))
	}
}

// ---- the list ----

// Edge case 1, and the go-tuf bug (CVE-2022-29173) where the number was compared with zero after a restart.
func TestIndexRollback(t *testing.T) {
	r := newRepo(t, "test", signer(t))
	r.add(release{version: "1.0.0", signer: signer(t)})
	s := newServer(t, r.url())
	r.publish(s.now)
	old := r.doc
	r.publish(s.now)
	r.publish(s.now)
	if l := s.refresh(); l.Sources[0].Version != 3 || l.Sources[0].Error != "" {
		t.Fatalf("%+v", l.Sources[0])
	}
	refused := func(when string) {
		t.Helper()
		src := s.refresh().Sources[0]
		if !src.Refused || src.Version != 3 || src.Components != 1 && when != "without the copy on disk" {
			t.Fatalf("%s: %+v", when, src)
		}
		contains(t, src.Error, "number 1", "already seen 3")
	}
	r.write(old)
	refused("while running")
	s.halt()
	s.boot()
	refused("after a restart")

	// Either memory of the number is enough: the file without the database, the database without the file.
	s.halt()
	s.st.rows = map[string]Record{}
	s.boot()
	refused("after the database was lost")
	s.halt()
	if err := os.RemoveAll(filepath.Join(s.Service.dir)); err != nil {
		t.Fatal(err)
	}
	s.boot()
	refused("without the copy on disk")

	// The same number with other contents is not the same list.
	r.doc.Components[0].Summary = "Something else."
	r.doc.Version = 3
	r.write(r.doc)
	contains(t, s.refresh().Sources[0].Error, "same number")
	r.publish(s.now)
	if src := s.refresh().Sources[0]; src.Error != "" || src.Version != 4 {
		t.Fatalf("a newer list must be taken: %+v", src)
	}
}

// Edge case 2.
func TestIndexFreeze(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub})
	s := newServer(t, r.url())
	r.publish(s.now)
	if st := s.refresh().Sources[0].State; st != StateReady {
		t.Fatalf("state %s", st)
	}
	s.later(8 * 24 * time.Hour)
	if st := s.refresh().Sources[0].State; st != StateExpired {
		t.Fatalf("after 8 days: %s", st)
	}
	s.later(7 * 24 * time.Hour)
	if st := s.refresh().Sources[0].State; st != StateFrozen {
		t.Fatalf("after two weeks: %s", st)
	}
	s.refresh()
	if n := s.notices("frozen"); len(n) != 1 {
		t.Fatalf("%d notices, want one", len(n))
	}
	// Nothing is installed from it without a second yes.
	v := s.item("e/hello").Latest
	s.refusedInstall(Request{Consent: v.Consent}, "index_frozen")
	r.publish(s.now)
	if st := s.refresh().Sources[0].State; st != StateReady {
		t.Fatalf("after a new list: %s", st)
	}
}

func TestIndexRefusals(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	good, _ := os.ReadFile(filepath.Join(r.dir, FileName))
	sig, _ := os.ReadFile(filepath.Join(r.dir, SigName))
	put := func(data, sig []byte) {
		t.Helper()
		if err := errors.Join(os.WriteFile(filepath.Join(r.dir, FileName), data, 0o600), os.WriteFile(filepath.Join(r.dir, SigName), sig, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	signed := func(change func(*Doc)) func() {
		return func() {
			d := r.doc
			d.Version, d.Created, d.Expires = 9, s.now, s.now.Add(time.Hour)
			change(&d)
			r.write(d)
		}
	}
	for name, c := range map[string]struct {
		deliver func()
		says    string
	}{
		"changed after signing":     {func() { put(bytes.Replace(good, []byte("Acme"), []byte("Evil"), 1), sig) }, "signature is not from key"},
		"signed by a stranger":      {func() { put(good, signer(t).Sign(good, "")) }, "signature is not from key"},
		"signature missing":         {func() { put(good, nil) }, "signature is not from key"},
		"signed, not an index":      {func() { b := []byte("hello  SHA256SUMS"); put(b, r.key.Sign(b, "")) }, "not valid JSON"},
		"another kind of file":      {signed(func(d *Doc) { d.Type = "else" }), "not a component index"},
		"newer format":              {signed(func(d *Doc) { d.Format = 2 }), "Update Kild"},
		"from the future":           {signed(func(d *Doc) { d.Created = s.now.Add(time.Hour); d.Expires = s.now.Add(2 * time.Hour) }), "clock"},
		"expires before it is made": {signed(func(d *Doc) { d.Expires = d.Created }), "expiry"},
		"another name":              {signed(func(d *Doc) { d.Name = "other" }), "cannot change its name"},
		"the official name":         {signed(func(d *Doc) { d.Name = OfficialName }), "cannot change its name"},
		"1 GB":                      {func() { s.set("component.index.max_bytes", 1024); put(bytes.Repeat([]byte(" "), 4096), sig) }, "component.index.max_bytes"},
	} {
		c.deliver()
		src := s.refresh().Sources[0]
		if src.Version != 1 || src.Components != 1 {
			t.Errorf("%s: the good list did not stay: %+v", name, src)
		}
		if !strings.Contains(src.Error, c.says) {
			t.Errorf("%s: %q does not say %q", name, src.Error, c.says)
		}
		s.set("component.index.max_bytes", 8<<20)
	}

	// A copy changed on this server's disk is not used either.
	put(good, sig)
	s.halt()
	disk := filepath.Join(s.Service.dir, s.sources[0].src.id(), FileName)
	if err := os.WriteFile(disk, bytes.Replace(good, []byte("Acme"), []byte("Evil"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	s.boot()
	if src := s.list().Sources[0]; src.State != StateEmpty || !strings.Contains(src.Error, "changed") {
		t.Errorf("%+v", src)
	}
	if src := s.refresh().Sources[0]; src.State != StateReady {
		t.Errorf("a fresh copy must repair it: %+v", src)
	}
}

// Edge case 6.
func TestIndexNameClash(t *testing.T) {
	pubA, pubB := signer(t), signer(t)
	a, b := newRepo(t, "alpha", pubA), newRepo(t, "beta", pubB)
	a.add(release{version: "1.0.0", signer: pubA, bin: program(t, false)})
	b.add(release{version: "2.0.0", signer: pubB})
	s := newServer(t, a.url(), b.url())
	a.publish(s.now)
	b.publish(s.now)
	l := s.refresh()
	if len(l.Items) != 2 || l.Items[0].Index == l.Items[1].Index || len(l.Items[0].AlsoIn) != 1 || l.Items[0].Latest.Version == l.Items[1].Latest.Version {
		t.Fatalf("%+v", l.Items)
	}
	s.refusedInstall(Request{Consent: "x"}, "which_index")

	// A second index cannot call itself like the first.
	c := newRepo(t, "alpha", pubB)
	c.publish(s.now)
	s.set("component.index.urls", a.url()+"\n"+c.url())
	l = s.refresh()
	if l.Sources[0].Error != "" || !strings.Contains(l.Sources[1].Error, "already called alpha") {
		t.Fatalf("%+v", l.Sources)
	}
	// Not even once the first is gone: what was installed from it does not pass to whoever has the name now.
	s.set("component.index.urls", a.url())
	s.refresh()
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	c.add(release{version: "3.0.0", signer: pubB})
	c.doc.Publishers["acme"] = Publisher{Name: "Acme", Key: pubB.Key.String(), KeyChanges: []KeyChange{{From: pubA.Key.String(), To: pubB.Key.String(), Reviewed: "Trust me."}}}
	c.publish(s.now)
	s.set("component.index.urls", c.url())
	s.refresh()
	if i := s.item("e/hello"); i.Latest.BlockedTag != "Another index" || i.Update {
		t.Errorf("%+v", i.Latest)
	}
	// An index that only has a new key itself lists the same publisher's packages, and that is proof enough.
	d := newRepo(t, "alpha", pubA)
	d.add(release{version: "3.0.0", signer: pubA})
	d.publish(s.now)
	s.set("component.index.urls", d.url())
	s.refresh()
	if i := s.item("e/hello"); i.Latest.Blocked != "" || !i.Update || i.KeyChanged != "" {
		t.Errorf("%+v", i.Latest)
	}
	// Two kept lists with one name: the first in the setting is read, the other says why not, and an id is never in "alpha and alpha".
	s.set("component.index.urls", a.url()+"\n"+d.url())
	s.reload(context.Background())
	if l := s.list(); l.Sources[0].Error != "" || !strings.Contains(l.Sources[1].Error, "already called alpha") || len(l.Items) != 1 {
		t.Errorf("%+v", l)
	}
	s.set("component.index.urls", d.url())
	s.reload(context.Background())
	if l := s.list(); l.Sources[0].Error != "" || l.Items[0].Latest.Version != "3.0.0" {
		t.Errorf("the other one is gone: %+v", l)
	}

	// Nor like Kild's own.
	k := newRepo(t, OfficialName, pubB)
	k.publish(s.now)
	s.set("component.index.urls", k.url())
	contains(t, s.refresh().Sources[0].Error, "reserved")
	k = newRepo(t, "k1ld-official", pubB)
	k.publish(s.now)
	s.set("component.index.urls", k.url())
	contains(t, s.refresh().Sources[0].Error, "passes for Kild's own index")
	// Nor in letters that read like the first's.
	k = newRepo(t, "a1pha", pubB)
	k.publish(s.now)
	s.set("component.index.urls", a.url()+"\n"+k.url())
	contains(t, s.refresh().Sources[1].Error, "reads like alpha")

	// One that was in use before Kild looked at names goes on, and its cards say that it is not Kild's.
	u := newRepo(t, "kild-team", pubB)
	u.add(release{version: "1.0.0", signer: pubB})
	u.publish(s.now)
	s = newServer(t, u.url())
	srcs, err := parseSources(u.url())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.put(context.Background(), kindSource, srcs[0].id(), sourceRecord{Name: "kild-team", Version: 1}); err != nil {
		t.Fatal(err)
	}
	u.publish(s.now)
	s.halt()
	s.boot()
	if l := s.refresh(); l.Sources[0].Error != "" || len(l.Items) != 1 || !l.Items[0].NotKild {
		t.Errorf("%+v", l)
	}
}

// What the card says of an index that nobody checked: names that borrow trust, kinds and letters that say nothing.
func TestIndexBorrowedNames(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub})
	r.doc.Publishers["acme"] = Publisher{Name: "K\u0456ld", Key: pub.Key.String()}
	r.doc.Publishers["blank"] = Publisher{Name: "\u3164", Key: pub.Key.String()}
	e := r.doc.Components[0]
	e.ID, e.Name, e.Kind, e.Publisher = "dns/x", "\u2800", "teleport", "blank"
	r.doc.Components = append(r.doc.Components, e)
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	if i := s.item("e/hello"); !i.NotKild {
		t.Errorf("%+v", i)
	}
	i := s.item("dns/x")
	if i.NotKild || i.Name != "dns/x" || i.Publisher != "blank" || i.Latest.BlockedTag != "Unknown kind" {
		t.Errorf("%+v %+v", i, i.Latest)
	}
	contains(t, i.Latest.Blocked, `"teleport"`, "kild update")
}

func TestPlainNetworkErrors(t *testing.T) {
	const at = "https://example.com/index.json"
	dial := func(err error) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", err)}
	}
	for _, c := range []struct {
		err  error
		says string
	}{
		{&net.DNSError{Err: "no such host", Name: "example.com", IsNotFound: true}, "no server called example.com"},
		{&net.DNSError{Err: "server misbehaving", Name: "example.com"}, "DNS does not answer"},
		{dial(syscall.ECONNREFUSED), "refused the connection"},
		{dial(syscall.ENETUNREACH), "no way from this server"},
		{context.DeadlineExceeded, "did not answer in time"},
		{&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "ca-certificates"},
		{&tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}}, "timedatectl"},
		{&tls.CertificateVerificationError{Err: x509.HostnameError{Certificate: &x509.Certificate{}, Host: "example.com"}}, "certificate of another name"},
		{tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, "does not speak HTTPS"},
		{io.ErrUnexpectedEOF, "ended the connection"},
		{errors.New("something else"), "something else"},
	} {
		err := plain(at, &url.Error{Op: "Get", URL: at, Err: c.err})
		if !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "Get \"") || !errors.Is(err, c.err) {
			t.Errorf("%v: %q, want %q", c.err, err, c.says)
		}
	}
	moved := plain(at, &url.Error{Op: "Get", URL: "https://cdn.example.net/x", Err: dial(syscall.ECONNREFUSED)})
	contains(t, moved.Error(), "cdn.example.net")
	if err := plain("/srv/index/index.json", os.ErrNotExist); !errors.Is(err, os.ErrNotExist) || err.Error() != os.ErrNotExist.Error() {
		t.Errorf("a file: %v", err)
	}
}

// Edge case 9, and the other reasons a card gives before anybody tries.
func TestIndexArchitecture(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	v := r.add(release{version: "1.0.0", signer: pub})
	s := newServer(t, r.url())
	check := func(tag string, says ...string) {
		t.Helper()
		r.publish(s.now)
		s.refresh()
		l := s.item("e/hello").Latest
		if l.BlockedTag != tag {
			t.Errorf("tag %q, want %q (%s)", l.BlockedTag, tag, l.Blocked)
		}
		contains(t, l.Blocked, says...)
		if len(l.Blocked) > 500 || strings.Contains(l.Blocked, "\u202E") {
			t.Errorf("the index's own text is in it uncut: %q", l.Blocked)
		}
		if tag != "" {
			s.refusedInstall(Request{Consent: l.Consent}, "cannot_install")
		}
	}
	mine := v.Packages[0].Platforms
	v.Packages[0].Platforms = []string{"linux/riscv64"}
	check("Not built for "+runtime.GOARCH, component.Platform(), "linux/riscv64")
	v.Packages[0].Platforms = mine
	v.MinKild = "0.14.0"
	check("Needs Kild 0.14.0", "0.13.0", "kild update")
	v.MinKild = ""
	v.Contracts = map[string]string{"component": "1", "egress": "^9.0" + strings.Repeat("9", 200) + "\u202E"}
	check("Needs another Kild", "egress contract")
	v.Contracts = map[string]string{"component": "1", "egress": "1.0"}
	v.Packages[0].Size = 1 << 50
	check("Too large", "component.packages.max_bytes")
	v.Packages[0].Size = 100
	check("")
	v.Packages[0].Platforms = []string{component.WasmPlatform} // runs everywhere
	check("")
	v.Packages[0].Platforms = mine

	// An older version that runs here is offered instead of a newer one that does not.
	n := r.add(release{version: "2.0.0", signer: pub})
	n.MinKild = "9.0.0"
	r.publish(s.now)
	s.refresh()
	if i := s.item("e/hello"); i.Latest.Version != "1.0.0" || i.NewestVersion != "2.0.0" {
		t.Errorf("latest %s, newest %q", i.Latest.Version, i.NewestVersion)
	}
}

// Edge case 13: what an entry says is shown as text, and nothing in it is fetched.
func TestIndexContentSafe(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	v := r.add(release{version: "1.0.0", signer: pub, perms: []component.Permission{{Name: "internet", Why: "\x1b[2Jbecause\u202E"}}})
	v.Changes = "a\x00b"
	v.Packages[0].Platforms = append(v.Packages[0].Platforms, "\u202Eofficial build")
	e := &r.doc.Components[0]
	e.Name, e.Summary = "He\u202Ello\x1b[31m", strings.Repeat("long ", 500)
	e.Icon, e.Homepage, e.Source = "https://evil.example/pixel.png", "javascript:alert(1)", "http://plain.example"
	e.Readme = "<img src=https://evil.example/x>\nsecond line"
	r.doc.Components = append(r.doc.Components, Entry{ID: "../../etc", Publisher: "acme", Versions: e.Versions}, Entry{ID: "e/nobody", Publisher: "missing", Versions: e.Versions},
		Entry{ID: "e/hello", Name: "Second", Publisher: "acme", Versions: e.Versions})
	s := newServer(t, r.url())
	r.publish(s.now)
	l := s.refresh()
	if len(l.Items) != 1 {
		t.Fatalf("%d items, want only the usable one", len(l.Items))
	}
	d, err := s.Get(context.Background(), "e/hello", "")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "Hello[31m" || len([]rune(d.Summary)) != 200 || d.Icon != "" || d.Homepage != "" || d.Source != "" {
		t.Errorf("%+v", d.Item)
	}
	if d.Versions[0].Changes != "ab" || d.Versions[0].Permissions[0].Why != "[2Jbecause" {
		t.Errorf("%+v", d.Versions[0])
	}
	if !slices.Equal(d.Versions[0].Platforms, []string{component.Platform()}) {
		t.Errorf("platforms %q", d.Versions[0].Platforms)
	}
	if d.Readme != "<img src=https://evil.example/x>\nsecond line" { // text: escaped where it is shown
		t.Errorf("readme %q", d.Readme)
	}
}

// ---- installing ----

// The exit check of docs/33: a third party's signed component installs with a test publisher key and runs;
// then an update, the way back, a revocation and uninstalling.
func TestIndexInstallUpdateRevoke(t *testing.T) {
	bin, pub := program(t, false), signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub, bin: bin, perms: []component.Permission{{Name: "internet", Values: []string{"api.acme.example"}}}})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	ctx := context.Background()

	v := s.item("e/hello").Latest
	s.refusedInstall(Request{}, "consent_needed")
	s.refusedInstall(Request{Consent: "something else"}, "review_again")
	if op := s.install("1.0.0"); op.Phase != PhaseDone || op.Done != op.Total || op.Total != v.Size {
		t.Fatalf("%+v", op)
	}
	p := s.host.Packages()
	if len(p) != 1 || p[0].State != component.PackageLoaded || p[0].Signer != "index" || p[0].Index != "test" || p[0].Tier != component.TierVerified || p[0].KeyID != pub.Key.KeyID() {
		t.Fatalf("%+v", p)
	}
	inst, err := s.host.Create(ctx, component.CreateRequest{Component: "e/hello", Name: "Hello"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.host.WaitServing(ctx, []string{inst.ID}, time.Time{}, 20*time.Second, 0); err != nil {
		t.Fatal(err)
	}
	s.refusedInstall(Request{Version: "1.0.0", Consent: v.Consent}, "already_installed")

	r.add(release{version: "1.1.0", signer: pub, bin: bin, perms: []component.Permission{{Name: "internet", Values: []string{"api.acme.example", "cdn.acme.example"}}}})
	r.publish(s.now)
	s.refresh()
	i := s.item("e/hello")
	if !i.Update || len(i.Latest.New) != 1 || !slices.Equal(i.Latest.New[0].Values, []string{"cdn.acme.example"}) {
		t.Fatalf("the update must show only what is new: %+v", i.Latest)
	}
	before, _ := s.host.Get(inst.ID)
	if op := s.install("1.1.0"); op.Phase != PhaseDone || op.From != "1.0.0" {
		t.Fatalf("%+v", op)
	}
	after, _ := s.host.Get(inst.ID)
	if after.State != component.StateServing || after.PID == before.PID {
		t.Errorf("the instance does not run the new version: %+v", after)
	}

	// Another start of Kild trusts the same file again, and only that one.
	s.halt()
	s.boot()
	if p := s.host.Packages(); len(p) != 1 || p[0].State != component.PackageLoaded || p[0].Version != "1.1.0" || p[0].Signer != "index" {
		t.Fatalf("after a restart: %+v", p)
	}

	// Revoked: it keeps running, says so once, and is no longer offered.
	r.doc.Revoked = []Revocation{{Component: "e/hello", Versions: []string{"1.1.0"}, Type: "vulnerability", Reason: "It leaks.", Date: s.now}}
	r.publish(s.now)
	s.refresh()
	s.refresh()
	i = s.item("e/hello")
	if i.Installed.Revoked == nil || i.Latest.Version != "1.0.0" || i.Update {
		t.Fatalf("%+v %+v", i.Installed, i.Latest)
	}
	if n := s.notices("revoked"); len(n) != 1 || !n[0].Critical || !strings.Contains(n[0].Body, "It leaks.") || !strings.Contains(n[0].Body, "still running") {
		t.Fatalf("%+v", n)
	}
	if err := s.host.WaitServing(ctx, []string{inst.ID}, time.Time{}, 20*time.Second, 0); err != nil {
		t.Errorf("a revoked component must keep running: %v", err)
	}
	// Set to stop later: it is stopped then, once. An admin who starts it again has the last word.
	s.set("component.index.revoked_action", "stop")
	s.refresh()
	if x, _ := s.host.Get(inst.ID); x.Enabled {
		t.Error("the setting was changed and nothing was stopped")
	}
	if err := s.host.StartInstance(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	s.refresh()
	if x, _ := s.host.Get(inst.ID); !x.Enabled {
		t.Error("stopped again against an admin's decision")
	}
	s.set("component.index.revoked_action", "warn")

	// The way out is the version before, from the copy kept here: the index's folder does not have it any more.
	if err := os.RemoveAll(filepath.Join(r.dir, "packages")); err != nil {
		t.Fatal(err)
	}
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	if s.item("e/hello").Installed.Pinned {
		t.Error("going back from a withdrawn version must not hold back its fix")
	}

	// revoked_action stop.
	s.set("component.index.revoked_action", "stop")
	r.doc.Revoked = []Revocation{{Publisher: "acme", Type: "malware", Reason: "The publisher was taken over.", Date: s.now}}
	r.publish(s.now)
	s.refresh()
	if x, _ := s.host.Get(inst.ID); x.Enabled {
		t.Error("the instance must be stopped")
	}

	if err := s.host.Delete(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	file := s.item("e/hello").Installed.File
	if err := s.host.RemovePackage(ctx, file); err != nil {
		t.Fatal(err)
	}
	if id, err := s.Forget(ctx, file); err != nil || id != "e/hello" {
		t.Fatal(id, err)
	}
	s.nothingInstalled()
}

// Edge case 3, and a mirror that lies: the next place is asked, and nothing wrong is ever kept.
func TestIndexChecksum(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	v := r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	right := v.Packages[0].SHA256
	other := build(t, release{version: "1.0.0", signer: pub, bin: []byte("other")})
	file := filepath.Join(r.dir, "packages", right+component.PackageExt)
	good, _ := os.ReadFile(file)
	if err := os.WriteFile(file, other, 0o600); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	op := s.install("1.0.0")
	if op.Phase != PhaseFailed {
		t.Fatalf("%+v", op)
	}
	contains(t, op.Error, right, fullHash(other))
	s.nothingInstalled()

	mirror := t.TempDir()
	if err := os.WriteFile(filepath.Join(mirror, right+component.PackageExt), good, 0o600); err != nil {
		t.Fatal(err)
	}
	s.set("component.index.mirror", mirror)
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("the mirror has the right file: %+v", op)
	}
}

// Edge cases 4 and 5, and an index that shows less than the package asks for, or another component's package.
func TestIndexPublisherKey(t *testing.T) {
	pub, stranger := signer(t), signer(t)
	for name, c := range map[string]struct {
		rel  release
		says []string
	}{
		"another key":      {release{version: "1.0.0", signer: stranger}, []string{pub.Key.KeyID(), stranger.Key.KeyID(), "not signed by Acme"}},
		"no signature":     {release{version: "1.0.0"}, []string{"not signed", pub.Key.KeyID()}},
		"more permissions": {release{version: "1.0.0", signer: pub, hidePerms: true, perms: []component.Permission{{Name: "root"}}}, []string{"asks for more", "root"}},
		"another component": {release{version: "1.0.0", signer: pub, manifest: func(m *component.PackageManifest) { m.ID = "e/other" }},
			[]string{"e/other", "e/hello"}},
		"more behind a folder it may use": {release{version: "1.0.0", signer: pub, perms: []component.Permission{{Name: "files", Values: []string{"/etc/acme"}}},
			manifest: func(m *component.PackageManifest) {
				m.Permissions = []component.Permission{{Name: "files", Values: []string{"/etc/acme", "/etc/acme/../../root"}}}
			}}, []string{"asks for more", "root"}},
		"another version": {release{version: "1.0.0", signer: pub, manifest: func(m *component.PackageManifest) { m.Version = "0.9.0" }}, []string{"0.9.0"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t, "test", pub)
			r.add(c.rel)
			s := newServer(t, r.url())
			// Even where unsigned packages are allowed: the index names a key, so its absence is a sign of tampering.
			s.set("component.packages.allow_unsigned", true)
			r.publish(s.now)
			s.refresh()
			op := s.install("1.0.0")
			if op.Phase != PhaseFailed {
				t.Fatalf("%+v", op)
			}
			contains(t, op.Error, c.says...)
			s.nothingInstalled()
		})
	}
}

func TestIndexUnsignedRefused(t *testing.T) {
	r := newRepo(t, "test", nil)
	r.add(release{version: "1.0.0", bin: program(t, false)})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	i := s.item("e/hello")
	if i.Latest.BlockedTag != "Not signed" || i.Tier != component.TierCommunity {
		t.Fatalf("%+v", i)
	}
	s.refusedInstall(Request{Consent: i.Latest.Consent}, "cannot_install")
	s.nothingInstalled()
	s.set("component.packages.allow_unsigned", true)
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	if p := s.host.Packages()[0]; p.Tier != component.TierCommunity || p.Signer != "" || p.Index != "test" {
		t.Errorf("%+v", p)
	}
}

// Edge case 12: the update answers, migrates the config, then does not start.
func TestIndexUpdateRollback(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	ctx := context.Background()
	inst, err := s.host.Create(ctx, component.CreateRequest{Component: "e/hello", Name: "Hello", Config: json.RawMessage(`{"publicAddress":"198.51.100.5"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.host.WaitServing(ctx, []string{inst.ID}, time.Time{}, 20*time.Second, 0); err != nil {
		t.Fatal(err)
	}
	r.add(release{version: "1.1.0", signer: pub, bin: program(t, true)})
	r.publish(s.now)
	s.refresh()
	op := s.install("1.1.0")
	if op.Phase != PhaseFailed {
		t.Fatalf("%+v", op)
	}
	contains(t, op.Error, "the new version is broken", "went back to 1.0.0")
	i := s.item("e/hello")
	if i.Installed.Version != "1.0.0" || i.Installed.Failed == nil || i.Installed.Failed.Version != "1.1.0" || i.Installed.Error != "" {
		t.Errorf("%+v", i.Installed)
	}
	if x, _ := s.host.Get(inst.ID); x.State != component.StateServing {
		t.Errorf("the version before does not run: %+v", x)
	}
	recs, _ := s.comps.ListInstances(ctx)
	if recs[0].ConfigVersion != 1 || !strings.Contains(string(recs[0].Config), "198.51.100.5") {
		t.Errorf("the config is not the one from before: %+v", recs[0])
	}

	// It is not tried again on its own.
	s.set("component.index.auto_update", true)
	s.refresh()
	if op := s.item("e/hello").Operation; op == nil || op.Automatic {
		t.Errorf("a version that failed was tried again: %+v", op)
	}
}

// Kild stopped in the middle: the next start goes on, or goes back.
func TestIndexInterruptedUpdate(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	ctx := context.Background()
	inst, err := s.host.Create(ctx, component.CreateRequest{Component: "e/hello", Name: "Hello"})
	if err != nil {
		t.Fatal(err)
	}
	pending := func(broken bool, version string) {
		t.Helper()
		data := build(t, release{version: version, signer: pub, bin: program(t, broken)})
		next := &Release{Version: version, SHA256: fullHash(data), Key: pub.Key.String()}
		before, _ := s.seal(ctx, s.host.InstancesOf("e/hello"))
		in, err := s.edit(ctx, "e/hello", false, func(in *Installed) { in.Pending, in.Must, in.Before = next, []string{inst.ID}, before })
		if err == nil {
			err = s.keep(in)
		}
		s.halt()
		if err := errors.Join(err, os.WriteFile(filepath.Join(s.host.PackagesDir(), in.File), data, 0o600)); err != nil {
			t.Fatal(err)
		}
		s.boot()
		left := s.claim(ctx)
		s.refresh()
		s.refusedInstall(Request{Consent: "x"}, "already_running") // the server answers already while the interrupted one is looked at
		s.resume(ctx, left)
		if s.wait().Phase != map[bool]Phase{true: PhaseFailed, false: PhaseDone}[broken] {
			t.Errorf("%+v", s.wait())
		}
	}
	pending(false, "1.1.0")
	if in := s.item("e/hello").Installed; in.Version != "1.1.0" || in.Previous != "1.0.0" || in.Error != "" {
		t.Errorf("an update that works is finished: %+v", in)
	}
	pending(true, "1.2.0")
	if in := s.item("e/hello").Installed; in.Version != "1.1.0" || in.Failed == nil || in.Error != "" {
		t.Errorf("one that does not is undone: %+v", in)
	}
	// The broken version had taken over the config already.
	if x, _ := s.host.Get(inst.ID); x.State != component.StateServing {
		t.Errorf("the version before does not run: %+v", x)
	}
	if r, _ := s.comps.ListInstances(ctx); r[0].ConfigVersion != 1 {
		t.Errorf("config version %d", r[0].ConfigVersion)
	}

	// Killed again on the way back: the old file is in place, and the config is still the new version's.
	sealed, err := s.seal(ctx, s.host.InstancesOf("e/hello"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.edit(ctx, "e/hello", false, func(in *Installed) {
		in.Pending, in.Must, in.Before = &Release{Version: "1.3.0", SHA256: strings.Repeat("ab", 32)}, []string{inst.ID}, sealed
		in.Failed = &Failure{Version: "1.3.0", Error: "It did not start."}
	}); err != nil {
		t.Fatal(err)
	}
	s.halt()
	recs, _ := s.comps.ListInstances(ctx)
	recs[0].Config, recs[0].ConfigVersion = json.RawMessage(`{"publicAddress":"203.0.113.9"}`), 2
	if err := s.comps.PutInstance(ctx, recs[0]); err != nil {
		t.Fatal(err)
	}
	s.boot()
	s.resume(ctx, s.claim(ctx))
	contains(t, s.wait().Error, "1.3.0 did not work", "went back to 1.1.0")
	if x, _ := s.host.Get(inst.ID); x.State != component.StateServing {
		t.Errorf("the version before does not run: %+v", x)
	}
	if in, _ := s.installed(ctx); in[0].Pending != nil || in[0].Version != "1.1.0" {
		t.Errorf("%+v", in[0])
	}

	// Without a good copy there is no way back, so nothing starts while something runs.
	if err := os.RemoveAll(filepath.Join(s.Service.dir, "kept")); err != nil {
		t.Fatal(err)
	}
	in := s.item("e/hello").Installed
	if err := os.WriteFile(filepath.Join(s.host.PackagesDir(), in.File), []byte("by hand"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := func(x *Installed) { x.Pending = &Release{Version: "1.4.0", SHA256: strings.Repeat("cd", 32)} }
	if _, err := s.begin(ctx, "e/hello", true, next); err == nil || !strings.Contains(err.Error(), "replaced by hand") {
		t.Errorf("got %v", err)
	}
	if in, _ := s.installed(ctx); in[0].Pending != nil {
		t.Error("a refused start leaves nothing pending")
	}
	rec, err := s.begin(ctx, "e/hello", false, next)
	if err != nil {
		t.Fatalf("with nothing running, installing again is the repair: %v", err)
	}
	// A way back that fails stays open: what it needs is not thrown away.
	contains(t, s.rollback(ctx, rec, nil, errors.New("it did not start")).Error(), "tries again at its next start")
	if in, _ := s.installed(ctx); in[0].Pending == nil {
		t.Error("the way back was given up")
	}
}

// Edge case 8, and everything else an automatic update waits for.
func TestUpdateMorePermissions(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	bin := program(t, false)
	small := []component.Permission{{Name: "files", Values: []string{"/etc/acme"}}}
	r.add(release{version: "1.0.0", signer: pub, bin: bin, perms: small})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	s.install("1.0.0")
	s.set("component.index.auto_update", true)
	r.add(release{version: "1.1.0", signer: pub, bin: bin, perms: []component.Permission{{Name: "files", Values: []string{"/etc"}}}})
	r.publish(s.now)
	l := s.refresh()
	it := l.Items[0]
	if !it.Update || it.Operation.Automatic || s.holds(it, l.Sources) != "it asks for more permissions" {
		t.Fatalf("a wider folder is more: %+v", it.Operation)
	}

	r.doc.Components[0].Versions = r.doc.Components[0].Versions[:1]
	v := r.add(release{version: "1.2.0", signer: pub, bin: bin, perms: small})
	v.Published = s.now.Add(-time.Hour)
	r.publish(s.now)
	l = s.refresh()
	contains(t, s.holds(l.Items[0], l.Sources), "too new")
	if err := s.Pin(context.Background(), "e/hello", true); err != nil {
		t.Fatal(err)
	}
	s.later(24 * time.Hour)
	l = s.refresh()
	contains(t, s.holds(l.Items[0], l.Sources), "pinned")
	if err := s.Pin(context.Background(), "e/hello", false); err != nil {
		t.Fatal(err)
	}
	s.Refresh(context.Background())
	if op := s.wait(); !op.Automatic || op.Version != "1.2.0" || op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	if len(s.notices("updated")) != 1 {
		t.Error("an automatic update must be told")
	}
}

// "Sandboxed" is a promise about what gets installed: a build for this server beside the WebAssembly
// one must not be taken instead, and leaving the sandbox is more, whatever the list of permissions says.
func TestIndexSandbox(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	perms := []component.Permission{{Name: "internet", Values: []string{"api.example.com"}}}
	r.add(release{version: "1.1.0", signer: pub, perms: perms})
	both := r.add(release{version: "1.0.0", signer: pub, perms: perms})
	native := &r.doc.Components[0].Versions[0]
	wasm := Package{Platforms: []string{component.WasmPlatform}, SHA256: strings.Repeat("ab", 32), Size: 100}
	both.Packages = append(both.Packages, wasm)
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()

	d, err := s.Get(context.Background(), "e/hello", "")
	if err != nil {
		t.Fatal(err)
	}
	if v := d.Versions[1]; !slices.Contains(v.Platforms, component.WasmPlatform) || v.SHA256 != wasm.SHA256 {
		t.Errorf("it is shown as sandboxed, and %s would be installed: %+v", v.SHA256, v)
	}

	// The same bytes listed twice: the entry that is right does not cover for the one that says sandboxed.
	c := &component.CheckedPackage{SHA256: native.Packages[0].SHA256}
	c.Manifest.ID, c.Manifest.Kind, c.Manifest.Version, c.Manifest.Run.Mode = "e/hello", "egress", native.Version, component.ModeProcess
	twice := *native
	twice.Packages = append(slices.Clone(native.Packages), Package{Platforms: wasm.Platforms, SHA256: c.SHA256, Size: 100})
	if _, err := Match(c, r.doc.Components[0], twice, r.doc.Publishers["acme"]); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Errorf("a program listed as WebAssembly as well: %v", err)
	}

	in := Installed{Release: Release{Version: "1.0.0", SHA256: wasm.SHA256, Key: pub.Key.String(), Permissions: perms, Sandboxed: true}, Index: "test", PublisherID: "acme"}
	s.Service.mu.Lock()
	in.Source = s.sources[0].src.id()
	s.Service.mu.Unlock()
	if err := s.put(context.Background(), kindInstalled, "e/hello", in); err != nil {
		t.Fatal(err)
	}
	l := s.list()
	it := l.Items[0]
	if !it.Update || len(it.Latest.New) != 1 || it.Latest.New[0].Name != LeavesSandbox {
		t.Fatalf("a program instead of WebAssembly is more: %+v", it.Latest)
	}
	contains(t, s.holds(it, l.Sources), "asks for more")
	in.Sandboxed = false
	if err := s.put(context.Background(), kindInstalled, "e/hello", in); err != nil {
		t.Fatal(err)
	}
	if n := s.item("e/hello").Latest.New; len(n) != 0 {
		t.Errorf("a program after a program asks for nothing new: %+v", n)
	}
}

// With no index at all, the answer says so and what to do, and does not send anybody to an empty list.
func TestIndexNone(t *testing.T) {
	s := newServer(t, "official")
	_, err := s.Get(context.Background(), "e/hello", "")
	var p *Problem
	if !errors.As(err, &p) || p.Code != "no_index" {
		t.Fatalf("%v", err)
	}
	contains(t, p.Detail, "not published yet", "component.index.urls", "kild components packages add")
}

// Edge case 11.
func TestPublisherKeyChange(t *testing.T) {
	old, next := signer(t), signer(t)
	r := newRepo(t, "test", old)
	bin := program(t, false)
	r.add(release{version: "1.0.0", signer: old, bin: bin})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	s.install("1.0.0")
	r.doc.Components[0].Versions[0].Key = old.Key.String() // build does this once the publisher has another key
	r.add(release{version: "1.1.0", signer: next, bin: bin})
	from, to := old.Key.String(), next.Key.String()
	with := func(c ...KeyChange) Item {
		t.Helper()
		r.doc.Publishers["acme"] = Publisher{Name: "Acme", Key: to, KeyChanges: c}
		r.publish(s.now)
		s.refresh()
		return s.item("e/hello")
	}
	version := func() VersionView {
		d, err := s.Get(context.Background(), "e/hello", "")
		if err != nil {
			t.Fatal(err)
		}
		return d.Versions[0]
	}
	if with(); version().BlockedTag != "Key changed" {
		t.Fatalf("without proof: %+v", version())
	}
	forged := string(next.Sign(KeyStatement("acme", from, to), ""))
	if with(KeyChange{From: from, To: to, Signature: forged}); version().BlockedTag != "Key changed" {
		t.Fatal("signed by the new key proves nothing")
	}
	other := string(old.Sign(KeyStatement("somebody", from, to), ""))
	if with(KeyChange{From: from, To: to, Signature: other}); version().BlockedTag != "Key changed" {
		t.Fatal("a statement for another publisher proves nothing")
	}
	// Anybody can sign that their key was followed by a known one. That proves nothing about their own packages.
	thief := signer(t)
	tk := thief.Key.String()
	r.doc.Publishers["acme"] = Publisher{Name: "Acme", Key: from, KeyChanges: []KeyChange{{From: tk, To: from, Reviewed: "Fine.", Signature: string(thief.Sign(KeyStatement("acme", tk, from), ""))}}}
	r.doc.Components[0].Versions[len(r.doc.Components[0].Versions)-1].Key = tk
	r.publish(s.now)
	s.refresh()
	if v := version(); v.BlockedTag != "Key changed" || v.KeyID != thief.Key.KeyID() {
		t.Fatalf("a key that hands over to theirs: %+v", v)
	}
	r.doc.Components[0].Versions[len(r.doc.Components[0].Versions)-1].Key = ""
	if i := with(KeyChange{From: from, To: to, Reviewed: "Called them."}); i.KeyChanged != "Called them." || version().Blocked != "" {
		t.Fatalf("reviewed: %+v", i)
	} else if l := s.list(); !strings.Contains(s.holds(l.Items[0], l.Sources), "key was replaced") {
		t.Error("a reviewed key is never taken automatically")
	}
	i := with(KeyChange{From: from, To: to, Signature: string(old.Sign(KeyStatement("acme", from, to), ""))})
	if i.KeyChanged != "" || version().Blocked != "" {
		t.Fatalf("signed by the old key: %+v", i)
	}
	if op := s.install("1.1.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	// The older version, signed with the old key, still installs, and stays because it was picked on purpose.
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}
	in, _ := s.installed(context.Background())
	p := s.sources[0].doc.Publishers["acme"]
	if _, ok := follows(&Installed{Release: Release{Key: to}}, p, "acme", &Version{Key: from}); ok {
		t.Error("a version by the replaced key that never ran here")
	}
	if _, ok := follows(in[0], p, "acme", &Version{}); !ok {
		t.Error("forwards again")
	}
	if in := s.item("e/hello").Installed; !in.Pinned || in.Error != "" {
		t.Errorf("%+v", in)
	}
}

func TestKeyChanges(t *testing.T) {
	a, b, c := signer(t), signer(t), signer(t)
	hand := func(from, to *component.MinisignSigner, reviewed string) KeyChange {
		k := KeyChange{From: from.Key.String(), To: to.Key.String(), Reviewed: reviewed}
		if reviewed == "" {
			k.Signature = string(from.Sign(KeyStatement("acme", k.From, k.To), ""))
		}
		return k
	}
	// Changed and changed back, then on.
	p := Publisher{Key: c.Key.String(), KeyChanges: []KeyChange{hand(a, b, ""), hand(b, a, ""), hand(a, c, "")}}
	for _, from := range []*component.MinisignSigner{a, b, c} {
		if words, ok := p.leads("acme", from.Key.String(), c.Key.String()); !ok || words != "" {
			t.Errorf("%s: %q %v", from.Key.KeyID(), words, ok)
		}
	}
	if _, ok := p.leads("acme", c.Key.String(), a.Key.String()); ok {
		t.Error("nobody handed over from the last key")
	}
	// One step without the old key's word is said, however many follow, unless there is a way without it.
	p.KeyChanges = []KeyChange{hand(a, b, "Called them."), hand(b, c, "")}
	if words, ok := p.leads("acme", a.Key.String(), c.Key.String()); !ok || words != "Called them." {
		t.Errorf("%q %v", words, ok)
	}
	p.KeyChanges = append(p.KeyChanges, hand(a, c, ""))
	if words, ok := p.leads("acme", a.Key.String(), c.Key.String()); !ok || words != "" {
		t.Errorf("%q %v", words, ok)
	}
}

// Swapped between check and install: the bytes are compared again while they are put in place.
func TestIndexSwappedPackage(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	evil := filepath.Join(t.TempDir(), "evil.kpkg")
	if err := os.WriteFile(evil, build(t, release{version: "1.0.0", signer: pub, bin: []byte("evil")}), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := r.doc.Components[0].Versions[0].Packages[0].SHA256
	if _, err := s.host.PlacePackage(context.Background(), evil, sum, "e-hello.test.kpkg"); !errors.Is(err, component.ErrInvalidPackage) {
		t.Fatalf("got %v", err)
	}
	s.nothingInstalled()

	// The installed file replaced on disk is not loaded: the pin is for the bytes, and nobody trusts the key.
	s.install("1.0.0")
	file := filepath.Join(s.host.PackagesDir(), s.item("e/hello").Installed.File)
	evilBytes, _ := os.ReadFile(evil)
	if err := os.WriteFile(file, evilBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if p := s.host.RescanPackages(context.Background()); p[0].State != component.PackageRejected {
		t.Errorf("%+v", p[0])
	}
	contains(t, s.item("e/hello").Installed.Error, "does not trust")
}

func TestIndexConcurrentInstalls(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	s := newServer(t, r.url())
	r.publish(s.now)
	s.refresh()
	consent := s.item("e/hello").Latest.Consent
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for range 8 {
		wg.Go(func() {
			_, err := s.Install(context.Background(), "e/hello", Request{Consent: consent})
			var p *Problem
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				started++
			} else if !errors.As(err, &p) || p.Code != "already_running" && p.Code != "already_installed" {
				t.Errorf("%v", err)
			}
		})
	}
	wg.Wait()
	if started != 1 {
		t.Errorf("%d installations started, want one", started)
	}
	if op := s.wait(); op.Phase != PhaseDone {
		t.Fatalf("%+v", op)
	}

	// Nor while its file is removed or replaced.
	release, err := s.Hold("e/hello")
	if err != nil {
		t.Fatal(err)
	}
	s.refusedInstall(Request{Consent: consent}, "already_running")
	if _, err := s.Hold("e/hello"); err == nil {
		t.Error("two removals at once")
	}
	release()

	// Another component's installation scans the folders and clears old copies meanwhile. Neither may touch this one.
	ctx := context.Background()
	in, _ := s.installed(ctx)
	file := filepath.Join(s.host.PackagesDir(), in[0].File)
	beside := filepath.Join(t.TempDir(), "p.kpkg")
	data, err := os.ReadFile(file)
	if err := errors.Join(err, os.WriteFile(beside, data, 0o600)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				s.host.RescanPackages(ctx)
				s.pruneKept(ctx)
			}
		}
	})
	for range 5 {
		if _, err := s.host.CheckPackage(beside); err != nil {
			t.Errorf("a scan disturbed the check: %v", err)
		}
		rec, err := s.begin(ctx, "e/hello", true, func(in *Installed) { in.Pending = &Release{Version: "9.0.0", SHA256: strings.Repeat("ab", 32)} })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(s.Service.dir, "kept", rec.SHA256+component.PackageExt)); err != nil {
			t.Errorf("the way back is gone: %v", err)
		}
		if _, err := s.edit(ctx, "e/hello", false, unpend); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	wg.Wait()
}

// ---- the network ----

// site serves files from memory over TLS and counts requests.
type site struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string]http.HandlerFunc
}

func newSite(t *testing.T) *site {
	s := &site{files: map[string]http.HandlerFunc{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		f := s.files[r.URL.Path]
		s.mu.Unlock()
		if f == nil {
			http.NotFound(w, r)
			return
		}
		f(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *site) serve(path string, f http.HandlerFunc) { s.mu.Lock(); s.files[path] = f; s.mu.Unlock() }

// trusts is the index's client with the test server's certificate in place of the address guard.
func (s *site) trusts(cfg *config.Resolver) *http.Client {
	c := client(cfg)
	c.Transport = s.Client().Transport
	return c
}

func bytesOf(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(b) }
}

// overHTTP serves the repo's files as they are now.
func (r *repo) overHTTP(s *site) {
	for _, f := range []string{FileName, SigName} {
		b, _ := os.ReadFile(filepath.Join(r.dir, f))
		s.serve("/"+f, bytesOf(b))
	}
}

// Edge case 10: no network means the last list with its age, and installing from a folder.
func TestIndexOffline(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	v := r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	web := newSite(t)
	pkg := filepath.Join(r.dir, "packages", v.Packages[0].SHA256+component.PackageExt)
	data, _ := os.ReadFile(pkg)
	web.serve("/hello.kpkg", bytesOf(data))
	v.Packages[0].URLs = []string{web.URL + "/hello.kpkg"}
	s := newServer(t, "")
	s.halt()
	s.client = web.trusts
	s.set("component.index.urls", web.URL+"/index.json "+r.key.Key.String())
	s.boot()
	if src := s.list().Sources[0]; src.State != StateEmpty {
		t.Fatalf("%+v", src)
	}
	r.publish(s.now)
	r.overHTTP(web)
	if src := s.refresh().Sources[0]; src.State != StateReady {
		t.Fatalf("%+v", src)
	}
	seen := s.now
	web.Close()
	s.later(3 * 24 * time.Hour)
	l := s.refresh()
	src := l.Sources[0]
	if len(l.Items) != 1 || src.State != StateReady || src.Error == "" || src.Refused || !src.CheckedAt.Equal(seen) {
		t.Fatalf("%+v", src)
	}
	op := s.install("1.0.0")
	contains(t, op.Error, "could not be downloaded", "component.index.mirror", v.Packages[0].SHA256)
	s.nothingInstalled()
	s.set("component.index.mirror", filepath.Dir(pkg))
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("from a folder: %+v", op)
	}
}

func TestIndexDownloads(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	v := r.add(release{version: "1.0.0", signer: pub, bin: program(t, false)})
	good, _ := os.ReadFile(filepath.Join(r.dir, "packages", v.Packages[0].SHA256+component.PackageExt))
	if err := os.RemoveAll(filepath.Join(r.dir, "packages")); err != nil {
		t.Fatal(err)
	}
	web := newSite(t)
	s := newServer(t, r.url())
	s.halt()
	s.client = web.trusts
	s.boot()
	with := func(paths ...string) {
		t.Helper()
		v.Packages[0].URLs = nil
		for _, p := range paths {
			v.Packages[0].URLs = append(v.Packages[0].URLs, web.URL+p)
		}
		r.publish(s.now)
		s.refresh()
	}

	// A server that never stops sending is cut off at the size the index signed.
	var sent atomic.Int64
	web.serve("/endless", func(w http.ResponseWriter, _ *http.Request) {
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for sent.Store(0); sent.Load() < 1<<30; sent.Add(int64(len(chunk))) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	with("/endless")
	op := s.install("1.0.0")
	contains(t, op.Error, "or more", v.Packages[0].SHA256)
	if sent.Load() >= 1<<30 {
		t.Error("the whole gigabyte was read")
	}

	// One that stalls is given up; the next address is tried.
	s.set("component.index.stall_timeout", 1000)
	web.serve("/stalls", func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write(good[:100])
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	})
	with("/stalls", "/gone")
	contains(t, s.install("1.0.0").Error, "component.index.stall_timeout", "404")

	// Canceled while it downloads: nothing stays.
	s.set("component.index.stall_timeout", 60_000)
	d, _ := s.Get(context.Background(), "e/hello", "")
	if _, err := s.Install(context.Background(), "e/hello", Request{Consent: d.Latest.Consent}); err != nil {
		t.Fatal(err)
	}
	if err := s.Cancel("e/hello"); err != nil {
		t.Fatal(err)
	}
	if op := s.wait(); op.Phase != PhaseCanceled {
		t.Fatalf("%+v", op)
	}
	s.nothingInstalled()

	// Redirects are followed on https only, and not for ever.
	web.serve("/plain", func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "http://127.0.0.1/x", http.StatusFound)
	})
	with("/plain")
	contains(t, s.install("1.0.0").Error, "not a plain https address")
	web.serve("/loop", func(w http.ResponseWriter, req *http.Request) { http.Redirect(w, req, "/loop", http.StatusFound) })
	with("/loop")
	contains(t, s.install("1.0.0").Error, "component.index.max_redirects")

	web.serve("/moved", func(w http.ResponseWriter, req *http.Request) { http.Redirect(w, req, "/good", http.StatusFound) })
	web.serve("/good", bytesOf(good))
	with("/gone", "/moved")
	if op := s.install("1.0.0"); op.Phase != PhaseDone {
		t.Fatalf("the second address has it: %+v", op)
	}
}

// Neither an index nor a redirect may point the server at itself or its network.
func TestIndexInternalAddress(t *testing.T) {
	web := newSite(t)
	s := newServer(t, web.URL+"/index.json "+signer(t).Key.String())
	contains(t, s.refresh().Sources[0].Error, "private or reserved address", "outbound.allowed_hosts")

	c := client(s.cfg)
	c.Transport = first{c.Transport, web.URL}
	res, err := c.Get("https://public.example/start")
	if err == nil {
		_ = res.Body.Close()
	}
	var blocked *outbound.BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("a redirect to %s was followed: %v", web.URL, err)
	}
}

// first answers for public.example with a redirect and lets the guarded transport do the rest.
type first struct {
	next http.RoundTripper
	to   string
}

func (f first) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "public.example" {
		return f.next.RoundTrip(r)
	}
	return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {f.to}}, Body: http.NoBody, Request: r}, nil
}

// Mix and match: a list from one moment with the signature from another is not a list, even when a proxy caches them apart.
func TestIndexMixAndMatch(t *testing.T) {
	pub := signer(t)
	r := newRepo(t, "test", pub)
	r.add(release{version: "1.0.0", signer: pub})
	web := newSite(t)
	s := newServer(t, "")
	s.halt()
	s.client = web.trusts
	s.set("component.index.urls", web.URL+"/index.json "+r.key.Key.String())
	s.boot()
	r.publish(s.now)
	r.overHTTP(web)
	s.refresh()
	oldSig, _ := os.ReadFile(filepath.Join(r.dir, SigName))
	r.publish(s.now)
	r.overHTTP(web)
	newSig, _ := os.ReadFile(filepath.Join(r.dir, SigName))
	web.serve("/"+SigName, bytesOf(oldSig))
	if src := s.refresh().Sources[0]; !src.Refused || src.Version != 1 {
		t.Fatalf("%+v", src)
	}
	// Released in between the two requests: read again once, then it fits.
	asked := 0
	web.serve("/"+SigName, func(w http.ResponseWriter, _ *http.Request) {
		if asked++; asked == 1 {
			_, _ = w.Write(oldSig)
			return
		}
		_, _ = w.Write(newSig)
	})
	if src := s.refresh().Sources[0]; src.Error != "" || src.Version != 2 {
		t.Fatalf("%+v", src)
	}
}

// ---- the settings ----

// A lost copy or a clock that was ahead must not put off the next check, and with it a warning.
func TestIndexDue(t *testing.T) {
	r := newRepo(t, "test", nil)
	s := newServer(t, r.url())
	if s.due() != 0 {
		t.Error("never read: now")
	}
	r.publish(s.now)
	s.refresh()
	if d := s.due(); d < 23*time.Hour || d > 24*time.Hour {
		t.Errorf("just read: %s", d)
	}
	s.later(-40 * 24 * time.Hour)
	if s.due() != 0 {
		t.Error("read in the future: now")
	}
	s.later(40 * 24 * time.Hour)
	s.halt()
	if err := os.RemoveAll(filepath.Join(s.Service.dir, s.sources[0].src.id())); err != nil {
		t.Fatal(err)
	}
	s.boot()
	if s.due() != 0 {
		t.Error("the copy is gone: now")
	}
}

func TestIndexSources(t *testing.T) {
	k := signer(t).Key.String()
	for in, says := range map[string]string{
		"https://x.example/index.json":                                          "no public key",
		"http://x.example/index.json " + k:                                      "https address",
		"relative/folder " + k:                                                  "https address",
		"https://x.example/index.json RWnotakey":                                "not a minisign",
		"https://x.example/index.json?token=1 " + k:                             "must end with the file",
		"https://x.example/index.json " + k + ", https://y.example/i.json " + k: "twice",
	} {
		if _, err := parseSources(in); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v, want %q", in, err, says)
		}
	}
	srcs, err := parseSources("official,\n https://x.example/index.json " + k)
	if err != nil || len(srcs) != 2 || !srcs[0].Official {
		t.Fatalf("%+v %v", srcs, err)
	}
	// Kild's own index does not exist yet: said, not tried.
	s := newServer(t, "official")
	if src := s.refresh().Sources[0]; src.State != StateNotReady || src.Error != "" {
		t.Errorf("%+v", src)
	}
}
