package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
)

// The command that `kild cache run` starts below: it leaves a file in npm's folder,
// and fails when told to.
func TestAsCommand(*testing.T) {
	dir := os.Getenv("KILD_TEST_AS_COMMAND")
	if dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "ran"), nil, 0o600); err != nil {
		os.Exit(9)
	}
	_ = os.MkdirAll(filepath.Join(dir, "_cacache", "index-v5"), 0o750)
	_ = os.WriteFile(filepath.Join(dir, "_cacache", "index-v5", "x"), []byte("0\t"+`{"key":"make-fetch-happen:request-cache:https://registry.npmjs.org/a/-/a-1.0.0.tgz"}`), 0o600)
	if os.Getenv("KILD_TEST_FAILS") != "" {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestCacheRun(t *testing.T) {
	var puts atomic.Int32
	var f *fakeKild
	f = newFakeKild(t, map[string]http.HandlerFunc{
		"POST /v1/cache/token": func(w http.ResponseWriter, r *http.Request) {
			reply(map[string]any{"token": "ktc1.x", "write": "user-1", "setups": []map[string]any{{"tool": "npm", "url": f.srv.URL + "/v1/cache/npm"}},
				"folders": map[string]any{"maxBytes": 1 << 20, "maxFiles": 100, "refreshMs": 1000, "fillTimeoutMs": 5000, "keepTimeoutMs": 5000}})(w, r)
		},
		"/v1/cache/npm/": func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			puts.Add(1)
			w.WriteHeader(http.StatusAccepted)
		},
	})
	run := func(server, fails string) (dir string, err error) {
		t.Helper()
		dir = t.TempDir()
		t.Setenv("KILD_TEST_AS_COMMAND", dir)
		t.Setenv("KILD_TEST_FAILS", fails)
		root := &cobra.Command{Use: "kild", SilenceErrors: true, SilenceUsage: true}
		c := clientFlags(&cobra.Command{Use: "run", RunE: func(cmd *cobra.Command, _ []string) error {
			return runToolRun(cmd, "prj_1", []string{"npm"}, dir, []string{os.Args[0], "-test.run=^TestAsCommand$"}, false, false)
		}})
		root.AddCommand(c)
		root.SetArgs([]string{"run", "--server", server, "--token", "kild_pat_x"})
		err = root.Execute()
		if _, no := os.Stat(filepath.Join(dir, "ran")); no != nil {
			t.Fatalf("the command did not run: %v", err)
		}
		return dir, err
	}
	if _, err := run(f.srv.URL, ""); err != nil || puts.Load() != 1 {
		t.Errorf("a command that went well: %v, %d folders kept, want 1", err, puts.Load())
	}
	var code exitCode
	if _, err := run(f.srv.URL, "1"); !errors.As(err, &code) || code != 3 || puts.Load() != 1 {
		t.Errorf("a command that failed: %v, %d folders kept, want exit code 3 and no new one", err, puts.Load())
	}
	if _, err := run("http://127.0.0.1:1", ""); err != nil {
		t.Errorf("without Kild the command runs all the same: %v", err)
	}
}

func TestCacheRunNeedsAFolder(t *testing.T) {
	for id, want := range map[string]string{"turbo": "kild cache env turbo", "nope": "kild cache run npm -- npm ci"} {
		var ce *cliError
		if err := runToolRun(&cobra.Command{}, "", []string{id}, "", []string{"x"}, false, false); !errors.As(err, &ce) || !strings.Contains(ce.Cmd, want) {
			t.Errorf("%s: %+v", id, err)
		}
	}
}
