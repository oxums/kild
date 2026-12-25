package api

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
)

// Every error of dev boxes that needs more than its own words has its place in
// the guide: a new one fails here until the guide explains it.
func TestDevboxErrorsAreInTheGuide(t *testing.T) {
	files, _ := filepath.Glob("../coding/devbox*.go")
	re := regexp.MustCompile(`problem\([\w.]+, (?:"(\w+)"|\w+), "([^"]+)"`)
	seen := 0
	for _, f := range append(files, "ops_devboxes.go", "ops_devbox_gitcreds.go") {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			switch m[1] {
			case "invalid", "invalid_host", "not_found", "conflict", "forbidden": // about what was typed, or gone: the message is the whole answer
				continue
			}
			seen++
			if devboxRows().Section(m[2]) == "" {
				t.Errorf("%s: %q has no row under Troubleshooting in site/src/content/docs/%s", f, m[2], devboxGuide)
			}
		}
	}
	if seen < 20 {
		t.Fatalf("only %d errors found: the test's pattern no longer reads them", seen)
	}
}

func TestDevboxDocs(t *testing.T) {
	r := config.NewResolver(nil, nil)
	s := &Server{cfg: r}
	base := setDocsBaseURL.Get(r, config.Instance) + devboxGuide
	var p *Problem
	if err := s.devboxFail(problem(409, "quota_total", "Too many dev boxes", "You keep 5.")); !errors.As(err, &p) || p.Docs != base+"#creating-starting-and-stopping" {
		t.Errorf("a quota: %q", p.Docs)
	}
	if err := s.devboxFail(problem(422, "invalid", "Name not valid", "Use letters.")); !errors.As(err, &p) || p.Docs != "" {
		t.Errorf("an error the guide does not explain: %q", p.Docs)
	}
	for _, c := range []struct {
		b    coding.Devbox
		want string
	}{
		{coding.Devbox{State: coding.DevSetupFailed, Message: "something new"}, base + "#setup-failed"},
		{coding.Devbox{State: coding.DevSetupFailed, Message: "postCreateCommand failed (npm ci): exit 1: git@github.com: Permission denied (publickey)."}, base + "#setup-failed"},
		{coding.Devbox{State: coding.DevFailed, Message: "Its volume could not be made: disk full"}, base + "#creating-starting-and-stopping"},
		{coding.Devbox{State: coding.DevRunning, Message: "git clone of a/b failed"}, ""},
		{coding.Devbox{State: coding.DevRunning, Ports: []coding.DevboxPort{{State: "ready"}, {State: "error", Message: "The server cannot reach berlin over the network between nodes"}}}, base + "#editor-ports-and-ssh"},
	} {
		if got := s.devboxViewDocs(&c.b); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.b.State, c.b.Message, got, c.want)
		}
	}
}
