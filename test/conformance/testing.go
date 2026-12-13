package conformance

import "testing"

// Report turns results into subtests, for go test.
func Report(t *testing.T, results []Result) {
	t.Helper()
	if len(results) == 0 {
		t.Fatal("no scenarios ran")
	}
	for _, r := range results {
		t.Run(r.Kind+"/"+r.Scenario, func(t *testing.T) {
			for _, m := range r.Messages {
				t.Log(m)
			}
			switch {
			case r.Skipped:
				t.Skip()
			case !r.Passed:
				t.Fail()
			}
		})
	}
}
