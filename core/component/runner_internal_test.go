package component

import (
	"slices"
	"strings"
	"testing"
)

// A line over component.logs.max-line is cut; the lines after it, the start line among them, must still arrive.
func TestScanLinesCutsLongLines(t *testing.T) {
	var got []string
	scanLines(strings.NewReader("one\r\n\n"+strings.Repeat("x", 1000)+"\nkild|1|tcp|a\nlast"), 64, func(l string) { got = append(got, l) })
	if want := []string{"one", strings.Repeat("x", 64), "kild|1|tcp|a", "last"}; !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}
