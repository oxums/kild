//go:build !usercli

package main

import (
	"errors"
	"testing"
)

func TestHelpersFetchErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"helpers", "fetch"}, "usage"},
		{[]string{"helpers", "fetch", "caddy", "--os", "windows", "--arch", "amd64"}, "fetch_failed"}, // no windows build
		{[]string{"helpers", "fetch", "caddy", "--all"}, "usage"},                                     // last: cobra keeps flag values between runs
	} {
		root.SetArgs(append(tc.args, "--data", t.TempDir()))
		err := root.Execute()
		var ce *cliError
		if !errors.As(err, &ce) || ce.Code != tc.code {
			t.Errorf("%v: want %s, got %v", tc.args, tc.code, err)
		}
	}
	root.SetArgs(nil)
}
