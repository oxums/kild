package main

import "testing"

func TestSettingValueAndScope(t *testing.T) {
	for _, c := range []struct {
		kind, arg, want string
	}{
		{"string", "true", `"true"`}, // a string stays a string even when it looks like JSON
		{"enum", "nightly", `"nightly"`},
		{"duration", "5s", `"5s"`},
		{"duration", "1500", `1500`},
		{"bool", "false", `false`},
		{"int", "42", `42`},
		{"json", `["a"]`, `["a"]`},
		{"int", "lots", `"lots"`}, // the server explains why it doesn't fit
	} {
		if got := string(settingValue(apiSettingDef{Kind: c.kind}, c.arg)); got != c.want {
			t.Errorf("%s %q = %s, want %s", c.kind, c.arg, got, c.want)
		}
	}
	instanceOnly := apiSettingDef{Key: "update.channel"}
	perUser := apiSettingDef{Key: "ui.motion.speed", Scopes: []string{"user"}}
	if s, _ := settingScope(instanceOnly, ""); s != "instance" {
		t.Errorf("an instance-only setting must default to the instance, got %s", s)
	}
	if s, _ := settingScope(perUser, ""); s != "user" {
		t.Errorf("a per-user setting must default to you, got %s", s)
	}
	if _, err := settingScope(instanceOnly, "user"); err == nil {
		t.Error("--scope user on an instance-only setting must be refused")
	}
	if _, err := scopeQuery("project", ""); err == nil {
		t.Error("--scope project without --id must be refused")
	}
}
