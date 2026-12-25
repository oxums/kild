package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Virtual machines (D368): what a vm resource may say, wherever it is said,
// and who may do what. Their life through the API is test/parity (TestVirtualMachines).

const (
	vmImage = "debian/13/cloud"
	// A key made for this test; nobody has its private half.
	testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBfPAG8ZpAdnv+zZbERNN8gHGsgggF7vO8tDCZqYh8eU test"
)

func newVM(name string, more map[string]any) map[string]any {
	in := map[string]any{"name": name, "kind": "vm", "source": map[string]any{"image": vmImage}}
	for k, v := range more {
		in[k] = v
	}
	return map[string]any{"op": "create", "input": in}
}

func TestVMInput(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	changes := "/v1/environments/" + p.Environment.ID + "/changeset/changes"

	cfg := func(k string, v any) map[string]any { return map[string]any{"config": map[string]any{k: v}} }
	for _, tc := range []struct {
		name, code, says string
		in               map[string]any
	}{
		{"no system", "vm_image", "debian/13/cloud", map[string]any{"source": map[string]any{"image": ""}}},
		{"another server's image", "vm_image", "GET /v1/vms/images", map[string]any{"source": map[string]any{"image": "https://evil.example/images:x"}}},
		{"an option in the image", "vm_image", "", map[string]any{"source": map[string]any{"image": "debian/13/cloud\nraw.qemu: x"}}},
		{"a private key", "vm_ssh_key", "never the private key", cfg("sshKeys", []string{"-----BEGIN OPENSSH PRIVATE KEY-----"})},
		{"two keys in one", "vm_ssh_key", "", cfg("sshKeys", []string{testKey + "\n" + testKey})},
		{"cloud-init without a first line", "vm_cloud_init", "#cloud-config", cfg("cloudInit", "packages: [nginx]")},
		{"cloud-init with a tab", "vm_cloud_init", "YAML", cfg("cloudInit", "#cloud-config\nusers:\n\t- x")},
		{"placement", "vm_placement", "", cfg("placement", map[string]any{"nodes": []string{"server"}})},
		{"a volume", "", "", map[string]any{"volumes": []map[string]any{{"volume": "res_x", "mountPath": "/data"}}}},
		{"a disk that is too small", "", "", cfg("sizeBytes", 1)},
	} {
		pr := owner.fails(422, tc.code, "POST", changes, newVM("Box", tc.in))
		if !strings.Contains(pr.Detail, tc.says) {
			t.Errorf("%s: %q does not say %q", tc.name, pr.Detail, tc.says)
		}
	}

	owner.ok("POST", changes, newVM("Box", cfg("sshKeys", []string{testKey})), nil)
	id := resourcesOrDraft(owner, p.Environment.ID)["Box"]
	owner.fails(422, "", "POST", changes, map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"variables": map[string]any{"A": "1"}}})
	owner.fails(422, "binding_not_applicable", "POST", changes, map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"bindings": map[string]any{"backend": "ci_x"}}})
	// Nothing was made yet: every setting may still change, the disk too.
	owner.ok("POST", changes, map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"source": map[string]any{"image": "alpine/3.23/cloud"}, "config": map[string]any{"sizeBytes": 2 << 30}}}, nil)

	// The project file goes through the same checks.
	plan := "/v1/projects/" + p.Project.ID + "/iac/plan"
	file := func(image string) map[string]any {
		return map[string]any{"content": "version: 1\nproject: shop\nresources:\n  box:\n    kind: vm\n    spec:\n      source: {image: \"" + image + "\"}\nenvironments:\n  production: {}\n"}
	}
	owner.ok("POST", plan, file(vmImage), nil)
	var pb map[string]any
	owner.do("POST", plan, file("no such name"), &pb)
	if pb["code"] != "iac_invalid" || !strings.Contains(fmt.Sprint(pb), "Pick a system") {
		t.Errorf("project file: %v", pb)
	}
}

func TestVMRoles(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	env := "/v1/environments/" + p.Environment.ID
	owner.ok("POST", env+"/changeset/changes", newVM("Box", nil), nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	id := resourcesOrDraft(owner, p.Environment.ID)["Box"]
	at := "/v1/vms/" + id
	var v struct{ State, Message string }
	for end := time.Now().Add(20 * time.Second); v.State != "running"; time.Sleep(50 * time.Millisecond) {
		if owner.ok("GET", at, nil, &v); time.Now().After(end) {
			t.Fatalf("it is %+v", v)
		}
	}

	eve := h.user(owner, "eve@example.com", "user") // of another team
	eve.fails(404, "not_found", "GET", at, nil)
	eve.fails(404, "not_found", "POST", at+"/stop", map[string]any{"force": true})

	svc, _ := owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	owner.fails(400, "not_a_vm", "POST", "/v1/vms/"+svc+"/stop", map[string]any{})
	owner.fails(409, "", "GET", "/v1/resources/"+id+"/fs?path=/", nil)

	var audit struct{ Items []struct{ Action string } }
	owner.ok("POST", at+"/stop", map[string]any{"force": true}, &v)
	owner.ok("GET", "/v1/audit?limit=20", nil, &audit)
	found := false
	for _, a := range audit.Items {
		found = found || a.Action == "vm.forced_off"
	}
	if v.State != "stopped" || !found {
		t.Errorf("state %s, audited %v (%+v)", v.State, found, audit.Items)
	}
}
