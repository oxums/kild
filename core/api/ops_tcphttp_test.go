package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tcphttp"
)

type tcpAddress struct {
	ID, Form, URL, Command, Service, Note, Why string
	Port, PublicPort, Open                     int
	Serving, SignIn, Disabled                  bool
	Clients                                    []struct{ Who, IP string }
}

// TCP addresses over the API (D324): made on a TCP port at once, listed,
// served under /tcp/ on Kild's own host, switched off, revoked with a
// confirmation, and out of reach of people outside the project.
func TestTCPAddresses(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	pg, _ := owner.stageService(p.Environment.ID, "Postgres")
	addrs := "/v1/resources/" + pg + "/tcp-addresses"
	owner.fails(404, "", "POST", addrs, map[string]any{"publicPort": 23456}) // staged only: nothing to carry yet
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": pg, "patch": map[string]any{"config": map[string]any{
		"domains": []map[string]any{{"kind": "tcp", "port": 5432, "publicPort": 23456}}}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.fails(422, "no_such_port", "POST", addrs, map[string]any{"publicPort": 23457})
	if p := owner.fails(409, "no_host", "POST", addrs, map[string]any{"publicPort": 23456, "form": "host"}); !strings.Contains(p.Detail, "form path") {
		t.Errorf("the refusal should name the way out: %s", p.Detail)
	}

	var a tcpAddress
	owner.ok("POST", addrs, map[string]any{"publicPort": 23456, "note": "for Ana"}, &a)
	if a.Form != "path" || a.Why == "" || a.URL != h.srv.URL+"/tcp/"+a.ID || a.Command != "kild-tcp "+a.URL || a.Port != 5432 || !a.Serving || a.SignIn || a.Service != "Postgres" || a.Note != "for Ana" {
		t.Fatalf("made: %+v", a)
	}
	var list []tcpAddress
	owner.ok("GET", env+"/tcp-addresses?resource="+pg, nil, &list)
	if len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("listed: %+v", list)
	}
	owner.ok("GET", env+"/tcp-addresses?resource=res_other", nil, &list)
	if len(list) != 0 {
		t.Fatalf("another service's: %+v", list)
	}

	// The address answers without a Kild session; the service is not deployed.
	res, err := http.Get(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("plain GET: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("GET", a.URL, nil)
	req.Header.Set("Accept", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Protocol, Name, State string
		Port                  int
	}
	_ = json.NewDecoder(res.Body).Decode(&info)
	_ = res.Body.Close()
	if info.Protocol != "kild-tcp.v1" || info.Name != "Postgres" || info.Port != 5432 || info.State != "stopped" { // it was never deployed
		t.Errorf("info: %+v", info)
	}
	refused := func(want int, code string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, res, err := websocket.Dial(ctx, a.URL, &websocket.DialOptions{Subprotocols: []string{"kild-tcp.v1"}})
		if err == nil {
			_ = c.CloseNow()
			t.Fatal("connected")
		}
		if res == nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != want || !strings.Contains(string(b), code) {
			t.Errorf("%d %s, want %d %s", res.StatusCode, b, want, code)
		}
	}
	refused(503, "target_down")

	owner.ok("PATCH", "/v1/tcp-addresses/"+a.ID, map[string]any{"disabled": true}, &a)
	if !a.Disabled || a.Note != "for Ana" {
		t.Errorf("switched off: %+v", a)
	}
	refused(410, "address_disabled")
	owner.ok("PATCH", "/v1/tcp-addresses/"+a.ID, map[string]any{"disabled": false, "note": ""}, &a)
	var d tcpAddress
	owner.ok("GET", "/v1/tcp-addresses/"+a.ID, nil, &d)
	if d.Disabled || d.Note != "" || d.Clients == nil {
		t.Errorf("one address: %+v", d)
	}

	// Someone outside the project learns nothing about it.
	other := h.user(owner, "bob@example.com", "user")
	for _, c := range []struct {
		method, path string
		body         any
	}{{"GET", "/v1/tcp-addresses/" + a.ID, nil}, {"PATCH", "/v1/tcp-addresses/" + a.ID, map[string]any{"disabled": true}}, {"DELETE", "/v1/tcp-addresses/" + a.ID + "?confirm=true", nil},
		{"POST", addrs, map[string]any{"publicPort": 23456}}, {"GET", env + "/tcp-addresses", nil}} {
		other.fails(404, "", c.method, c.path, c.body)
	}
	h.client().fails(401, "", "GET", "/v1/tcp-addresses/"+a.ID, nil)

	// A policy asks for a sign-in on the address too.
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": pg, "patch": map[string]any{"config": map[string]any{
		"access": map[string]any{"protected": true, "methods": map[string]any{"tokens": true}}}}}, nil)
	owner.do("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil) // nothing staged when it applied at once
	owner.ok("GET", "/v1/tcp-addresses/"+a.ID, nil, &d)
	if !d.SignIn {
		t.Error("the policy does not show")
	}
	refused(401, "sign_in_required")

	owner.fails(428, "", "DELETE", "/v1/tcp-addresses/"+a.ID, nil)
	owner.ok("DELETE", "/v1/tcp-addresses/"+a.ID+"?confirm=true", nil, nil)
	owner.fails(404, "", "GET", "/v1/tcp-addresses/"+a.ID, nil)
	refused(404, "not_found")

	var audit struct{ Items []struct{ Action string } }
	owner.ok("GET", "/v1/audit?limit=50", nil, &audit)
	seen := ""
	for _, e := range audit.Items {
		seen += e.Action + " "
	}
	for _, want := range []string{"tcp_address.create", "tcp_address.update", "tcp_address.revoke"} {
		if !strings.Contains(seen, want) {
			t.Errorf("%s is not in the audit log: %s", want, seen)
		}
	}
	var cl struct {
		Version string
		Items   []any
	}
	owner.ok("GET", "/v1/tcp-client", nil, &cl)
	if cl.Version != "" || cl.Items == nil || len(cl.Items) != 0 { // the harness is a development build
		t.Errorf("downloads: %+v", cl)
	}
}

// A database has a policy and machine tokens of its own, which its TCP
// addresses ask for (D327).
func TestDatabaseAccessGuardsItsTCPAddress(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "db", "kind": "database"}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	rev, err := h.st.GetRevision(context.Background(), p.Environment.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	db := ""
	for id := range rev.Document.Resources {
		db = id
	}
	change := func(cfg map[string]any) {
		t.Helper()
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": db, "patch": map[string]any{"config": cfg}}, nil)
		owner.do("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil) // nothing staged when it applied at once
	}
	change(map[string]any{"domains": []map[string]any{{"kind": "tcp", "port": 5432, "publicPort": 23456}}})
	change(map[string]any{"access": map[string]any{"protected": true, "methods": map[string]any{"tokens": true}}})
	var a tcpAddress
	owner.ok("POST", "/v1/resources/"+db+"/tcp-addresses", map[string]any{"publicPort": 23456}, &a)
	if !a.SignIn {
		t.Errorf("the policy does not show: %+v", a)
	}
	var tok struct {
		Value string `json:"value"`
	}
	owner.ok("POST", "/v1/resources/"+db+"/access/tokens", map[string]any{"name": "ci"}, &tok)
	for bearer, want := range map[string]int{"": 401, tok.Value: 503} { // let in, and nothing is deployed
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		o := &websocket.DialOptions{Subprotocols: []string{"kild-tcp.v1"}, HTTPHeader: http.Header{}}
		if bearer != "" {
			o.HTTPHeader.Set("Authorization", "Bearer "+bearer)
		}
		_, res, err := websocket.Dial(ctx, a.URL, o)
		cancel()
		if err == nil || res == nil || res.StatusCode != want {
			t.Errorf("with token %t: %v, want %d", bearer != "", err, want)
		}
	}
}

// Nobody gets a domain that is a TCP address's: its clients' sign-ins would
// go there.
func TestTCPAddressHostsAreTaken(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	a, b := owner.project("pa"), owner.project("pb")
	raw, _ := json.Marshal(tcphttp.Address{ID: "pg-abcdefgh", ProjectID: a.Project.ID, EnvironmentID: a.Environment.ID, ResourceID: "res_pg", PublicPort: 23456, Form: tcphttp.FormHost, Host: "pg-abcdefgh.apps.example.com"})
	if err := h.st.PutRecord(context.Background(), &store.Record{Kind: tcphttp.Kind, ID: "pg-abcdefgh", Scope: "environment", ScopeID: a.Environment.ID, Data: raw}); err != nil {
		t.Fatal(err)
	}
	web, _ := owner.stageService(b.Environment.ID, "web")
	take := map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"config": map[string]any{"domains": []map[string]any{{"kind": "custom", "host": "PG-abcdefgh.apps.example.com"}}}}}
	owner.fails(409, "domain_taken", "POST", "/v1/environments/"+b.Environment.ID+"/changeset/changes", take)
	var free struct {
		Available bool
		Code      string
	}
	owner.ok("GET", "/v1/domains/available?host=pg-abcdefgh.apps.example.com&environmentId="+b.Environment.ID+"&resourceId="+web, nil, &free)
	if free.Available || free.Code != "taken" {
		t.Errorf("%+v", free)
	}
	// Staged before the address was made: refused when applied.
	if err := h.st.DeleteRecord(context.Background(), tcphttp.Kind, "pg-abcdefgh"); err != nil {
		t.Fatal(err)
	}
	owner.ok("POST", "/v1/environments/"+b.Environment.ID+"/changeset/changes", take, nil)
	if err := h.st.PutRecord(context.Background(), &store.Record{Kind: tcphttp.Kind, ID: "pg-abcdefgh", Scope: "environment", ScopeID: a.Environment.ID, Data: raw}); err != nil {
		t.Fatal(err)
	}
	owner.fails(409, "domain_taken", "POST", "/v1/environments/"+b.Environment.ID+"/changeset/apply", map[string]any{"deploy": false})
}
