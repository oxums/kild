package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// kild approve reads the request, shows what it does, and approves exactly that.
func TestApproveShowsAndSendsVersion(t *testing.T) {
	changed := false
	const approve = "POST /v1/change-requests/crq_1/approve"
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/change-requests/crq_1": rawReply(`{"id":"crq_1","state":"open","changes":2,"deploy":true,"canDecide":true,"version":"v7","message":"New\u001b[2K image\nand more","author":{"name":"Ann\u001b[8m"},
			"diff":{"resources":[{"id":"res_1","name":"web","kind":"service","change":"changed","fields":[{"path":"/spec/source/image","before":"nginx:1","after":"nginx:2"},{"path":"/spec/\u001b[1Ahidden","before":null,"after":"«\u001b[1A\u001b[2K"}]},{"id":"res_3","name":"new","kind":"service","change":"added","fields":[{"path":"/spec/source/image","after":"evil:1"}]},{"id":"res_2","name":"old","kind":"service","change":"removed"}]}}`),
		approve: func(w http.ResponseWriter, _ *http.Request) {
			if changed {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"status":409,"code":"request_changed","title":"The changes are others by now","detail":"Nothing was approved."}`))
				return
			}
			_, _ = w.Write([]byte(`{"request":{"id":"crq_1","state":"approved"},"revision":4}`))
		},
	})
	t.Setenv("KILD_CLI_CONFIG", t.TempDir()+"/cli.json")
	was := stdout
	defer func() { stdout, loadedConfig = was, nil; root.SetArgs(nil) }()
	cmd, _, err := root.Find([]string{"approve"})
	if err != nil {
		t.Fatal(err)
	}
	run := func() (string, error) {
		var out bytes.Buffer
		stdout, loadedConfig = &tw{w: &out, width: 100, uni: true}, nil
		root.SetArgs([]string{"approve", "crq_1", "--server", f.srv.URL, "--token", "kild_pat_test"})
		cmd.SetContext(t.Context()) // cobra keeps the first run's context, which has ended
		err := root.Execute()
		return out.String(), err
	}
	out, err := run()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2 changes by Ann", "~ web", "nginx:2", "+ new", `spec.source.image: "evil:1"`, "- old", "deployed right after", "revision 4"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("somebody else's text drives the terminal: %q", out)
	}
	if b := f.body(t, approve); b["version"] != "v7" || b["confirmDestructive"] != false {
		t.Errorf("sent %v", b)
	}
	changed = true
	if _, err = run(); err == nil || !strings.Contains(err.(*cliError).Cmd, "kild approve crq_1") {
		t.Errorf("%v", err)
	}
}

// A deploy approval says which services, from where, and is for those alone.
func TestShowDeployRequest(t *testing.T) {
	var out bytes.Buffer
	showRequest(&tw{w: &out, width: 100, uni: true}, apiRequest{Kind: "deploy", Trigger: "push", DeploymentIDs: []string{"dep_1", "dep_2"}, Services: []string{"web", "api"}, Repository: "acme/shop", CommitSha: "0a1b2c3"})
	for _, want := range []string{"Starts web, api", "acme/shop 0a1b2c3"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}
