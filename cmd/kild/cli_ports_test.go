package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const (
	portServersURL = "/v1/resources/res_web/ports/servers"
	changesURL     = "/v1/environments/env_prod/changeset/changes"
	applyURL       = "/v1/environments/env_prod/changeset/apply"
	berlinURL      = "/v1/nodes/berlin"
)

// portsKild is a server whose service web has TCP and UDP port 25565 and UDP
// port 9987, the last one open on berlin; every change waits in the draft.
func portsKild(t *testing.T, more map[string]http.HandlerFunc) *fakeKild {
	t.Helper()
	routes := map[string]http.HandlerFunc{
		"GET /v1/tree": reply(obj{"projects": []obj{{"id": "prj_1", "name": "shop"}}, "environments": []obj{{"id": "env_prod", "projectId": "prj_1", "name": "production"}},
			"resources": []obj{{"id": "res_web", "environmentId": "env_prod", "kind": "service", "name": "web"}}}),
		"GET /v1/environments/env_prod/view": reply(obj{"id": "env_prod", "name": "production", "projectId": "prj_1", "resources": []obj{{"id": "res_web", "kind": "service", "name": "web",
			"config": obj{"domains": []obj{{"host": "web.example.com", "port": 80}, {"kind": "tcp", "port": 25565, "publicPort": 25565, "proxyProtocol": true}, {"kind": "udp", "port": 25565, "publicPort": 25565},
				{"kind": "udp", "port": 9987, "publicPort": 9987, "via": "nd_1"}}},
			"routePorts": []obj{{"kind": "tcp", "port": 25565, "state": "unreachable", "message": "A firewall drops it. Open it: ufw allow 25565/tcp", "address": "198.51.100.5:25565"},
				{"kind": "udp", "port": 9987, "state": "listening", "address": "203.0.113.7:9987", "via": "nd_1", "viaName": "berlin"}}}}}),
		"GET " + portServersURL: reply(obj{"items": []obj{
			{"id": "nd_1", "name": "berlin", "state": "reached", "usable": true, "address": "203.0.113.7:25565", "delayMs": 12.4},
			{"id": "nd_3", "name": "oslo", "state": "not_checked", "usable": true, "reason": "Only this Kild has a public address"},
			{"id": "server", "name": "server", "state": "not_reached", "current": true, "runsHere": true, "address": "198.51.100.5:25565", "reason": "A firewall drops it", "fix": "Open the port", "command": "ufw allow 25565/tcp", "on": "server"},
			{"id": "nd_2", "name": "rome", "state": "not_reached", "address": "192.0.2.9:25565", "reason": "Nothing came back", "fix": "Open the port", "command": "ufw allow 25565/tcp", "on": "rome"},
			{"id": "nd_4", "name": "lab", "state": "not_allowed", "reason": "lab carries no ports of services", "fix": "An admin can let it", "command": "kild nodes set lab --carries-ports on"}}}),
		"POST " + changesURL: reply(obj{"id": "cs_1", "changes": []obj{{"id": "ch_1", "resourceId": "res_web", "op": "update", "path": "config.domains", "impact": "none"}}}),
		"POST " + applyURL:   reply(obj{"revision": 7}),
	}
	for k, h := range more {
		routes[k] = h
	}
	return newFakeKild(t, routes)
}

func TestPortsList(t *testing.T) {
	f := portsKild(t, nil)
	out, _, err := runPlacement(t.Context(), t, f, false, false, portsCommand())
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "the list", out, "TCP 25565", "198.51.100.5:25565", "nobody outside gets to it", "ufw allow 25565/tcp", "UDP 25565", "not running, or not deployed yet", "UDP 9987", "on berlin", "open")
	out, _, err = runPlacement(t.Context(), t, f, true, false, portsCommand(), "web")
	var got []cliPort
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || len(got) != 3 || got[0].State != "unreachable" || got[2].State != "not_running" || got[1].Via != "nd_1" || got[0].ResourceID != "res_web" {
		t.Errorf("as JSON: %v %s", err, out)
	}
}

func TestPortServers(t *testing.T) {
	f := portsKild(t, nil)
	out, _, err := runPlacement(t.Context(), t, f, false, false, portServersCommand(), "web", "25565/tcp", "--check")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "the servers", out, "people outside get to it", "12 ms away from the service", "nobody could try it", "Only this Kild has a public address", "open there now", "Open the port (on rome):", "kild nodes set lab --carries-ports on")
	if strings.Index(out, "berlin") > strings.Index(out, "rome") {
		t.Errorf("not in the server's order:\n%s", out)
	}
	for args, want := range map[string]string{"25565": "TCP and for UDP", "80": "Its public ports: TCP 25565, UDP 25565, UDP 9987", "0": "is no port", "25565/sctp": "is no port"} {
		if _, _, err := runPlacement(t.Context(), t, f, false, false, portServersCommand(), "web", args); err == nil || !strings.Contains(err.Error()+err.(*cliError).Why, want) { //nolint:errorlint // only its own errors come here
			t.Errorf("%s: %v", args, err)
		}
	}
}

// What is sent when a port moves: that port alone changes, and a server nobody
// outside gets to is asked about.
func TestPortVia(t *testing.T) {
	via := func(f *fakeKild, port int) (tcp, udp any, n int) {
		t.Helper()
		b := f.body(t, "POST "+changesURL)
		list := b["patch"].(map[string]any)["config"].(map[string]any)["domains"].([]any)
		for _, raw := range list {
			d := raw.(map[string]any)
			if d["publicPort"] == float64(port) && d["kind"] == "tcp" {
				tcp = d["via"]
			} else if d["publicPort"] == float64(port) {
				udp = d["via"]
			}
		}
		return tcp, udp, len(list)
	}
	f := portsKild(t, nil)
	out, _, err := runPlacement(t.Context(), t, f, false, false, portViaCommand(), "web", "25565/tcp", "Berlin")
	if err != nil {
		t.Fatal(err)
	}
	if tcp, udp, n := via(f, 25565); tcp != "nd_1" || udp != nil || n != 4 {
		t.Errorf("sent tcp %v, udp %v, %d domains", tcp, udp, n)
	}
	hasAll(t, "stdout", out, "TCP 25565 of web opens on berlin", "People connect to 203.0.113.7:25565", "198.51.100.5:25565 stops working", "kild redeploy web")
	if f.count("POST "+applyURL) != 1 {
		t.Error("it was not applied")
	}

	// As it is unless an admin turned that off: the server applied it at once, and answers with what else waits in the draft.
	other := obj{"id": "ch_2", "resourceId": "res_web", "op": "update", "path": "variables.TOKEN", "impact": "restart"}
	draft := func(change obj) *fakeKild {
		return portsKild(t, map[string]http.HandlerFunc{"POST " + changesURL: reply(obj{"id": "cs_1", "changes": []obj{change, other}})})
	}
	f = draft(obj{"id": "ch_1", "resourceId": "res_db", "op": "update", "path": "config.domains", "impact": "deploy"})
	out, _, err = runPlacement(t.Context(), t, f, false, false, portViaCommand(), "web", "25565/tcp", "berlin")
	if hasAll(t, "applied by the server", out, "applied at once"); err != nil || f.count("POST "+applyURL) != 0 {
		t.Errorf("applied by the server: %v, and it deployed what else was staged", err)
	}
	// A new port was staged before: this waits in the draft with it, and nobody may take the port for open there.
	for _, args := range [][]string{{}, {"--stage"}} {
		f = draft(obj{"id": "ch_1", "resourceId": "res_web", "op": "update", "path": "config.domains", "impact": "restart"})
		out, _, err = runPlacement(t.Context(), t, f, false, false, portViaCommand(), append([]string{"web", "25565/tcp", "berlin"}, args...)...)
		if f.count("POST "+applyURL) != 0 {
			t.Error("it deployed what else was staged")
		} else if len(args) == 0 {
			hasAll(t, "waiting", errorText(t, err, "waits_in_draft"), "TCP 25565 of web does not open on berlin yet", "wait in your draft", "kild service apply web")
		} else if hasAll(t, "asked to wait", out, "in your draft, not applied", "kild service apply web"); err != nil {
			t.Errorf("asked to wait: %v", err)
		}
	}

	f = portsKild(t, nil)
	out, _, err = runPlacement(t.Context(), t, f, false, true, portViaCommand(), "web", "9987", "--here")
	if _, udp, _ := via(f, 9987); err != nil || udp != nil {
		t.Errorf("back here: %v, via %v\n%s", err, udp, out)
	}

	f = portsKild(t, nil)
	_, _, err = runPlacement(t.Context(), t, f, false, false, portViaCommand(), "web", "25565/tcp", "rome")
	hasAll(t, "a server nobody gets to", errorText(t, err, "confirmation_required"), "Nothing came back", "ufw allow 25565/tcp", "kild ports via web 25565/tcp rome --yes")
	_, _, err = runPlacement(t.Context(), t, f, false, true, portViaCommand(), "web", "25565/tcp", "lab")
	hasAll(t, "a server that carries none", errorText(t, err, "not_allowed"), "lab cannot open TCP 25565", "kild nodes set lab --carries-ports on")
	_, _, err = runPlacement(t.Context(), t, f, false, true, portViaCommand(), "web", "25565/tcp", "paris")
	hasAll(t, "a server there is none of", errorText(t, err, "not_found"), "berlin, oslo, server, rome, lab")
	_, _, err = runPlacement(t.Context(), t, f, false, true, portViaCommand(), "web", "25565/tcp")
	hasAll(t, "none named", errorText(t, err, "usage"), "--here", "kild ports servers web")
	if f.count("POST "+changesURL) != 0 {
		t.Error("something was changed all the same")
	}
	if _, _, err = runPlacement(t.Context(), t, f, false, true, portViaCommand(), "web", "25565/tcp", "rome"); err != nil {
		t.Errorf("with --yes: %v", err)
	}
	out, _, err = runPlacement(t.Context(), t, f, false, false, portViaCommand(), "web", "25565/tcp", "oslo", "--stage")
	hasAll(t, "a server nobody could try", out, "Only this Kild has a public address", "kild nodes set oslo --address")
	if err != nil || f.count("POST "+applyURL) != 1 {
		t.Errorf("--stage: %v, applied %d times", err, f.count("POST "+applyURL))
	}
}

// Renaming a server or changing its settings asks when public ports open there, and a script gets the whole line to run.
func TestNodeWithPortsAsks(t *testing.T) {
	const why = "Nobody can connect to the public ports that open on berlin any more. Ports: TCP 25565 of web."
	node := obj{"id": "nd_1", "name": "berlin", "state": "ready"}
	f := portsKild(t, map[string]http.HandlerFunc{"PATCH " + berlinURL: reply(node)})
	asks := portsKild(t, map[string]http.HandlerFunc{"PATCH " + berlinURL: func(w http.ResponseWriter, _ *http.Request) {
		problemReply(w, 428, "confirmation_required", "Confirmation required", why+` Repeat the request with "confirm": true.`)
	}})
	for _, tc := range []struct {
		cmd  func() *cobra.Command
		args []string
		line string
	}{
		{nodeSetCommand, []string{"berlin", "--carries-ports", "off", "--address", "203.0.113.7,2001:db8::7", "--port-name", ""}, "kild nodes set berlin --address 203.0.113.7,2001:db8::7 --carries-ports=off --port-name=''"},
		{func() *cobra.Command { return registered("nodes", "rename") }, []string{"berlin", "big berlin"}, "kild nodes rename berlin 'big berlin'"},
	} {
		_, _, err := runPlacement(t.Context(), t, asks, false, false, tc.cmd(), tc.args...)
		text := errorText(t, err, "confirmation_required")
		if hasAll(t, tc.line, text, why, tc.line, "--yes"); strings.Contains(text, "kild_pat_test") || strings.Contains(text, "Repeat the request") {
			t.Errorf("%s: %s", tc.line, text)
		}
		if _, _, err = runPlacement(t.Context(), t, f, false, false, tc.cmd(), tc.args...); err != nil || f.body(t, "PATCH "+berlinURL)["confirm"] != nil {
			t.Errorf("%s: %v, sent %v", tc.line, err, f.body(t, "PATCH "+berlinURL))
		}
	}
	n := 0
	f = portsKild(t, map[string]http.HandlerFunc{"PATCH " + berlinURL: func(w http.ResponseWriter, _ *http.Request) {
		if n++; n == 1 {
			problemReply(w, 428, "confirmation_required", "Confirmation required", why)
			return
		}
		_ = json.NewEncoder(w).Encode(node)
	}})
	if _, _, err := runPlacement(t.Context(), t, f, false, true, nodeSetCommand(), "berlin", "--carries-ports", "off"); err != nil || f.body(t, "PATCH "+berlinURL)["confirm"] != true || f.body(t, "PATCH "+berlinURL)["carriesPorts"] != false {
		t.Errorf("with --yes: %v, sent %v", err, f.body(t, "PATCH "+berlinURL))
	}
}

// A switch says what it means before it starts, follows it to its end, and a failed one is an error with why.
func TestPortSwitch(t *testing.T) {
	const at = "/v1/resources/res_web/ports/tcp/25565/switch"
	looks, end := 0, "done"
	f := portsKild(t, map[string]http.HandlerFunc{
		"POST " + at: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("confirm") != "true" {
				w.WriteHeader(http.StatusPreconditionRequired)
				_ = json.NewEncoder(w).Encode(obj{"title": "Confirmation required", "detail": "web starts on berlin. People who are connected are cut off once. Repeat the request with ?confirm=true.", "status": 428, "code": "confirmation_required"})
				return
			}
			reply(obj{"id": "psw_1", "toName": "berlin", "state": "moving", "message": "web starts on berlin"})(w, r)
		},
		"GET /v1/resources/res_web/ports/switch": func(w http.ResponseWriter, r *http.Request) {
			if looks++; looks < 3 {
				reply(obj{"id": "psw_1", "toName": "berlin", "state": "moving", "message": "web starts on berlin"})(w, r)
				return
			}
			reply(obj{"id": "psw_1", "toName": "berlin", "state": end, "message": "web: how it ended."})(w, r)
		},
	})
	_, _, err := runPlacement(t.Context(), t, f, false, false, portSwitchCommand(), "web", "25565/tcp", "berlin")
	if why := wantCLIError(t, err, "confirmation_required", "kild ports switch web 25565/tcp berlin --yes"); !strings.Contains(why, "People who are connected are cut off once.") || strings.Contains(why, "Repeat the request") {
		t.Errorf("the question: %s", why)
	}
	out, _, err := runPlacement(t.Context(), t, f, false, true, portSwitchCommand(), "web", "25565/tcp", "berlin", "--poll", "1ms")
	if err != nil || looks != 3 {
		t.Fatalf("%v after %d looks", err, looks)
	}
	hasAll(t, "the end", out, "web: how it ended.")
	if b := f.body(t, "POST "+at); b["to"] != "berlin" {
		t.Errorf("sent %v", b)
	}
	end, looks = "failed", 0
	_, _, err = runPlacement(t.Context(), t, f, false, true, portSwitchCommand(), "web", "25565/tcp", "berlin", "--poll", "1ms")
	if why := wantCLIError(t, err, "switch_failed", "kild ports switch web 25565/tcp berlin"); !strings.Contains(why, "how it ended") {
		t.Errorf("a failed one: %s", why)
	}
	looks = 0
	if out, _, err = runPlacement(t.Context(), t, f, false, true, portSwitchCommand(), "web", "25565/tcp", "berlin", "--no-wait"); err != nil || looks != 0 {
		t.Errorf("--no-wait: %v, %d looks\n%s", err, looks, out)
	}
	hasAll(t, "without waiting", out, "web starts on berlin", "kild ports switch web")
	looks = 3
	if out, _, err = runPlacement(t.Context(), t, f, false, false, portSwitchCommand(), "web"); err != nil {
		t.Errorf("the last one: %v", err)
	}
	hasAll(t, "the last one", out, "web: how it ended.")
	_, _, err = runPlacement(t.Context(), t, f, false, true, portSwitchCommand(), "web", "25565/tcp")
	wantCLIError(t, err, "usage", "kild ports switch web 25565/tcp <server>")
}

// TestTheOnlyTCPPortNeedsNoName: scripts from before UDP ports had addresses go
// on where a service has one of each. Where there is a choice, it is asked for:
// an address must not lead to another port than the person meant.
func TestTheOnlyTCPPortNeedsNoName(t *testing.T) {
	tcp, udp, same := cliPort{Kind: "tcp", Port: 25565}, cliPort{Kind: "udp", Port: 9987}, cliPort{Kind: "udp", Port: 25565}
	if p, err := pickPort("web", []cliPort{udp, same, tcp}, 0, false, ""); err != nil || p != tcp {
		t.Errorf("without a name: %v %v", p, err)
	}
	if p, err := pickPort("web", []cliPort{tcp, same, udp}, 25565, true, ""); err != nil || p != same {
		t.Errorf("--port 25565 --udp: %v %v", p, err)
	}
	if p, err := pickPort("web", []cliPort{tcp, {Kind: "tcp", Port: 5432}, udp}, 0, false, ""); err == nil {
		t.Errorf("two TCP ports: it took %v", p)
	}
}
