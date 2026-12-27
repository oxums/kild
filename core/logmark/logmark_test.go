package logmark

import (
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	for _, c := range []struct{ in, marker, text string }{
		{"[kild:blue]hello", "blue", "hello"},
		{"[kild:step] Pulling nginx", "step", "Pulling nginx"},
		{"[kild:estimated_wait:30]Restarting", "estimated_wait:30", "Restarting"},
		{"[kild:estimated_wait:1.5] x", "estimated_wait:1.5", "x"},
		{"[kild:healthcheck:300]Waiting", "healthcheck:300", "Waiting"},
		{"[kild:healthcheck:240/300]Waiting", "healthcheck:240/300", "Waiting"},
		{"[kild:healthcheck]Waiting", "healthcheck", "Waiting"},
		{"[kild:killed]  two spaces", "killed", " two spaces"},
		{"[kild:ci] pipeline #4 · running · https://g/p/4", "ci", "pipeline #4 · running · https://g/p/4"},
		{"[kild:done]Build succeeded in 1m12s", "done", "Build succeeded in 1m12s"},
		{"[kild:done:3]x", "", "[kild:done:3]x"},
		{"[kild:ci:x]y", "", "[kild:ci:x]y"},
		// Not markers: kept as they are.
		{"[kild:magenta]x", "", "[kild:magenta]x"},
		{"[kild:estimated_wait]x", "", "[kild:estimated_wait]x"},
		{"[kild:estimated_wait:-3]x", "", "[kild:estimated_wait:-3]x"},
		{"[kild:step:3]x", "", "[kild:step:3]x"},
		{"[kild:healthcheck:a/3]x", "", "[kild:healthcheck:a/3]x"},
		{" [kild:red]x", "", " [kild:red]x"},
		{"[kild:red", "", "[kild:red"},
		{"[KILD:red]x", "", "[KILD:red]x"},
	} {
		m, txt := Parse(c.in)
		if m != c.marker || txt != c.text {
			t.Errorf("Parse(%q) = %q, %q; want %q, %q", c.in, m, txt, c.marker, c.text)
		}
	}
}

func TestWriters(t *testing.T) {
	if got := CI("job build of pipeline #4", "running", "https://g/p/4", "https://g/j/9"); got != "[kild:ci]job build of pipeline #4 · running · https://g/p/4 · https://g/j/9" {
		t.Errorf("CI = %q", got)
	}
	if got := Step("[kild:red]x"); got != "[kild:red]x" {
		t.Errorf("double mark: %q", got)
	}
	if got := Wait(4500*time.Millisecond, "x"); got != "[kild:estimated_wait:5]x" {
		t.Errorf("Wait = %q", got)
	}
	if got := Health(5*time.Minute, 0, "x"); got != "[kild:healthcheck:300]x" {
		t.Errorf("Health = %q", got)
	}
	if got := Health(4*time.Minute, 5*time.Minute, "x"); got != "[kild:healthcheck:240/300]x" {
		t.Errorf("Health = %q", got)
	}
	for _, w := range []string{Step("a"), Killed("a"), Color("pink", "a"), Wait(time.Second, "a"), Health(time.Second, 0, "a")} {
		if m, txt := Parse(w); m == "" || txt != "a" {
			t.Errorf("%q does not round-trip: %q %q", w, m, txt)
		}
	}
}
