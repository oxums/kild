package geoip

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testDB(t *testing.T, dir, name, typ string, m map[netip.Prefix]string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := WriteTestDB(p, typ, m, 0, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	return p
}

// Edge case 14 (first half): no file: an error that names the path and the fix.
func TestGeoIPMissing(t *testing.T) {
	w := NewWatcher(filepath.Join(t.TempDir(), "none.mmdb"), time.Hour)
	if w.DB() != nil {
		t.Fatal("no database")
	}
	st := w.Status()
	if st.Loaded || !strings.Contains(st.Error, "does not exist") || !strings.Contains(st.Error, ".mmdb") {
		t.Fatalf("%+v", st)
	}
	if (*DB)(nil).Country(netip.MustParseAddr("192.0.2.1")) != "" {
		t.Fatal("a nil DB answers nothing")
	}
}

// Edge case 14 (second half): replaced by a broken file while running: the
// old reader stays and the status says so; a good file then replaces it.
func TestGeoIPReloadKeepsOld(t *testing.T) {
	dir := t.TempDir()
	p := testDB(t, dir, "c.mmdb", "DBIP-Country-Lite", map[netip.Prefix]string{netip.MustParsePrefix("192.0.2.0/24"): "DE"})
	w := NewWatcher(p, 0)
	if got := w.DB().Country(netip.MustParseAddr("192.0.2.7")); got != "DE" {
		t.Fatalf("country %q", got)
	}
	if got := w.DB().Country(netip.MustParseAddr("::ffff:192.0.2.7")); got != "DE" {
		t.Fatalf("an IPv4-mapped address: %q", got)
	}
	if got := w.DB().Country(netip.MustParseAddr("198.51.100.1")); got != "" {
		t.Fatalf("not in the file: %q", got)
	}
	if err := os.WriteFile(p, []byte("not a database at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := w.DB().Country(netip.MustParseAddr("192.0.2.7")); got != "DE" {
		t.Fatalf("the old reader must keep serving, got %q", got)
	}
	st := w.Status()
	if !st.Loaded || !strings.Contains(st.Error, "not a valid MaxMind DB") || !strings.Contains(st.Error, "still using") {
		t.Fatalf("%+v", st)
	}
	time.Sleep(10 * time.Millisecond) // a new modification time
	testDB(t, dir, "c.mmdb", "DBIP-Country-Lite", map[netip.Prefix]string{netip.MustParsePrefix("192.0.2.0/24"): "FR"})
	if got := w.DB().Country(netip.MustParseAddr("192.0.2.7")); got != "FR" {
		t.Fatalf("the fixed file must be picked up, got %q", got)
	}
	if w.Status().Error != "" {
		t.Fatal("and the error cleared")
	}
}

func gz(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	return b.Bytes()
}

// Downloads: last month's file when this month's is not out, progress, a
// sidecar with the version, Check finds an update, Remove clears it, and a
// half-finished run's .part is cleaned up. No real network: a fake DB-IP.
func TestDownload(t *testing.T) {
	src := t.TempDir()
	country := gz(t, testDB(t, src, "c.mmdb", "DBIP-Country-Lite", map[netip.Prefix]string{netip.MustParsePrefix("192.0.2.0/24"): "DE"}))
	asnAsCountry := country // the wrong database for the asn row
	published := map[string][]byte{"/dbip-country-lite-2026-11.mmdb.gz": country, "/dbip-asn-lite-2026-12.mmdb.gz": asnAsCountry}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := published[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	dir := t.TempDir()
	m := NewManager(dir)
	m.Base = srv.URL + "/"
	m.Now = func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) }
	_ = os.WriteFile(filepath.Join(dir, "dbip-country-lite.mmdb.part"), []byte("half"), 0o644)
	if err := m.DownloadSync(context.Background(), "country"); err != nil {
		t.Fatal(err)
	}
	s, _ := m.Get("country")
	if s.State != "installed" || s.Version != "2026-11" || s.Type != "DBIP-Country-Lite" || s.Size == 0 {
		t.Fatalf("%+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "dbip-country-lite.mmdb.part")); err == nil {
		t.Fatal("the .part file must be gone")
	}
	// December's file comes out: Check offers an update.
	published["/dbip-country-lite-2026-12.mmdb.gz"] = country
	if s, err := m.Check(context.Background(), "country"); err != nil || s.State != "update" || s.Latest != "2026-12" {
		t.Fatalf("%+v %v", s, err)
	}
	if got := m.Stale(); len(got) != 1 || got[0] != "country" {
		t.Fatalf("stale %v", got)
	}
	// The wrong database: refused, nothing installed, the row says why.
	err := m.DownloadSync(context.Background(), "asn")
	if err == nil || !strings.Contains(err.Error(), "wrong database") {
		t.Fatalf("%v", err)
	}
	if s, _ := m.Get("asn"); s.State != "failed" || s.Problem == nil || s.Problem.Fix == "" {
		t.Fatalf("%+v", s)
	}
	if err := m.Remove("country"); err != nil {
		t.Fatal(err)
	}
	if s, _ := m.Get("country"); s.State != "missing" {
		t.Fatalf("%+v", s)
	}
	// Nothing published at all: what, why and fix.
	delete(published, "/dbip-country-lite-2026-11.mmdb.gz")
	delete(published, "/dbip-country-lite-2026-12.mmdb.gz")
	err = m.DownloadSync(context.Background(), "country")
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "geoip.database.path") {
		t.Fatalf("%v", err)
	}
}

// No internet: the problem names the network and the way around it.
func TestDownloadOffline(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Base = "http://127.0.0.1:1/"
	err := m.DownloadSync(context.Background(), "country")
	if err == nil || !strings.Contains(err.Error(), "could not reach") || !strings.Contains(err.Error(), "geoip.database.path") {
		t.Fatalf("%v", err)
	}
	if m.Download("city") == nil {
		t.Fatal("an unknown edition")
	}
}
