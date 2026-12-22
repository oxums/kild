package component

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// A line over component.logs.max-line is cut; the lines after it, the start line among them, must still arrive.
func TestScanLinesCutsLongLines(t *testing.T) {
	var got []string
	scanLines(strings.NewReader("one\r\n\n"+strings.Repeat("x", 1000)+"\nkild|1|tcp|a\nlast"), 64, func(l string) { got = append(got, l) })
	if want := []string{"one", strings.Repeat("x", 64), "kild|1|tcp|a", "last"}; !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

// What a component says before it gives up is in the error, not only in its log.
func TestExitBeforeTheStartLineShowsItsLastWords(t *testing.T) {
	if os.Getenv("KILD_TEST_GIVES_UP") != "" {
		for i := range 20 {
			fmt.Fprintf(os.Stderr, "line %d\n", i)
		}
		fmt.Fprintln(os.Stderr, "ImportError: no module named yaml")
		os.Exit(3)
	}
	t.Setenv("KILD_TEST_GIVES_UP", "1")
	_, err := startProcess(t.Context(), startSpec{
		def:     Definition{ID: "e/x", Mode: ModeProcess, Binary: os.Args[0], Args: []string{"-test.run=^TestExitBeforeTheStartLineShowsItsLastWords$"}},
		maxLine: 1000, handshake: 30 * time.Second, sink: func(LogLine) {},
	})
	if err == nil || !strings.HasSuffix(err.Error(), "line 19\nImportError: no module named yaml") || !strings.Contains(err.Error(), "exit status 3") || strings.Contains(err.Error(), "line 5\n") {
		t.Fatalf("got %v", err)
	}
}

func TestMissingStartLineSaysWhatCameInstead(t *testing.T) {
	some := func(s string) *string { return &s }
	for _, c := range []struct {
		first *string
		want  []string
	}{
		{nil, []string{"printed nothing", "`kild|1|unix|<the path in $KILD_COMPONENT_SOCKET>`"}},
		{some("Listening on :8080"), []string{`"Listening on :8080"`, "`kild|1|tcp|127.0.0.1:<port>`"}},
		{some("loading… kild|1|tcp|127.0.0.1:1"), []string{"same line", "newline", "standard error"}},
		{some(strings.Repeat("é", 500)), []string{"é…"}},
	} {
		got := missingStartLine(c.first)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%q does not contain %q", got, w)
			}
		}
	}
}
