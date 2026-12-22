package require

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestPython(t *testing.T) {
	r := Python("3.11")
	if p := Lint([]Requirement{r}); len(p) > 0 {
		t.Fatal(p)
	}
	detect := func(have map[string]string) Found { // program → version
		return Detect(context.Background(), r, func(b string) (string, error) {
			if _, ok := have[b]; ok {
				return b, nil
			}
			return "", errors.New("not found")
		}, func(_ context.Context, path string, _ ...string) ([]byte, error) {
			return []byte("Python " + have[path]), nil
		})
	}
	if f := detect(map[string]string{"python3": "3.9.21", "python3.12": "3.12.8"}); !f.Met || f.Path != "python3.12" {
		t.Errorf("the newer one next to an old python3 must be used: %+v", f)
	}
	if f := detect(map[string]string{"python3": "3.9.21"}); f.Met || !strings.Contains(f.Problem, "older than 3.11") {
		t.Errorf("%+v", f)
	}
	if f := detect(map[string]string{"python3": "3.14.0"}); !f.Met {
		t.Errorf("%+v", f)
	}
	if fix := r.FixFor(HostFacts{GOOS: "linux", OSID: "ubuntu", OSLike: []string{"debian"}, Managers: []string{"apt-get"}}); !strings.Contains(fix, "python3.11") {
		t.Error(fix)
	}
	if !slices.Contains(r.Binaries, "python3") {
		t.Error("python3 is not looked for")
	}
}
