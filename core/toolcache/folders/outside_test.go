package folders

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// store is a gateway as small as it can be.
func store(t *testing.T) (Client, map[string]string) {
	have := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := strings.LastIndex(r.URL.Path, "/")
		switch b, ok := have[r.URL.Path]; {
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			have[r.URL.Path], have[r.URL.Path[:at]] = string(b), string(b)
		case ok:
			w.Header().Set(KeyHeader, r.URL.Path[at+1:])
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			_, _ = io.WriteString(w, b)
		case have[r.URL.Path[:at]] != "" && r.Header.Get(OlderHeader) != "":
			_, _ = io.WriteString(w, have[r.URL.Path[:at]])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return Client{Base: srv.URL + "/v1/cache/"}, have
}

func TestOutside(t *testing.T) {
	c, have := store(t)
	run := func(lock, file string) (said string, saw string) {
		t.Helper()
		home, dir := t.TempDir(), t.TempDir()
		t.Setenv("CARGO_HOME", filepath.Join(home, "cargo"))
		writeAt(t, filepath.Join(dir, "Cargo.lock"), lock)
		o := Outside{Client: c, Tools: []string{"cargo"}, Dir: dir, Limits: Limits{Bytes: 1 << 20, Files: 100}, Log: func(s string, bad bool) {
			said += s + "\n"
		}}
		o.Fill(t.Context())
		cache := filepath.Join(home, "cargo", "registry", "cache", "x")
		if es, err := os.ReadDir(cache); err == nil {
			for _, e := range es {
				saw += e.Name() + " "
			}
		}
		if _, err := os.Stat(filepath.Join(home, "cargo", "git")); err == nil {
			t.Error("an empty folder was left where the tool had none")
		}
		writeAt(t, filepath.Join(cache, file), "crate")
		writeAt(t, filepath.Join(home, "cargo", "registry", "src", "x"), "unpacked, made again")
		writeAt(t, filepath.Join(home, "cargo", "credentials.toml"), "token = 'secret'")
		o.Keep(t.Context())
		return said, saw
	}
	if said, saw := run("one", "a.crate"); saw != "" || !strings.Contains(said, "nothing kept yet") || !strings.Contains(said, ": kept, 5 B") {
		t.Errorf("first: %q, %s", saw, said)
	}
	if said, saw := run("one", "b.crate"); saw != "a.crate " || strings.Contains(said, ": kept") {
		t.Errorf("the same lockfile: %q, %s", saw, said)
	}
	if said, saw := run("two", "b.crate"); saw != "a.crate " || !strings.Contains(said, ": kept, 10 B") {
		t.Errorf("another lockfile: %q, %s", saw, said)
	}
	for k, v := range have { // a damaged one is a line and an empty folder, and is replaced
		have[k] = v[:len(v)/2]
	}
	if said, saw := run("two", "c.crate"); saw != "" || !strings.Contains(said, "not filled") || !strings.Contains(said, ": kept, 5 B") {
		t.Errorf("damaged: %q, %s", saw, said)
	}
}

// The command has its folders where they were filled.
func TestOutsideVars(t *testing.T) {
	c, _ := store(t)
	dir, at := t.TempDir(), t.TempDir()
	for tool, want := range map[string]string{"composer": "COMPOSER_CACHE_DIR=" + at, "gradle": "GRADLE_USER_HOME=" + at, "yarn": "", "cargo": ""} {
		o := Outside{Client: c, Tools: []string{tool}, Dir: dir, At: at, Log: func(string, bool) {}}
		o.Fill(t.Context())
		if got := strings.Join(o.Vars(), " "); got != want {
			t.Errorf("%s: %q, want %q", tool, got, want)
		}
	}
}

func writeAt(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// --path names one of the folders of a tool by how it ends.
func TestPathOfATool(t *testing.T) {
	cargo, _ := Lookup("cargo")
	for p, want := range map[string]string{"": "", "/mnt/target": "target", "/mnt/cargo/git": "git", "/mnt/crates": "registry"} {
		if _, id := cargo.at(filepath.FromSlash(p)); id != want {
			t.Errorf("%q is %q, want %q", p, id, want)
		}
	}
}
