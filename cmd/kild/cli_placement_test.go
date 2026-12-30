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
	"time"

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
	moved = with(planFits, obj{"from": "nd_1", "fromName": "berlin-1", "targets": []obj{
		{"node": "server", "name": "server", "fits": true, "kept": obj{"node": "server", "at": "2026-12-20T03:00:00Z", "until": "2026-12-27T03:00:00Z"}}, {"node": "nd_1", "name": "berlin-1", "why": "It is there now"}}})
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

func TestNodesWhere(t *testing.T) {
	place := obj{"on": true,
		"services": []obj{{"resourceId": "res_web", "replicas": []obj{
			{"replica": 0, "node": "server", "nodeName": "server", "state": "placed", "reason": "Fewest replicas there"},
			{"replica": 1, "state": "waiting", "reason": "No machine can run it now. lab-2: Not enough memory", "looked": []obj{{"name": "lab-2", "ok": false, "reason": "Not enough memory"}}},
			{"replica": 2, "node": "nd_1", "nodeName": "berlin-1", "state": "unreachable"}}}},
		"volumes": []obj{{"id": "vol_1", "name": "pgdata", "node": "nd_1", "nodeName": "berlin-1", "state": "unreachable",
			"kept": []obj{{"node": "server", "nodeName": "server", "at": "2026-12-20T03:00:00Z"}}}}}
	routes := map[string]http.HandlerFunc{"GET /v1/environments/env_prod/view": placeEnv, "GET " + placeURL: func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(place) }}
	f := newFakeKild(t, routes)
	out, _, err := runPlacement(t.Context(), t, f, false, false, nodeWhereCommand())
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "stdout", out, "web", "waits", "Its node does not answer; it waits for it", "kild volumes move pgdata --plan", "kild volumes delete-copy pgdata server")
	if n := strings.Count(out, "Not enough memory"); n != 1 {
		t.Errorf("the reason is there %d times", n)
	}
	for i, line := range strings.Split(out, "\n")[1:4] { // replicas count from 0, as in kild shell --replica
		if fs := strings.Fields(line); len(fs) < 3 || fs[2] != string(rune('0'+i)) {
			t.Errorf("replica %d: %q", i, line)
		}
	}
	place = obj{"on": false, "services": []obj{}, "volumes": []obj{}}
	if out, _, err = runPlacement(t.Context(), t, f, false, false, nodeWhereCommand()); err != nil {
		t.Fatal(err)
	}
	hasAll(t, "with one machine", out, "there are no other nodes", "kild nodes add")
}

func TestVolumeMovePlan(t *testing.T) {
	f := moveServer(t, nil, planFits)
	out, _, err := runPlacement(t.Context(), t, f, false, false, volumeMoveCommand(), "pgdata", "--plan")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "plan", out, "On server", "berlin-1", "can take it", "No arm64 image", "About 40 s to copy 2.0 GiB", "db is stopped for about 9 s", "kept for 7 days")
	if out, _, err = runPlacement(t.Context(), t, f, true, false, volumeMoveCommand(), "pgdata", "--plan"); err != nil || !json.Valid([]byte(out)) {
		t.Fatalf("--json: %v %s", err, out)
	}
	out, _, err = runPlacement(t.Context(), t, moveServer(t, nil, planBackup), false, false, volumeMoveCommand(), "pgdata", "--plan")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "plan of a lost volume", out, "berlin-1, which does not answer", "Newest backup", "kild volumes move pgdata --from-backup")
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

func TestVolumeMoveFollow(t *testing.T) {
	on := with(planFits, obj{"move": copying})
	undoing := func(more obj) obj {
		return with(planFits, obj{"move": with(copying, with(obj{"state": "undoing", "message": "Going back to server"}, more))})
	}
	run := func(t *testing.T, plans ...obj) (string, error) {
		_, errOut, err := runPlacement(t.Context(), t, moveServer(t, obj{"move": copying}, plans...), false, true, volumeMoveCommand(), "pgdata", "--to", "berlin-1", "--poll", "1ms")
		return errOut, err
	}
	t.Run("done, over a restart of the server", func(t *testing.T) {
		out, err := run(t, planFits, on, nil, on, moved)
		if err != nil {
			t.Fatal(err)
		}
		hasAll(t, "stderr", out, "Copying from server to berlin-1", "db is on berlin-1 now", "The old copy on server is deleted Dec 2")
		if n := strings.Count(out, "Copying from"); n != 1 {
			t.Errorf("a step is there %d times", n)
		}
	})
	t.Run("undone", func(t *testing.T) {
		_, err := run(t, planFits, on, undoing(obj{"error": "It did not start on berlin-1: exit code 1"}), planFits)
		hasAll(t, "the error", errorText(t, err, "move_failed"), "It did not start on berlin-1: exit code 1. db is on server as before", "kild volumes move pgdata --to berlin-1")
	})
	t.Run("cancelled by somebody", func(t *testing.T) {
		_, err := run(t, planFits, undoing(obj{"error": "It was cancelled", "cancelled": true}), planFits)
		hasAll(t, "the error", errorText(t, err, "move_cancelled"), "as before")
	})
	t.Run("asked again", func(t *testing.T) { // no flags: it goes on following, and starts nothing
		f := moveServer(t, nil, on, moved)
		_, out, err := runPlacement(t.Context(), t, f, false, false, volumeMoveCommand(), "pgdata", "--poll", "1ms")
		if err != nil || f.count("POST "+moveURL) != 0 {
			t.Fatal(err)
		}
		hasAll(t, "stderr", out, "db is on berlin-1 now")
	})
	t.Run("Ctrl+C", func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer stop()
		_, out, err := runPlacement(ctx, t, moveServer(t, nil, on), false, false, volumeMoveCommand(), "pgdata", "--poll", "10ms")
		if err != nil {
			t.Fatal(err)
		}
		hasAll(t, "stderr", out, "the move goes on", "kild volumes move pgdata --cancel")
	})
	t.Run("--json", func(t *testing.T) {
		out, _, err := runPlacement(t.Context(), t, moveServer(t, obj{"move": copying}, planFits), true, true, volumeMoveCommand(), "pgdata", "--to", "berlin-1")
		if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, "mov_1") {
			t.Fatalf("%v %s", err, out)
		}
	})
}

func TestVolumeMoveFromBackupAndCancel(t *testing.T) {
	f := moveServer(t, obj{"restore": obj{"id": "rst_9"}}, planBackup)
	_, out, err := runPlacement(t.Context(), t, f, false, true, volumeMoveCommand(), "pgdata", "--from-backup", "--to", "server")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "stderr", out, "does not use it yet", "kild backup restores show rst_9", "kild backup restores swap rst_9")
	if b := f.body(t, "POST "+moveURL); b["data"] != "backup" || b["to"] != "server" {
		t.Errorf("sent %v", b)
	}
	if _, out, err = runPlacement(t.Context(), t, f, false, false, volumeMoveCommand(), "pgdata", "--cancel"); err != nil {
		t.Fatal(err)
	}
	hasAll(t, "stderr", out, "Cancelled: pgdata stays where it was")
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

func TestNodesSet(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{"PATCH /v1/nodes/berlin-1": reply(obj{"id": "nd_1", "name": "berlin-1", "state": "ready", "region": "eu-central", "public": true, "publicAddresses": []string{"203.0.113.7"}})})
	out, _, err := runPlacement(t.Context(), t, f, false, false, nodeSetCommand(), "berlin-1", "--region", "eu-central", "--public", "--address", "203.0.113.7")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "stdout", out, "eu-central", "Serves public traffic, at 203.0.113.7")
	if b := f.body(t, "PATCH /v1/nodes/berlin-1"); b["region"] != "eu-central" || b["public"] != true {
		t.Errorf("sent %v", b)
	}
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeSetCommand(), "berlin-1")
	hasAll(t, "the error", errorText(t, err, "usage"), "--region")
}

// TestNodesShowTheirWay: every command says how a machine connects, and what to do
// where TCP does not get through.
func TestNodesShowTheirWay(t *testing.T) {
	node := obj{"id": "nd_1", "name": "berlin-1", "state": "ready", "address": "198.51.100.7", "via": "http"}
	shut := obj{"hostname": "edge-2", "reason": "192.168.1.5:7443 does not answer: a firewall in between probably drops TCP port 7443", "command": "sudo ufw allow 7443/tcp", "waits": true}
	away := with(node, obj{"id": "nd_2", "name": "away-1", "via": "tcp", "state": "unreachable", "stale": true, "blocked": shut, "detail": "TCP does not get through: use HTTP instead: kild nodes set away-1 --via http"})
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/nodes": reply(obj{"nodes": []obj{{"id": "server", "name": "server", "server": true, "state": "ready"}, node, away}, "listener": obj{"open": true},
			"joining": []obj{{"id": "kjt_1", "expiresAt": "2026-12-28T12:00:00Z", "blocked": shut}, {"id": "kjt_2", "expiresAt": "2026-12-28T12:00:00Z"},
				{"id": "kjt_3", "expiresAt": "2026-12-28T12:00:00Z", "blocked": with(shut, obj{"hostname": "edge-3", "switches": true})}, {"id": "kjt_4", "expiresAt": "2026-12-28T12:00:00Z", "blocked": with(shut, obj{"hostname": "edge-4", "switches": true, "waits": false})}}}),
		"GET /v1/nodes/away-1":     reply(away),
		"PATCH /v1/nodes/berlin-1": reply(with(node, obj{"public": true})),
		"GET /v1/nodes/mesh": reply(obj{"on": true, "enabled": true, "listed": true, "total": 1, "carried": 1, "members": []obj{}, "moves": []obj{}, "pool": obj{"ranges": []string{"10.98.0.0/16"}},
			"paths": []obj{{"a": "server", "aName": "server", "b": "nd_1", "bName": "berlin-1", "state": "carried", "via": "http", "latencyMs": 24, "reason": "Nothing arrives by UDP", "fix": "Let UDP port 51871 in"}}}),
	})
	for _, x := range []struct {
		cmd  *cobra.Command
		args []string
		want []string
	}{
		{registered("nodes", "list"), nil, []string{"berlin-1 ready HTTP", "away-1 unreachable, TCP is blocked TCP", "server ready, the server's own machine -",
			"TCP does not get through to edge-2", "192.168.1.5:7443 does not answer", "use HTTP instead: kild nodes set kjt_1 --via http", "A join command nobody ran yet",
			"edge-3 goes on over HTTP within a few seconds", "Run the same command on edge-4 again: it uses HTTP then"}},
		{registered("nodes", "show"), []string{"away-1"}, []string{"use HTTP instead: kild nodes set away-1 --via http", "on the server: sudo ufw allow 7443/tcp", "198.51.100.7 over TCP"}},
		{nodeSetCommand(), []string{"berlin-1", "--public"}, []string{"198.51.100.7 over HTTP", "Kild does not know at which address: kild nodes set berlin-1 --address <public IP>"}},
		{meshCommand(), nil, []string{"over HTTP", "24 ms", "server and berlin-1: Nothing arrives by UDP. Let UDP port 51871 in"}},
	} {
		out, _, err := runPlacement(t.Context(), t, f, false, false, x.cmd, x.args...)
		if err != nil {
			t.Fatal(err)
		}
		hasAll(t, "kild nodes "+x.cmd.Name(), strings.Join(strings.Fields(out), " "), x.want...) // whatever the columns' width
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

// TestJoinSaysTCPIsBlocked: whoever waits for a machine hears at once that TCP does
// not get through, with the fix, and the command for HTTP when that machine does not
// go on by itself.
func TestJoinSaysTCPIsBlocked(t *testing.T) {
	n := 0
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/nodes/join-tokens/kjt_1": func(w http.ResponseWriter, _ *http.Request) {
			n++
			t := obj{"id": "kjt_1", "blocked": obj{"hostname": "edge-2", "reason": "192.168.1.5:7443 does not answer", "command": "sudo ufw allow 7443/tcp"}}
			if n > 1 {
				t = obj{"id": "kjt_1", "nodeId": "nd_1"}
			}
			_ = json.NewEncoder(w).Encode(t)
		},
		"GET /v1/nodes/nd_1": reply(obj{"id": "nd_1", "name": "edge-2", "state": "ready", "via": "http"}),
	})
	wait := &cobra.Command{Use: "wait", RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		return waitJoin(cmd.Context(), c, "kjt_1", "curl x | sh -s -- --node --via http", time.Now().Add(time.Minute))
	}}
	out, errs, err := runPlacement(t.Context(), t, f, false, false, wait)
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "stderr", errs, "TCP does not get through to edge-2", "192.168.1.5:7443 does not answer.", "sudo ufw allow 7443/tcp", "Or run this there instead", "edge-2 is ready, over HTTP")
	hasAll(t, "stdout", out, "curl x | sh -s -- --node --via http")
}

// TestNodesTailnet: the machines of the tailnet that could become nodes, how one becomes
// one, and what is wrong when none can. Over Tailscale nobody is told to open a port in
// a firewall.
func TestNodesTailnet(t *testing.T) {
	tail := obj{"state": "up", "address": "100.64.0.2", "name": "kild-host.tail1234.ts.net", "machines": []obj{
		{"name": "berlin", "node": "berlin", "address": "100.64.0.5", "system": "linux", "online": true}, {"name": "rome", "node": "rome-2", "address": "100.64.0.6", "system": "linux", "online": false}}}
	rule := `{"src": ["*"], "dst": ["100.64.0.2"], "ip": ["tcp:7443"]}`
	node := obj{"id": "nd_1", "name": "edge-1", "via": "tailscale", "state": "unreachable", "stale": true, "address": "100.64.0.7", "public": true, "detail": "x",
		"blocked": obj{"via": "tailscale", "reason": "100.64.0.2:7443 does not answer", "rule": rule}}
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/nodes": func(w http.ResponseWriter, r *http.Request) {
			listener := obj{"open": true, "tailscale": tail}
			if tail == nil { // a server from before
				delete(listener, "tailscale")
			}
			_ = json.NewEncoder(w).Encode(obj{"nodes": []obj{node}, "joining": []obj{}, "listener": listener})
			if fresh := r.URL.Query().Get("fresh"); fresh != "" && fresh != "true" {
				t.Errorf("asked with %q", r.URL.RawQuery)
			}
		},
		"GET /v1/nodes/edge-1": reply(node),
	})
	run := func(asJSON bool, args ...string) string {
		t.Helper()
		out, _, err := runPlacement(t.Context(), t, f, asJSON, false, registered(append([]string{"nodes"}, args...)...), args[1:]...)
		if err != nil {
			t.Fatal(err)
		}
		if asJSON {
			return out
		}
		return strings.Join(strings.Fields(out), " ")
	}
	hasAll(t, "tailnet", run(false, "tailnet"), "kild-host.tail1234.ts.net", "berlin online 100.64.0.5", "rome offline 100.64.0.6", "Make one a node: kild nodes add berlin --via tailscale")
	var got struct{ Machines []struct{ Node string } }
	if err := json.Unmarshal([]byte(run(true, "tailnet")), &got); err != nil || len(got.Machines) != 2 {
		t.Errorf("--json: %v %+v", err, got)
	}
	hasAll(t, "list", run(false, "list"), "edge-1 unreachable, Tailscale is blocked Tailscale")
	show, _, err := runPlacement(t.Context(), t, f, false, false, registered("nodes", "show"), "edge-1")
	if err != nil || strings.Contains(show, "ufw") {
		t.Errorf("%v %s", err, show)
	}
	hasAll(t, "show", strings.Join(strings.Fields(show), " "), "under grants in the tailnet's access controls: "+rule, "100.64.0.7 over Tailscale", "Kild does not know at which address: kild nodes set edge-1 --address <public IP>")

	tail["machines"] = []obj{}
	hasAll(t, "nobody", run(false, "tailnet"), "Every Linux machine of the tailnet is a node already, or there is no other one")
	tail["state"], tail["problem"] = "stopped", "Tailscale is turned off on this host: sudo tailscale up"
	if out := run(false, "tailnet"); !strings.Contains(out, "sudo tailscale up") || strings.Contains(out, "no other one") {
		t.Error(out)
	}
	tail = nil
	if _, _, err := runPlacement(t.Context(), t, f, false, false, registered("nodes", "tailnet")); err == nil || !strings.Contains(err.Error(), "does not list the machines of its tailnet") {
		t.Errorf("an older server: %v", err)
	}
}

// TestStorageCommandsTakeAServer: a command that is only added to its noun has no
// --server and --token, ignores KILD_URL and KILD_TOKEN, and dies on Ctrl+C.
func TestStorageCommandsTakeAServer(t *testing.T) {
	for _, path := range []string{"volumes fix-permissions", "volumes move", "volumes delete-copy", "buckets ls", "buckets put", "buckets keys create", "snapshots delete", "nodes set", "nodes where", "nodes emulation", "nodes role", "nodes tailnet"} {
		c, _, err := root.Find(strings.Fields(path))
		if err != nil || c.CommandPath() != "kild "+path || c.Flags().Lookup("server") == nil {
			t.Errorf("kild %s has no --server (%v)", path, err)
		}
	}
}
