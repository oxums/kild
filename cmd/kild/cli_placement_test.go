package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const (
	moveURL   = "/v1/environments/env_prod/volumes/vol_1/move"
	placeURL  = "/v1/environments/env_prod/placement"
	zeroUntil = "0001-01-01T00:00:00Z" // a copy only a person deletes
)

// runPlacement is runBackup (backup_test.go) for any command, as typed after `kild`.
func runPlacement(ctx context.Context, t *testing.T, f *fakeKild, jsonOut, yes bool, cmd *cobra.Command, args ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := writeLink(dir, &link{Server: f.srv.URL, ProjectID: "prj_1", ProjectName: "shop", EnvironmentID: "env_prod", EnvironmentName: "production"}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(dir, "cli.json"))
	loadedConfig, flagJSON, flagYes = nil, jsonOut, yes
	var ob, eb bytes.Buffer
	oldOut, oldErr, oldFile := stdout, stderr, os.Stdout
	stdout, stderr = &tw{w: &ob, width: 600, uni: true}, &tw{w: &eb, width: 600, uni: true} // wide: no line is wrapped
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = pw
	got := make(chan []byte)
	go func() { b, _ := io.ReadAll(pr); got <- b }()
	defer func() {
		os.Stdout, stdout, stderr = oldFile, oldOut, oldErr
		loadedConfig, flagJSON, flagYes = nil, false, false
	}()
	cmd = clientFlags(cmd)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(append(args, "--server", f.srv.URL, "--token", "kild_pat_test"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err = cmd.ExecuteContext(ctx)
	_ = pw.Close()
	raw := <-got
	t.Logf("%s %s (err %v)\n--- stdout\n%s--- stderr\n%s", cmd.Name(), strings.Join(args, " "), err, ob.String()+string(raw), eb.String())
	return ob.String() + string(raw), eb.String(), err
}

var (
	placeEnv = reply(obj{"id": "env_prod", "name": "production", "projectId": "prj_1", "resources": []obj{
		{"id": "res_web", "kind": "service", "name": "web"}, {"id": "vol_1", "kind": "volume", "name": "pgdata"}}})
	planFits = obj{"volumeId": "vol_1", "service": "db", "running": true, "from": "server", "fromName": "server", "bytes": 2 << 30, "copySeconds": 40, "downSeconds": 9, "keepSeconds": 7 * 86400,
		"volumes": []obj{{"id": "vol_1", "name": "pgdata"}},
		"targets": []obj{{"node": "server", "name": "server", "fits": false, "why": "It is there now"}, {"node": "nd_1", "name": "berlin-1", "fits": true},
			{"node": "nd_2", "name": "lab-2", "fits": false, "why": "No arm64 image: the service is built for amd64"}}}
	planLost = with(planFits, obj{"from": "nd_1", "fromName": "berlin-1", "lost": true,
		"targets": []obj{{"node": "server", "name": "server", "fits": true}, {"node": "nd_1", "name": "berlin-1", "fits": false, "why": "It is there now"}}})
	planBackup = with(planLost, obj{"backup": obj{"id": "bak_1", "at": "2026-12-20T03:00:00Z"}})
	copying    = obj{"id": "mov_1", "from": "server", "fromName": "server", "to": "nd_1", "toName": "berlin-1", "state": "copying", "message": "Copying from server to berlin-1 while it runs",
		"volumes": []obj{{"id": "vol_1", "name": "pgdata", "bytes": 2 << 30, "sent": 1 << 30}}}
)

// moveServer answers GET with plans in turn (the last one stays), and POST with post.
func moveServer(t *testing.T, post any, plans ...obj) *fakeKild {
	n := 0
	return newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": placeEnv,
		"GET " + moveURL: func(w http.ResponseWriter, _ *http.Request) {
			p := plans[min(n, len(plans)-1)]
			n++
			if p == nil {
				problemReply(w, 503, "unavailable", "The server is starting", "")
				return
			}
			_ = json.NewEncoder(w).Encode(p)
		},
		"POST " + moveURL:   reply(post),
		"DELETE " + moveURL: reply(with(copying, obj{"cancelled": true})),
	})
}

func hasAll(t *testing.T, where, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", where, w, text)
		}
	}
}

func errorText(t *testing.T, err error, code string) string {
	t.Helper()
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != code {
		t.Fatalf("want an error with code %s, got %#v", code, err)
	}
	return strings.Join([]string{ce.What, ce.Why, ce.Fix, ce.Cmd}, "\n")
}

// TestVolumeMoveRefused: what cannot work is said before the question, with the way on, and nothing is asked of the server.
func TestVolumeMoveRefused(t *testing.T) {
	kept := with(planFits, obj{"targets": []obj{{"node": "nd_1", "name": "berlin-1", "fits": true, "kept": obj{"node": "nd_1", "at": "2026-12-20T03:00:00Z", "until": zeroUntil}}}})
	for _, c := range []struct {
		name string
		plan obj
		args []string
		code string
		want []string
	}{
		{"unknown node", planFits, []string{"--to", "mars"}, "node_not_found", []string{"no node mars", "server, berlin-1, lab-2", "--plan"}},
		{"does not fit", planFits, []string{"--to", "lab-2"}, "node_does_not_fit", []string{"pgdata cannot go to lab-2", "No arm64 image"}},
		{"none fits", with(planFits, obj{"targets": []obj{{"node": "nd_2", "name": "lab-2", "why": "Not enough memory"}}}), nil, "no_node_fits", []string{"lab-2: Not enough memory", "kild nodes add"}},
		{"lost with a backup", planBackup, []string{"--to", "server"}, "node_unreachable", []string{"berlin-1 does not answer", "kild volumes move pgdata --from-backup --to server"}},
		{"lost without one", planLost, nil, "node_unreachable", []string{"no backup", "kild volumes move pgdata --empty"}},
		{"no backup", planFits, []string{"--from-backup"}, "no_backup", []string{"no backup to start from"}},
		{"cannot copy", with(planFits, obj{"cannotCopy": "The driver nfs cannot send a volume"}), nil, "cannot_copy", []string{"The driver nfs", "--from-backup"}},
		{"shared and lost", with(planLost, obj{"shared": true}), nil, "source_may_write", []string{"Switch that machine off", "--source-is-off"}},
		{"a copy that may be newer", kept, []string{"--to", "berlin-1"}, "copy_in_the_way", []string{"--to berlin-1 --use-copy", "kild volumes delete-copy pgdata berlin-1"}},
		{"empty over a copy", kept, []string{"--to", "berlin-1", "--empty"}, "copy_in_the_way", []string{"would not start empty"}},
		{"on its way elsewhere", with(planFits, obj{"move": copying}), []string{"--to", "server"}, "move_running", []string{"on its way to berlin-1", "kild volumes move pgdata --cancel"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := moveServer(t, nil, c.plan)
			_, _, err := runPlacement(t.Context(), t, f, false, true, volumeMoveCommand(), append([]string{"pgdata"}, c.args...)...)
			hasAll(t, "the error", errorText(t, err, c.code), c.want...)
			if n := f.count("POST " + moveURL); n != 0 {
				t.Errorf("%d moves were asked for", n)
			}
		})
	}
}

func TestVolumeMoveConfirm(t *testing.T) {
	f := moveServer(t, nil, planFits)
	_, _, err := runPlacement(t.Context(), t, f, false, false, volumeMoveCommand(), "pgdata", "--to", "berlin-1")
	hasAll(t, "the error", errorText(t, err, "confirmation_required"), "from server to berlin-1", "db is stopped for about 9 s", "kild volumes move pgdata --to berlin-1 --yes")
	if n := f.count("POST " + moveURL); n != 0 {
		t.Errorf("%d moves were asked for", n)
	}
	_, _, err = runPlacement(t.Context(), t, f, false, false, volumeMoveCommand(), "pgdata", "--to", "berlin-1", "--empty")
	hasAll(t, "the error", errorText(t, err, "confirmation_required"), "empty volume", "kild volumes move pgdata --empty --to berlin-1 --yes")
}

func TestVolumeDeleteCopy(t *testing.T) {
	del := "DELETE /v1/environments/env_prod/volumes/vol_1/copies/{node}"
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": placeEnv,
		"GET " + placeURL:                    reply(obj{"on": true, "volumes": []obj{{"id": "vol_1", "name": "pgdata", "kept": []obj{{"node": "nd_1", "nodeName": "berlin-1", "at": "2026-12-20T03:00:00Z"}}}}}),
		del:                                  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) },
	})
	_, _, err := runPlacement(t.Context(), t, f, false, false, volumeDeleteCopyCommand(), "pgdata", "berlin-1")
	hasAll(t, "the error", errorText(t, err, "confirmation_required"), "from Dec ", "may have data that the volume does not have", "kild volumes delete-copy pgdata berlin-1 --yes")
	if f.count(del) != 0 {
		t.Fatal("it was deleted without a yes")
	}
	if out, _, err := runPlacement(t.Context(), t, f, true, true, volumeDeleteCopyCommand(), "pgdata", "berlin-1"); err != nil || !json.Valid([]byte(out)) || f.count(del) != 1 {
		t.Fatalf("--json --yes: %v %q", err, out)
	}
}

// registered runs a command as it is in the tree, whose flags are its own.
func registered(path ...string) *cobra.Command {
	return &cobra.Command{Use: path[len(path)-1], RunE: func(cmd *cobra.Command, args []string) error {
		c, _, err := root.Find(path)
		if err != nil {
			return err
		}
		return c.RunE(cmd, args)
	}}
}

// TestNodesPickTheWay: what --via, --at and --keep send, for a new machine, one that
// waits with its command, and one that is there.
func TestNodesPickTheWay(t *testing.T) {
	const post, set, token = "POST /v1/nodes/join-tokens", "PATCH /v1/nodes/berlin-1", "PATCH /v1/nodes/join-tokens/kjt_1"
	needs := false
	f := newFakeKild(t, map[string]http.HandlerFunc{
		post: func(w http.ResponseWriter, _ *http.Request) {
			if needs {
				problemReply(w, 422, "address_needed", "TCP needs a direct address", "This Kild is reached through a tunnel or proxy, which does not carry TCP. Name an address of this server that the machine reaches directly. It has 192.168.1.5 (in its network). For example: kild nodes add --via tcp --at 192.168.1.5")
				return
			}
			_ = json.NewEncoder(w).Encode(obj{"id": "kjt_1", "via": "http", "command": "curl x | sh -s -- --node --via http", "rejoin": "echo x | sudo kild agent join - --via http", "expiresAt": "2026-12-28T12:00:00Z", "ways": []obj{}, "listener": obj{}})
		},
		set:   reply(obj{"id": "nd_1", "name": "berlin-1", "state": "ready", "address": "198.51.100.7", "via": "tcp"}),
		token: reply(obj{"id": "kjt_1", "via": "tcp", "blocked": obj{"waits": true, "switches": true}}),
	})
	for _, x := range []struct {
		cmd  *cobra.Command
		args []string
		at   string
		sent obj
		says string
	}{
		{nodeAddCommand(), nil, post, obj{}, "curl x | sh -s -- --node --via http"},
		{nodeAddCommand(), []string{"berlin-1", "--via", "http"}, post, obj{"name": "berlin-1", "via": "http"}, "It connects over HTTP: slower, works without an open port. The other way: kild nodes add --via tcp"},
		{nodeAddCommand(), []string{"--via", "tcp", "--at", "192.168.1.5", "--keep"}, post, obj{"via": "tcp", "server": "192.168.1.5", "keep": true}, "Kild is installed there already? echo x"},
		{nodeAddCommand(), []string{"berlin-1", "--via", "tailscale"}, post, obj{"name": "berlin-1", "via": "tailscale"}, "curl x"},
		{nodeSetCommand(), []string{"berlin-1", "--via", "tcp", "--at", "192.168.1.5"}, set, obj{"via": "tcp", "server": "192.168.1.5", "keep": false}, "198.51.100.7 over TCP"},
		{nodeSetCommand(), []string{"berlin-1", "--via", "tailscale"}, set, obj{"via": "tailscale"}, "berlin-1"},
		{nodeSetCommand(), []string{"kjt_1", "--via", "http"}, token, obj{"via": "http"}, "The machine goes on over HTTP within a few seconds"},
	} {
		out, errs, err := runPlacement(t.Context(), t, f, false, false, x.cmd, x.args...)
		if err != nil {
			t.Fatalf("%v: %v", x.args, err)
		}
		want, _ := json.Marshal(x.sent)
		if got, _ := json.Marshal(f.body(t, x.at)); string(got) != string(want) {
			t.Errorf("%v sends %s, want %s", x.args, got, want)
		}
		hasAll(t, strings.Join(x.args, " "), out+errs, x.says)
	}

	needs = true // nobody is there to ask, so the answer has to do
	n := f.count(post)
	_, _, err := runPlacement(t.Context(), t, f, false, false, nodeAddCommand(), "--via", "tcp")
	hasAll(t, "the error", errorText(t, err, "address_needed"), "TCP needs a direct address", "kild nodes add --via tcp --at 192.168.1.5")
	if f.count(post) != n+1 {
		t.Errorf("it asked %d times", f.count(post)-n)
	}
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeSetCommand(), "kjt_1", "--region", "eu-west")
	hasAll(t, "the error", errorText(t, err, "usage"), "Only --via works with a join command", "kild nodes set kjt_1 --via http")
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeSetCommand(), "berlin-1", "--via", "tcp", "--keep")
	hasAll(t, "the error", errorText(t, err, "usage"), "--keep needs --at", "kild nodes set berlin-1 --via tcp --at <address> --keep")
}
