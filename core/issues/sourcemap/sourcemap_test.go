package sourcemap

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var lim = Limits{Segments: 5_000_000, Context: 1}

func recordedMap(t testing.TB) []byte {
	t.Helper()
	m, err := filepath.Glob("../envelope/testdata/recorded/index-*.js.map")
	if err != nil || len(m) != 1 {
		t.Fatal(m, err)
	}
	b, err := os.ReadFile(m[0])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestLook finds the lines of the recorded Vite build.
func TestLook(t *testing.T) {
	inner, outer := Position{1, 1048}, Position{1, 1064}
	got, err := Look(recordedMap(t), []Position{outer, inner, {1, 1}, {9, 9}}, lim, "totalOf", "name", "sum", "nothing")
	if err != nil {
		t.Fatal(err)
	}
	p := got[inner]
	if p.File != "src/cart.ts" || p.Line != 6 || p.First != 5 || len(p.Code) != 3 || !strings.Contains(p.Code[1], "item.price!.amount") {
		t.Fatalf("the one that failed: %+v", p)
	}
	// The build put totalOf into its caller, and its map has no entry for the call: the last one before is totalOf's end.
	if p = got[outer]; p.File != "src/cart.ts" || p.Line != 9 {
		t.Fatalf("its caller: %+v", p)
	}
	if _, ok := got[Position{9, 9}]; ok {
		t.Fatal("a line the file does not have was found")
	}
	if !got[inner].Defines("totalOf") || got[inner].Defines("name") || got[inner].Defines("sum") || got[inner].Defines("nothing") {
		t.Fatal("which functions the file has")
	}
	if err := Check(recordedMap(t), lim.Segments); err != nil {
		t.Fatal(err)
	}
}

func TestSections(t *testing.T) {
	one := `{"version":3,"sources":["turbopack:///[project]/app/a.ts"],"sourcesContent":["a\nb\nc"],"names":[],"mappings":"AACA"}`
	b := fmt.Sprintf(`{"version":3,"sections":[{"offset":{"line":0,"column":0},"map":%s},{"offset":{"line":2,"column":10},"map":%s},{"offset":{"line":4,"column":0},"url":"http://169.254.169.254/"}]}`, one, strings.Replace(one, "a.ts", "b.ts", 1))
	got, err := Look([]byte(b), []Position{{1, 5}, {3, 5}, {3, 12}, {5, 1}}, lim)
	if err != nil {
		t.Fatal(err)
	}
	if got[Position{1, 5}].File != "app/a.ts" || got[Position{3, 12}].File != "app/b.ts" || got[Position{3, 12}].Line != 2 || len(got) != 2 {
		t.Fatalf("%+v", got)
	}
}

// TestHostileSourceMap: a map is data of strangers. It names files, asks for more work than it is worth, or is broken.
func TestHostileSourceMap(t *testing.T) {
	quote := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	at := []Position{{1, 1}}
	nested := `{"version":3,"sections":[{"offset":{"line":0,"column":0},"map":{"version":3,"sections":[]}}]}`
	for name, m := range map[string]string{
		"not JSON": "hello", "a list": "[]", "nothing in it": "{}", "nested": nested,
		"too many fields": `{"version":3,"sources":["a"],"mappings":"AAAAAAAA"}`, "cut": `{"version":3,"sources":["a"],"mappings":"AAAg"}`,
		"not base64": `{"version":3,"sources":["a"],"mappings":"!!"}`, "endless number": `{"version":3,"sources":["a"],"mappings":` + quote(strings.Repeat("g", 100)) + `}`,
		"before the start": `{"version":3,"sources":["a"],"mappings":"DAAA"}`, "a source before the first": `{"version":3,"sources":["a"],"mappings":"ADAA"}`,
	} {
		if got, err := Look([]byte(m), at, lim); !errors.Is(err, ErrBroken) {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	// A source that is not in the list is no place, and no crash.
	if got, err := Look([]byte(`{"version":3,"sources":["a"],"mappings":"AyBAA"}`), at, lim); err != nil || len(got) != 0 {
		t.Errorf("a source it does not have: %v %v", got, err)
	}
	// Names are only shown: they stay inside of the project whatever they say.
	for in, want := range map[string]string{"../../../../etc/passwd": "etc/passwd", `..\..\windows\win.ini`: "windows/win.ini", "file:///etc/passwd": "etc/passwd", "webpack://shop/./src/a.ts?1a2b": "src/a.ts",
		"webpack:///./node_modules/x/i.js": "node_modules/x/i.js", "http://169.254.169.254/latest": "169.254.169.254/latest", "": "(unknown)", "/..": "(unknown)"} {
		if got := Clean("", in); got != want {
			t.Errorf("%q: %q, not %q", in, got, want)
		}
	}
	// Ten million segments: over the limit it gives up, within it one pass takes no memory.
	big := []byte(`{"version":3,"sources":["a"],"mappings":"` + strings.Repeat("AAAA,", 10_000_000) + `AAAA"}`)
	if _, err := Look(big, []Position{{1, 1 << 30}}, lim); !errors.Is(err, ErrBroken) || !strings.Contains(err.Error(), "issues.sourcemaps.max_segments") {
		t.Errorf("ten million segments: %v", err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	if _, err := Look(big, []Position{{1, 1 << 30}}, Limits{Segments: 20_000_000}); err != nil {
		t.Error(err)
	}
	runtime.ReadMemStats(&after)
	if took := after.TotalAlloc - before.TotalAlloc; took > 3*uint64(len(big)) {
		t.Errorf("%d MB for a map of %d MB", took>>20, len(big)>>20)
	}
	t.Logf("ten million segments: %v", time.Since(start))
	// A million names cost nothing either.
	names := []byte(`{"version":3,"sources":["a"],"names":[` + strings.Repeat(`"",`, 1_000_000) + `"last"],"mappings":"AAAA"}`)
	runtime.ReadMemStats(&before)
	if got, err := Look(names, at, lim); err != nil || got[at[0]].File != "a" {
		t.Error(got, err)
	}
	runtime.ReadMemStats(&after)
	if took := after.TotalAlloc - before.TotalAlloc; took > 3*uint64(len(names)) {
		t.Errorf("%d MB for a million names", took>>20)
	}
}

func FuzzLook(f *testing.F) {
	f.Add(recordedMap(f), 1, 1048)
	f.Add([]byte(`{"version":3,"sections":[{"offset":{"line":0,"column":0},"map":{"sources":["a"],"mappings":"AAAA"}}]}`), 1, 1)
	f.Fuzz(func(_ *testing.T, b []byte, line, col int) {
		_, _ = Look(b, []Position{{line, col}, {1, 1}}, Limits{Segments: 10_000, Context: 2})
	})
}
