package require

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestDetect(t *testing.T) {
	look := func(name string) (string, error) {
		if name == "tool" {
			return "/usr/bin/tool", nil
		}
		return "", errors.New("not found")
	}
	ver := func(_ context.Context, path string, _ ...string) ([]byte, error) {
		return []byte("tool version 1.4.2 (build x)"), nil
	}
	r := Requirement{Name: "tool", Binaries: []string{"other", "tool"}, VersionArgs: []string{"--version"}}
	if d := Detect(context.Background(), r, look, ver); !d.Met || d.Path != "/usr/bin/tool" || d.Version != "1.4.2" {
		t.Fatalf("found %+v", d)
	}
	r.MinVersion = "1.10"
	if d := Detect(context.Background(), r, look, ver); d.Met || !strings.Contains(d.Problem, "older than 1.10") {
		t.Fatalf("old %+v", d)
	}
	if d := Detect(context.Background(), Requirement{Name: "x", Binaries: []string{"x"}}, look, ver); d.Met || !strings.Contains(d.Problem, "not on PATH") {
		t.Fatalf("missing %+v", d)
	}
	if Compare("1.10.0", "1.9") != 1 || Compare("2", "2.0.0") != 0 || Compare("0.9", "1") != -1 {
		t.Fatal("compare")
	}
}
