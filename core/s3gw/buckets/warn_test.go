package buckets

import "testing"

func TestNewWarningOncePerError(t *testing.T) {
	s := &Service{warned: map[string]string{}}
	for i, c := range []struct {
		msg  string
		want bool
	}{{"no storage", true}, {"no storage", false}, {"other", true}, {"", true}, {"", false}, {"no storage", true}} {
		if got := s.newWarning("res_1", c.msg); got != c.want {
			t.Errorf("step %d (%q): %v, want %v", i, c.msg, got, c.want)
		}
	}
}
