package geoip

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DB-IP Lite downloads (owner's answer to Q3, 2026-12-20): one click per
// database, nothing until an admin asks, a monthly refresh only when
// geoip.dbip.auto_update is on. DB-IP publishes the Lite databases monthly
// under CC BY 4.0, asking for a link back on pages that show results
// (https://db-ip.com/db/lite.php): Kild shows Attribution next to the list
// and wherever countries appear. Files are
// https://download.db-ip.com/free/dbip-<edition>-lite-YYYY-MM.mmdb.gz; the
// current month's file may not exist yet in its first days, so a 404 falls
// back to the month before.

// Attribution is what DB-IP asks pages using its data to show.
const (
	AttributionText = "IP Geolocation by DB-IP"
	AttributionURL  = "https://db-ip.com"
	License         = "CC BY 4.0"
	LicenseURL      = "https://creativecommons.org/licenses/by/4.0/"
)

// Edition is a database Kild can download.
type Edition struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	File        string `json:"file"`
	ApproxBytes int64  `json:"approxBytes" doc:"About how much is downloaded (compressed)."`
	urlName     string
	typeWord    string // database_type must contain it
}

// Editions are the DB-IP Lite databases on offer. shortcut: no city
// database; nothing in Kild reads cities. Add it when analytics shows them.
var Editions = []Edition{
	{ID: "country", Name: "Country", Description: "The country of an address: country conditions in router rules, and analytics' countries.",
		File: "dbip-country-lite.mmdb", ApproxBytes: 8 << 20, urlName: "country", typeWord: "country"},
	{ID: "asn", Name: "Network (ASN)", Description: "The network an address belongs to: analytics' counting filters by ASN.",
		File: "dbip-asn-lite.mmdb", ApproxBytes: 9 << 20, urlName: "asn", typeWord: "asn"},
}

// DBProblem is a failure with what happened, why and how to fix it.
type DBProblem struct {
	What string `json:"what"`
	Why  string `json:"why,omitempty"`
	Fix  string `json:"fix,omitempty"`
}

func (p *DBProblem) Error() string { return p.What + ": " + p.Why + ". " + p.Fix }

// DBState is one edition's row on the settings page.
type DBState struct {
	Edition
	State   string     `json:"state" enum:"missing,downloading,installed,update,failed"`
	Done    int64      `json:"done,omitempty" doc:"downloading: bytes received."`
	Total   int64      `json:"total,omitempty" doc:"downloading: bytes expected (0: unknown)."`
	Version string     `json:"version,omitempty" doc:"installed: the month it was published, YYYY-MM."`
	Latest  string     `json:"latest,omitempty" doc:"update: the newer month on offer."`
	Type    string     `json:"type,omitempty" doc:"installed: database_type."`
	Built   time.Time  `json:"built,omitzero"`
	Size    int64      `json:"size,omitempty" doc:"installed: bytes on disk."`
	Path    string     `json:"path"`
	Problem *DBProblem `json:"problem,omitempty" doc:"failed: what happened, why and how to fix it."`
}

type sidecar struct {
	Version    string    `json:"version"`
	Downloaded time.Time `json:"downloaded"`
	Latest     string    `json:"latest,omitempty"`
}

type progress struct {
	done, total int64
	cancel      context.CancelFunc
}

// Manager downloads and removes editions under Dir.
type Manager struct {
	Dir      string
	Base     string // URL prefix; default https://download.db-ip.com/free/
	Client   *http.Client
	MaxBytes int64 // largest unpacked file accepted (a gzip bomb stops here)
	Now      func() time.Time
	Changed  func() // called (throttled by the caller) when a row changes

	mu      sync.Mutex
	running map[string]*progress
	failed  map[string]*DBProblem
	meta    map[string]*DB // by path: the last file read, reused while size and time match
}

// NewManager makes a manager for dir.
func NewManager(dir string) *Manager {
	return &Manager{Dir: dir, Base: "https://download.db-ip.com/free/", Client: &http.Client{Timeout: 10 * time.Minute},
		MaxBytes: 512 << 20, Now: time.Now, running: map[string]*progress{}, failed: map[string]*DBProblem{}}
}

func edition(id string) (Edition, bool) {
	for _, e := range Editions {
		if e.ID == id {
			return e, true
		}
	}
	return Edition{}, false
}

// Path is where an edition is (or would be) installed.
func (m *Manager) Path(id string) string {
	e, _ := edition(id)
	return filepath.Join(m.Dir, e.File)
}

func (m *Manager) changed() {
	if m.Changed != nil {
		m.Changed()
	}
}

func (m *Manager) readSidecar(e Edition) sidecar {
	var sc sidecar
	if b, err := os.ReadFile(filepath.Join(m.Dir, e.File+".json")); err == nil {
		_ = json.Unmarshal(b, &sc)
	}
	return sc
}

// List is every edition's state.
func (m *Manager) List() []DBState {
	out := make([]DBState, 0, len(Editions))
	for _, e := range Editions {
		out = append(out, m.state(e))
	}
	return out
}

// Get is one edition's state.
func (m *Manager) Get(id string) (DBState, error) {
	e, ok := edition(id)
	if !ok {
		return DBState{}, fmt.Errorf("no database %q; use one of country, asn", id)
	}
	return m.state(e), nil
}

func (m *Manager) state(e Edition) DBState {
	s := DBState{Edition: e, State: "missing", Path: filepath.Join(m.Dir, e.File)}
	m.mu.Lock()
	p, fail := m.running[e.ID], m.failed[e.ID]
	if p != nil {
		s.State, s.Done, s.Total = "downloading", p.done, p.total
	}
	m.mu.Unlock()
	if st, err := os.Stat(s.Path); err == nil && p == nil {
		sc := m.readSidecar(e)
		s.State, s.Size, s.Version = "installed", st.Size(), sc.Version
		if db := m.cached(s.Path, st); db != nil {
			s.Type, s.Built = db.Type, db.Built
		}
		if sc.Latest != "" && sc.Latest > sc.Version {
			s.State, s.Latest = "update", sc.Latest
		}
	}
	if fail != nil && p == nil {
		s.State, s.Problem = "failed", fail
	}
	return s
}

// cached opens path once per version of the file (verifying is a full read).
func (m *Manager) cached(path string, st os.FileInfo) *DB {
	m.mu.Lock()
	db := m.meta[path]
	m.mu.Unlock()
	if db != nil && db.Size == st.Size() && db.ModTime.Equal(st.ModTime()) {
		return db
	}
	db, err := Open(path)
	if err != nil {
		return nil
	}
	m.mu.Lock()
	if m.meta == nil {
		m.meta = map[string]*DB{}
	}
	m.meta[path] = db
	m.mu.Unlock()
	return db
}

func month(t time.Time) string { return t.UTC().Format("2006-01") }

func (m *Manager) url(e Edition, mon string) string {
	return m.Base + "dbip-" + e.urlName + "-lite-" + mon + ".mmdb.gz"
}

// ErrBusy: the edition is downloading already.
var ErrBusy = errors.New("this database is downloading already; wait for it to finish or cancel it")

// Download fetches an edition now, in the background; progress shows in
// List. A second call while one runs is ErrBusy.
func (m *Manager) Download(id string) error {
	e, ok := edition(id)
	if !ok {
		return fmt.Errorf("no database %q; use one of country, asn", id)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	if m.running[id] != nil {
		m.mu.Unlock()
		cancel()
		return ErrBusy
	}
	p := &progress{cancel: cancel}
	m.running[id] = p
	delete(m.failed, id)
	m.mu.Unlock()
	m.changed()
	go func() {
		err := m.fetch(ctx, e, p)
		m.mu.Lock()
		delete(m.running, id)
		var pr *DBProblem
		if errors.As(err, &pr) {
			m.failed[id] = pr
		} else if err != nil {
			m.failed[id] = &DBProblem{What: "Downloading " + e.Name + " failed", Why: err.Error(), Fix: "Try again; if it keeps failing, put a .mmdb file at " + m.Path(id) + " yourself"}
		}
		m.mu.Unlock()
		cancel()
		m.changed()
	}()
	return nil
}

// Cancel stops a running download.
func (m *Manager) Cancel(id string) {
	m.mu.Lock()
	if p := m.running[id]; p != nil {
		p.cancel()
	}
	m.mu.Unlock()
}

// DownloadSync is Download that waits (for tests and the CLI's --wait).
func (m *Manager) DownloadSync(ctx context.Context, id string) error {
	if err := m.Download(id); err != nil {
		return err
	}
	for {
		m.mu.Lock()
		running, fail := m.running[id] != nil, m.failed[id]
		m.mu.Unlock()
		if !running {
			if fail != nil {
				return fail
			}
			return nil
		}
		select {
		case <-ctx.Done():
			m.Cancel(id)
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func explainNet(e Edition, err error) *DBProblem {
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		return &DBProblem{What: "Downloading " + e.Name + " was cancelled", Fix: "Download it again when you are ready"}
	case errors.As(err, &dns):
		return &DBProblem{What: "Kild could not reach download.db-ip.com", Why: "the name does not resolve (" + dns.Err + "): this server may have no internet access or no DNS",
			Fix: "Check the server's network (curl -I https://download.db-ip.com/free/), or download the .mmdb file elsewhere and set geoip.database.path"}
	default:
		return &DBProblem{What: "Kild could not reach download.db-ip.com", Why: err.Error(),
			Fix: "Check the server's internet access and any proxy (HTTPS_PROXY), or download the .mmdb file elsewhere and set geoip.database.path"}
	}
}

func explainDisk(path string, err error) *DBProblem {
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return &DBProblem{What: "The disk is full", Why: "writing " + path + " failed: no space left", Fix: "Free some space on the disk holding " + filepath.Dir(path) + " and try again"}
	case errors.Is(err, fs.ErrPermission):
		return &DBProblem{What: "Kild may not write " + filepath.Dir(path), Why: err.Error(), Fix: "Give the Kild service user write access to " + filepath.Dir(path) + " (chown it to that user)"}
	}
	return &DBProblem{What: "Writing " + path + " failed", Why: err.Error(), Fix: "Check the disk and the folder's permissions, then try again"}
}

// get opens this month's file, or last month's when this month's is not out yet.
func (m *Manager) get(ctx context.Context, e Edition) (*http.Response, string, error) {
	now := m.Now()
	var last int
	first := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	for _, mon := range []string{month(first), month(first.AddDate(0, -1, 0))} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url(e, mon), nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Agent", "Kild")
		res, err := m.Client.Do(req)
		if err != nil {
			return nil, "", explainNet(e, err)
		}
		if res.StatusCode == http.StatusOK {
			return res, mon, nil
		}
		_ = res.Body.Close()
		last = res.StatusCode
		if res.StatusCode != http.StatusNotFound {
			break
		}
	}
	return nil, "", &DBProblem{What: "DB-IP did not send " + e.Name, Why: fmt.Sprintf("download.db-ip.com answered %d for this month's and last month's file", last),
		Fix: "Try again later; if it lasts, DB-IP may have moved the files: download the .mmdb file from https://db-ip.com/db/lite.php and set geoip.database.path"}
}

type counter struct {
	r io.Reader
	m *Manager
	p *progress
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.m.mu.Lock()
	c.p.done += int64(n)
	c.m.mu.Unlock()
	return n, err
}

func (m *Manager) fetch(ctx context.Context, e Edition, p *progress) error {
	final := filepath.Join(m.Dir, e.File)
	part := final + ".part"
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return explainDisk(final, err)
	}
	_ = os.Remove(part) // a run that stopped half-way
	res, mon, err := m.get(ctx, e)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	m.mu.Lock()
	p.total = max(res.ContentLength, 0)
	m.mu.Unlock()
	zr, err := gzip.NewReader(&counter{r: res.Body, m: m, p: p})
	if err != nil {
		return &DBProblem{What: "The download is not a gzip file", Why: err.Error(), Fix: "Try again; DB-IP may have sent an error page"}
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return explainDisk(part, err)
	}
	n, err := io.Copy(f, io.LimitReader(zr, m.MaxBytes+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	fail := func(pr *DBProblem) error { _ = os.Remove(part); return pr }
	switch {
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		return fail(explainNet(e, context.Canceled))
	case err != nil && (errors.Is(err, syscall.ENOSPC) || errors.Is(err, fs.ErrPermission)):
		return fail(explainDisk(part, err))
	case err != nil:
		return fail(&DBProblem{What: "The download of " + e.Name + " broke off", Why: err.Error(), Fix: "Try again"})
	case n > m.MaxBytes:
		return fail(&DBProblem{What: "The unpacked file is larger than " + fmt.Sprint(m.MaxBytes>>20) + " MB", Why: "a GeoIP database is far smaller; this is not one", Fix: "Try again later, or raise geoip.download.max_bytes if DB-IP's files really grew"})
	}
	db, err := Open(part)
	if err != nil {
		return fail(&DBProblem{What: "The downloaded file is not a valid database", Why: err.Error(), Fix: "Try again; if it keeps failing, DB-IP may be publishing a broken file this month"})
	}
	if !strings.Contains(strings.ToLower(db.Type), e.typeWord) {
		return fail(&DBProblem{What: "DB-IP sent the wrong database", Why: "expected a " + e.typeWord + " database, got " + db.Type, Fix: "Try again later"})
	}
	if err := os.Rename(part, final); err != nil {
		return fail(explainDisk(final, err))
	}
	sc, _ := json.Marshal(sidecar{Version: mon, Downloaded: m.Now()})
	_ = os.WriteFile(final+".json", sc, 0o644)
	return nil
}

// Remove deletes an installed edition.
func (m *Manager) Remove(id string) error {
	e, ok := edition(id)
	if !ok {
		return fmt.Errorf("no database %q; use one of country, asn", id)
	}
	m.Cancel(id)
	final := filepath.Join(m.Dir, e.File)
	for _, p := range []string{final, final + ".json", final + ".part"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return explainDisk(p, err)
		}
	}
	m.mu.Lock()
	delete(m.failed, id)
	m.mu.Unlock()
	m.changed()
	return nil
}

// Check asks DB-IP whether a newer month than the installed one is out
// (a HEAD request), and records it so the row shows Update.
func (m *Manager) Check(ctx context.Context, id string) (DBState, error) {
	e, ok := edition(id)
	if !ok {
		return DBState{}, fmt.Errorf("no database %q; use one of country, asn", id)
	}
	final := filepath.Join(m.Dir, e.File)
	if _, err := os.Stat(final); err != nil {
		return m.state(e), nil // nothing installed: Download is the action
	}
	mon := month(m.Now())
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, m.url(e, mon), nil)
	if err != nil {
		return DBState{}, err
	}
	req.Header.Set("User-Agent", "Kild")
	res, err := m.Client.Do(req)
	if err != nil {
		return DBState{}, explainNet(e, err)
	}
	_ = res.Body.Close()
	sc := m.readSidecar(e)
	if res.StatusCode == http.StatusOK && mon > sc.Version {
		sc.Latest = mon
		b, _ := json.Marshal(sc)
		_ = os.WriteFile(final+".json", b, 0o644)
		m.changed()
	}
	return m.state(e), nil
}

// Stale reports the installed editions older than this month, for the
// monthly refresh (geoip.dbip.auto_update).
func (m *Manager) Stale() []string {
	var out []string
	for _, e := range Editions {
		if _, err := os.Stat(filepath.Join(m.Dir, e.File)); err == nil && m.readSidecar(e).Version < month(m.Now()) {
			out = append(out, e.ID)
		}
	}
	return out
}
