// Package geoip reads MaxMind DB (MMDB) files for the edge gate's country
// and analytics' ASN (D200). The database is a file the admin supplies
// (geoip.database.path, geoip.asn.path) or one Kild downloads on request
// from DB-IP Lite (download.go, CC BY 4.0, off by default). Nothing here
// talks to a store: the core and the routers open the same files.
//
// A file is read whole into memory (8 to 30 MB) rather than memory mapped,
// so replacing it on disk (Windows locks mapped files) and reading it during
// a swap are both safe. Every new file is verified (the reader's Verify:
// metadata, search tree and data section) before it replaces the one in
// use; a bad file leaves the old reader serving and the error reported.
package geoip

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

// DB is one opened database.
type DB struct {
	r       *maxminddb.Reader
	Path    string
	Type    string    // database_type, like "DBIP-Country-Lite" or "GeoLite2-Country"
	Built   time.Time // build_epoch
	Size    int64
	ModTime time.Time
}

// Open reads and verifies a database file.
func Open(path string) (*DB, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s does not exist; put a MaxMind DB (.mmdb) file there or change the path", path)
		}
		return nil, fmt.Errorf("read %s: %w; check the file's permissions (the Kild service user must read it)", path, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	r, err := maxminddb.OpenBytes(b)
	if err == nil {
		err = r.Verify()
	}
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid MaxMind DB file (%v); download it again, and unpack it if it ends in .gz or .tar.gz", path, err)
	}
	return &DB{r: r, Path: path, Type: r.Metadata.DatabaseType, Built: r.Metadata.BuildTime(), Size: st.Size(), ModTime: st.ModTime()}, nil
}

// Country is the ISO 3166-1 code for ip ("" when unknown).
func (d *DB) Country(ip netip.Addr) string {
	if d == nil || !ip.IsValid() {
		return ""
	}
	var rec struct {
		Country struct {
			ISOCode string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
	}
	if d.r.Lookup(ip.Unmap()).Decode(&rec) != nil {
		return ""
	}
	return rec.Country.ISOCode
}

// ASN is the autonomous system of ip (0 when unknown).
func (d *DB) ASN(ip netip.Addr) (uint, string) {
	if d == nil || !ip.IsValid() {
		return 0, ""
	}
	var rec struct {
		Number uint   `maxminddb:"autonomous_system_number"`
		Org    string `maxminddb:"autonomous_system_organization"`
	}
	if d.r.Lookup(ip.Unmap()).Decode(&rec) != nil {
		return 0, ""
	}
	return rec.Number, rec.Org
}

// Status is what the settings page shows of one database file.
type Status struct {
	Path    string    `json:"path"`
	Loaded  bool      `json:"loaded" doc:"A database is in use (perhaps an older one, when error is set)."`
	Type    string    `json:"type,omitempty" doc:"The database's edition, like DBIP-Country-Lite."`
	Built   time.Time `json:"built,omitzero"`
	Size    int64     `json:"size,omitempty"`
	Error   string    `json:"error,omitempty" doc:"Why the file on disk is not in use: what, why and how to fix it."`
	Checked time.Time `json:"checked,omitzero"`
}

// Watcher keeps a database open and reloads it when the file changes
// (size or modification time), at most once per interval. A file that
// fails to open leaves the previous database in use.
type Watcher struct {
	path     string
	interval time.Duration
	now      func() time.Time
	db       atomic.Pointer[DB]
	mu       sync.Mutex // one reload at a time
	checked  atomic.Int64
	errMsg   atomic.Pointer[string]
}

// NewWatcher opens path now (an error is kept in Status, not returned).
func NewWatcher(path string, interval time.Duration) *Watcher {
	w := &Watcher{path: path, interval: interval, now: time.Now}
	w.reload()
	return w
}

// DB is the database in use, after a reload when the file changed and the
// interval passed (nil: none could be opened yet).
func (w *Watcher) DB() *DB {
	if w == nil {
		return nil
	}
	if n := w.now().UnixNano(); n-w.checked.Load() >= int64(w.interval) {
		w.reload()
	}
	return w.db.Load()
}

func (w *Watcher) reload() {
	if !w.mu.TryLock() {
		return // another request is reloading; use what is there
	}
	defer w.mu.Unlock()
	w.checked.Store(w.now().UnixNano())
	cur := w.db.Load()
	st, err := os.Stat(w.path)
	if err == nil && cur != nil && st.Size() == cur.Size && st.ModTime().Equal(cur.ModTime) {
		return
	}
	db, err := Open(w.path)
	if err != nil {
		msg := err.Error()
		if cur != nil {
			msg += fmt.Sprintf("; still using the database loaded before (%s, built %s)", cur.Type, cur.Built.Format("2006-01-02"))
		}
		w.errMsg.Store(&msg)
		return
	}
	w.errMsg.Store(nil)
	w.db.Store(db)
}

// Status reports the database in use and the last error.
func (w *Watcher) Status() Status {
	s := Status{Path: w.path, Checked: time.Unix(0, w.checked.Load())}
	if db := w.db.Load(); db != nil {
		s.Loaded, s.Type, s.Built, s.Size = true, db.Type, db.Built, db.Size
	}
	if e := w.errMsg.Load(); e != nil {
		s.Error = *e
	}
	return s
}

var (
	sharedMu sync.Mutex
	shared   = map[string]*Watcher{}
)

// Shared is the process's watcher for path, so every route of a router uses
// one copy of a database ("" gives nil).
func Shared(path string, interval time.Duration) *Watcher {
	if path == "" {
		return nil
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	w := shared[path]
	if w == nil {
		w = NewWatcher(path, interval)
		shared[path] = w
	}
	return w
}
