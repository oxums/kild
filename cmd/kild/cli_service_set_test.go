package main

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParseSettings(t *testing.T) {
	fields := map[string]configField{"pauseWhenSleeping": {Type: "boolean"}, "sleepAfter": {Type: "integer"}, "startCommand": {Type: "string"}, "domains": {Type: "array"}}
	got, err := parseSettings("web", fields, []string{"pauseWhenSleeping=true", "sleepAfter=", "startCommand=12", `domains=[{"port":80}]`})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(got); string(b) != `{"domains":[{"port":80}],"pauseWhenSleeping":true,"sleepAfter":null,"startCommand":"12"}` {
		t.Fatalf("%s", b)
	}
	for arg, cmd := range map[string]string{
		"pauseWhenSleping=true": "kild service set web pauseWhenSleeping=true",
		"LOG_LEVEL=debug":       "kild service variables set web LOG_LEVEL=debug",
		"pauseWhenSleeping":     "kild service set web pauseWhenSleeping=true",
	} {
		_, err := parseSettings("web", fields, []string{arg})
		var ce *cliError
		if !errors.As(err, &ce) || ce.Cmd != cmd {
			t.Errorf("%s: %+v, want the command %q", arg, ce, cmd)
		}
	}
	if _, err := parseSettings("web", fields, nil); err == nil {
		t.Error("nothing to set: no error")
	}
}
