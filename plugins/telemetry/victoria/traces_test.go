package victoria

import (
	"testing"

	"github.com/lu2000luk/kild/core/telemetry/query"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func TestSpansQL(t *testing.T) {
	for q, want := range map[string]string{
		"":                         "*",
		"project=p1 name=GET":      `"resource_attr:kild.project":="p1" "name":="GET"`,
		"@http.route=/x orders":    `"span_attr:http.route":="/x" name:~"(?i)orders"`,
		"status=error kind=server": `"status_code":="2" "kind":="2"`,
		"service!=r1":              `!"resource_attr:kild.service":="r1"`,
	} {
		f, err := query.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		got, err := spansQL(f, &telemetryv1.SearchTracesRequest{})
		if err != nil || got != want {
			t.Errorf("%q → %q (%v), want %q", q, got, err, want)
		}
	}
	f, _ := query.Parse("project=p")
	got, _ := spansQL(f, &telemetryv1.SearchTracesRequest{Service: "web", MinDurationUs: 1500, ErrorsOnly: true})
	if want := `"resource_attr:kild.project":="p" "resource_attr:service.name":="web" duration:>=1500000 "status_code":="2"`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if f, _ := query.Parse("level>=warn"); f != nil {
		if _, err := spansQL(f, &telemetryv1.SearchTracesRequest{}); err == nil {
			t.Error("level>= should be refused for spans")
		}
	}
}
