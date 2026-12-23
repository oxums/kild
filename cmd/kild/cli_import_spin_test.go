package main

import "testing"

func TestSpinCommand(t *testing.T) {
	got := spinCommand("github.com/a/b", "", "apps/my shop", []string{"component/admin"}, []string{"db_url", "key"})
	if want := "kild import spin github.com/a/b --path " + quoteArg("apps/my shop") + " --skip component/admin --set db_url=value --set key=value"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}
