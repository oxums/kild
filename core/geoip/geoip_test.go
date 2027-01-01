package geoip

import (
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
