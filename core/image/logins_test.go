package image

import (
	"strings"
	"testing"
)

func TestWithDockerConfig(t *testing.T) {
	regs := []Registry{{Host: "registry.local:5000", Insecure: true}}
	raw := `{"auths":{"https://index.docker.io/v1/":{"auth":"bWU6czNjcjN0"},"registry.local:5000":{"username":"u","password":"p"}}}`
	got, err := WithDockerConfig(regs, raw)
	if err != nil {
		t.Fatal(err)
	}
	byHost := map[string]Registry{}
	for _, r := range got {
		byHost[r.Host] = r
	}
	if r := byHost["docker.io"]; r.Username != "me" || r.Password != "s3cr3t" {
		t.Fatalf("docker hub: %+v", r)
	}
	if r := byHost["registry.local:5000"]; r.Username != "u" || r.Password != "p" || !r.Insecure {
		t.Fatalf("local: %+v", r)
	}
	if regs[0].Username != "" {
		t.Fatal("input slice was modified")
	}
	if _, err := WithDockerConfig(nil, `{"credsStore":"desktop"}`); err == nil || !strings.Contains(err.Error(), "credential helper") {
		t.Fatalf("credsStore: %v", err)
	}
	if _, err := WithDockerConfig(nil, `not json`); err == nil {
		t.Fatal("bad json accepted")
	}
}
