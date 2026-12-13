package component

import "testing"

func TestWithDefaults(t *testing.T) {
	got, err := withDefaults([]byte(`{"maxLogs":1000,"mode":"standard"}`), []byte(`{"mode":"light"}`))
	if err != nil || string(got) != `{"maxLogs":1000,"mode":"light"}` {
		t.Fatalf("got %s, %v", got, err)
	}
}
