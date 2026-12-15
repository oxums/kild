package api

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/superuser"
)

// TestSuperuserCaptureBeforeRedaction (D77): stored log lines are redacted, which
// masks a setup token (a JWT), so log sources match the raw lines as they arrive;
// the first matching line of a deployment wins.
func TestSuperuserCaptureBeforeRedaction(t *testing.T) {
	m := superuser.Match{Regex: `(?P<url>https?://\S+/_/#/pbinstall/\S+)`}
	re, err := m.Compile()
	if err != nil {
		t.Fatal(err)
	}
	srcs := []suLogSource{{idx: 1, kind: superuser.KindCredentials, m: m, re: re}}
	first := "http://0.0.0.0:8080/_/#/pbinstall/eyJhbGciOiJIUzI1NiJ9.eyJpZCI6InVzZXIifQ.c2lnbmF0dXJl"
	var st suState
	st.record("res_1", "dep_1", true, []string{first}, srcs) // a build line: not this source's stream
	if _, ok := st.captured("res_1", "dep_1", 1); ok {
		t.Fatal("a runtime source matched a build line")
	}
	st.record("res_1", "dep_1", false, []string{"booting", first}, srcs)
	st.record("res_1", "dep_1", false, []string{first + "later"}, srcs)
	if f, ok := st.captured("res_1", "dep_1", 1); !ok || f.URL != first {
		t.Fatalf("first raw match: %+v %v", f, ok)
	}
	if _, ok := st.captured("res_1", "dep_2", 1); ok {
		t.Fatal("another deployment has no capture")
	}
	stored, n := (&redactor{mask: "[REDACTED]", patterns: tokenPatterns}).redact(first)
	if n == 0 || !strings.Contains(stored, "[REDACTED]") {
		t.Fatalf("the stored line is redacted, which is why capture exists: %q", stored)
	}
	for _, d := range []string{"dep_2", "dep_3", "dep_4"} { // only the newest deployments are kept
		st.record("res_1", d, false, []string{first}, srcs)
	}
	if _, ok := st.captured("res_1", "dep_1", 1); ok || len(st.got["res_1"]) != suKeep {
		t.Fatalf("kept %d deployments", len(st.got["res_1"]))
	}
}
