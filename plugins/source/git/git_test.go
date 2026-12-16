package git

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// fixture makes a bare repository with one commit on main and a work tree to push from.
func fixture(t *testing.T) (url, work string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	bare, work := filepath.Join(dir, "app.git"), filepath.Join(dir, "work")
	run := func(d string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = d
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Ada", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=Ada", "GIT_COMMITTER_EMAIL=a@x", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(dir, "init", "-q", "--bare", "-b", "main", bare)
	run(dir, "init", "-q", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", ".")
	run(work, "commit", "-q", "-m", "first")
	run(work, "push", "-q", bare, "main")
	return "file:///" + strings.TrimPrefix(filepath.ToSlash(bare), "/"), work
}

func push(t *testing.T, work, bareURL, file, msg string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(work, file)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, file), []byte(msg), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", msg}, {"push", "-q", bareURL, "main"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Ada", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=Ada", "GIT_COMMITTER_EMAIL=a@x", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	out, _ := exec.Command("git", "-C", work, "rev-parse", "HEAD").Output()
	return strings.TrimSpace(string(out))
}

func cfg(url string, interval int) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"repositories": []string{url}, "allowFileRemotes": true, "username": "x", "password": "token", "pollIntervalSeconds": interval})
	return b
}

func TestConformance(t *testing.T) {
	url, _ := fixture(t)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "source", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg(url, 5)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestPollAndChangedFiles(t *testing.T) {
	url, work := fixture(t)
	s := &source{env: &sdk.Env{Logger: sdk.NewLogger(io.Discard, "error"), StateDir: t.TempDir()}, polls: map[string]pollMemo{}}
	if err := s.configure(cfg(url, 3600)); err != nil {
		t.Fatal(err)
	}
	repo := s.repos[0].full()
	ctx := context.Background()
	poll := func(cur []byte) *sourcev1.PollResponse {
		res, err := s.Poll(ctx, connect.NewRequest(&sourcev1.PollRequest{Repository: repo, Cursor: cur}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	first := poll(nil)
	before := push(t, work, url, "a.txt", "two")
	// Within the poll interval nothing is asked again: no event yet.
	if again := poll(first.Cursor); len(again.Events) != 0 {
		t.Fatalf("polled inside the interval: %v", again.Events)
	}
	s.polls = map[string]pollMemo{} // the interval passed
	got := poll(first.Cursor)
	if len(got.Events) != 1 || got.Events[0].Commit != before || got.Events[0].Message != "two" || got.Events[0].Author != "Ada" {
		t.Fatalf("push not seen: %v", got.Events)
	}
	after := push(t, work, url, "src/b.txt", "three")
	files, err := s.ListChangedFiles(ctx, connect.NewRequest(&sourcev1.ListChangedFilesRequest{Repository: repo, Base: before, Head: after}))
	if err != nil || files.Msg.Truncated || strings.Join(files.Msg.Paths, ",") != "src/b.txt" {
		t.Fatalf("changed files: %v %v", files, err)
	}
}

func TestParseRemote(t *testing.T) {
	for in, want := range map[string]string{
		"git@git.example.com:team/app.git":         "ssh://git@git.example.com/team/app.git",
		"ssh://git@git.example.com:2222/team/app":  "ssh://git@git.example.com:2222/team/app",
		"https://git.example.com/team/sub/app.git": "https://git.example.com/team/sub/app.git",
	} {
		r, err := parseRemote(in, false)
		if err != nil || r.URL != want {
			t.Errorf("%s: %+v %v", in, r, err)
		}
	}
	for _, bad := range []string{"https://u:p@host/x.git", "git://host/x.git", "file:///tmp/x.git", "ssh://host/x.git"} {
		if _, err := parseRemote(bad, false); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if d := validateConfig(json.RawMessage(`{"repositories":["git@h.example:a/b.git"]}`)); len(d.Errors) == 0 || d.Errors[0].Path != "/sshPrivateKey" {
		t.Errorf("an SSH remote without a key: %v", d)
	}
}
