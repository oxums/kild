package api

import (
	"encoding/json"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sshgw"
)

func connectDoc(t *testing.T) *domain.Document {
	t.Helper()
	spec := func(s string) json.RawMessage { return json.RawMessage(s) }
	return &domain.Document{Resources: map[string]*domain.Resource{
		"res_web":  {Kind: domain.KindService, Name: "web", Hostname: "web", Spec: spec(`{"source":{"image":"nginx:1"},"config":{"domains":[{"kind":"tcp","port":9000,"publicPort":19000}]}}`)},
		"res_db":   {Kind: domain.KindDatabase, Name: "db", Hostname: "db", Spec: spec(`{"source":{"image":"postgres:17"}}`)},
		"res_job":  {Kind: domain.KindCron, Name: "nightly", Hostname: "nightly"},
		"res_bkt":  {Kind: domain.KindBucket, Name: "media", Hostname: "media"},
		"res_vol":  {Kind: domain.KindVolume, Name: "data", Hostname: "data"},
		"res_cold": {Kind: domain.KindService, Name: "cold", Hostname: "cold", Variables: map[string]domain.Variable{"PORT": {Value: "80"}}},
	}}
}

func engines(r *domain.Resource) string {
	if r.Kind == domain.KindDatabase {
		return "postgres"
	}
	return ""
}

// Edge case 2: what has no TCP port is listed as unavailable, with why.
func TestNoTCPPort(t *testing.T) {
	fw, un := connectTargets(connectDoc(t), nil, 8080, engines)
	got := map[string][]int{}
	for _, f := range fw {
		got[f.Service] = append(got[f.Service], f.Port)
		if f.Host != f.Service+".internal" {
			t.Errorf("%s dialled as %s", f.Service, f.Host)
		}
	}
	if len(got["web"]) != 2 || got["web"][0] != 8080 || got["web"][1] != 9000 || len(got["db"]) != 1 || got["db"][0] != 5432 {
		t.Fatalf("forwards %v", got)
	}
	why := map[string]string{}
	for _, u := range un {
		why[u.Service] = u.Reason
	}
	if why["nightly"] == "" || why["media"] == "" || len(un) != 2 {
		t.Fatalf("unavailable %v (volumes are left out: they belong to their service)", why)
	}
	for _, f := range fw {
		if f.Service == "cold" && (f.Port != 80 || f.LocalPort != 10080) {
			t.Fatalf("port 80 suggested locally as %d, want 10080", f.LocalPort)
		}
	}
	if _, err := pickForwards(fw, un, []string{"media"}); err == nil {
		t.Fatal("a bucket was forwarded")
	}
	if got, err := pickForwards(fw, un, []string{"web:7000"}); err != nil || len(got) != 1 || got[0].Port != 7000 {
		t.Fatalf("a service's other port: %v %v", got, err)
	}
	if _, err := pickForwards(fw, un, []string{"nope"}); err == nil {
		t.Fatal("an unknown service")
	}
}

// Edge case 4: with everything asleep there is nothing to dial from, and
// the session says to wake it (the handler answers environment_asleep).
func TestSleepingEnvironment(t *testing.T) {
	doc := connectDoc(t)
	serving := map[string]*domain.Deployment{"res_web": {State: domain.DeploySleeping}, "res_db": {State: domain.DeploySleeping}}
	fw, _ := connectTargets(doc, serving, 8080, engines)
	if connectJump(doc, fw) != "" {
		t.Fatal("a sleeping service was picked to dial from")
	}
	for _, f := range fw {
		if f.Service != "cold" && f.State != "asleep" {
			t.Fatalf("%s is %s", f.Service, f.State)
		}
	}
	serving["res_db"] = &domain.Deployment{State: domain.DeployActive}
	fw, _ = connectTargets(doc, serving, 8080, engines)
	if j := connectJump(doc, fw); j != "res_db" {
		t.Fatalf("jump %q, want the running database", j)
	}
	serving["res_web"] = &domain.Deployment{State: domain.DeployActive}
	fw, _ = connectTargets(doc, serving, 8080, engines)
	if j := connectJump(doc, fw); j != "res_web" {
		t.Fatalf("jump %q, want a running service first", j)
	}
}

// Edge case 17: a ports-mode destination goes through the gateway's own
// forwarding rule (the API answers forward_refused; TestConnectAPI calls it).
func TestForwardRule(t *testing.T) {
	for host, ok := range map[string]bool{"web.internal": true, "10.89.0.7": true, "example.com": false, "1.1.1.1": false, "169.254.169.254": false} {
		if err := sshgw.ForwardAllowed(host, false); (err == nil) != ok {
			t.Errorf("%s: %v", host, err)
		}
	}
	if err := sshgw.ForwardAllowed("1.1.1.1", true); err != nil {
		t.Errorf("sshgw.forward.public on: %v", err)
	}
	if err := sshgw.ForwardAllowed("169.254.169.254", true); err == nil {
		t.Error("the metadata address was forwarded")
	}
}
