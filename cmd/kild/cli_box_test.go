package main

import (
	"net/http"
	"path/filepath"
	"testing"
)

func TestBoxSlug(t *testing.T) {
	for in, want := range map[string]string{"AI · Debian": "ai-debian", "Ubuntu": "ubuntu", "Build · Debian": "build-debian", "ai-debian": "ai-debian"} {
		if got := boxSlug(in); got != want {
			t.Errorf("boxSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// The API takes no resume without a body, and the way out of memory that cannot go on is in it.
func TestSandboxResume(t *testing.T) {
	const resume = "POST /v1/sandboxes/sandbox_1/resume"
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/tree": rawReply(`{"projects":[],"environments":[]}`),
		resume:         rawReply(`{"id":"sandbox_1","name":"scratch","state":"running"}`),
	})
	t.Chdir(t.TempDir())
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(t.TempDir(), "cli.json"))
	loadedConfig = nil
	defer func() { loadedConfig = nil; root.SetArgs(nil) }()
	cmd, _, err := root.Find([]string{"sandbox", "resume"})
	if err != nil {
		t.Fatal(err)
	}
	for _, only := range []bool{false, true} { // in this order: cobra keeps flag values between runs
		cmd.SetContext(t.Context()) // and the first run's context, which has ended
		args := []string{"sandbox", "resume", "sandbox_1", "--server", f.srv.URL, "--token", "kild_pat_test"}
		if only {
			args = append(args, "--files-only")
		}
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		if got := f.body(t, resume)["filesOnly"]; got != only {
			t.Errorf("filesOnly %v, want %v", got, only)
		}
	}
}
