package bk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

func TestCacheSecretsStayOffArgv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", t.TempDir()) // no user config
	creds := filepath.Join(dir, "aws", "credentials")
	reg := &buildcachev1.CacheRef{Type: "registry", Attrs: map[string]string{"ref": "cache.example:5000/kild/ws/p/s/main:amd64"}, SecretAttrs: map[string]string{"username": "u", "password": "p@ss"}}
	s3 := &buildcachev1.CacheRef{Type: "s3", Attrs: map[string]string{"bucket": "b", "region": "r"}, SecretAttrs: map[string]string{"access_key_id": "AK", "secret_access_key": "SK"}}
	gha := &buildcachev1.CacheRef{Type: "gha", SecretAttrs: map[string]string{"token": "t"}}
	var warns []string
	warn := func(m string) { warns = append(warns, m) }
	cd := &buildcachev1.CacheDescriptors{Imports: []*buildcachev1.CacheRef{reg, s3, gha}, Exports: []*buildcachev1.CacheRef{s3}}

	// A daemon Kild didn't start: the s3 ref is skipped, never rendered with its keys.
	out, env, done, err := cacheSecrets(context.Background(), Tools{Addr: "tcp://x"}, cd, dir, warn)
	if err != nil {
		t.Fatal(err)
	}
	done()
	if len(out.Imports) != 1 || out.Imports[0] != reg || len(out.Exports) != 0 || len(warns) != 3 {
		t.Fatalf("kept %v / %v, warnings %q", out.Imports, out.Exports, warns)
	}
	for _, r := range out.Imports {
		if a := cacheAttrs(r, "src"); strings.Contains(a, "p@ss") || strings.Contains(a, "SK") {
			t.Fatalf("secret on the command line: %s", a)
		}
	}
	if len(env) != 1 || !strings.HasPrefix(env[0], "DOCKER_CONFIG=") {
		t.Fatalf("env %q", env)
	}
	b, err := os.ReadFile(filepath.Join(strings.TrimPrefix(env[0], "DOCKER_CONFIG="), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var dc struct {
		Auths map[string]struct{ Auth string }
	}
	if json.Unmarshal(b, &dc) != nil || dc.Auths["cache.example:5000"].Auth != "dTpwQHNz" { // base64("u:p@ss")
		t.Fatalf("docker config %s", b)
	}

	// Kild's daemon: the keys go to the 0600 credentials file for the build, and away after it.
	warns = nil
	tools := Tools{AWSCreds: creds, AWSProfile: "default"}
	out, _, done, err = cacheSecrets(context.Background(), tools, cd, dir, warn)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Exports) != 1 {
		t.Fatalf("s3 export dropped: %q", warns)
	}
	f, err := os.ReadFile(creds)
	if err != nil || !strings.Contains(string(f), "[default]\naws_access_key_id = AK\naws_secret_access_key = SK\n") {
		t.Fatalf("credentials file %q %v", f, err)
	}
	if st, _ := os.Stat(creds); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file mode %v", st.Mode())
	}

	// Other keys wait for the file; the same keys share it.
	other := &buildcachev1.CacheRef{Type: "s3", SecretAttrs: map[string]string{"access_key_id": "AK2", "secret_access_key": "SK2"}}
	got := make(chan func(), 1)
	go func() {
		_, _, d, err := cacheSecrets(context.Background(), tools, &buildcachev1.CacheDescriptors{Exports: []*buildcachev1.CacheRef{other}}, dir, func(string) {})
		if err != nil {
			t.Error(err)
		}
		got <- d
	}()
	_, _, same, err := cacheSecrets(context.Background(), tools, cd, dir, warn)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
		t.Fatal("a build with other keys did not wait")
	case <-time.After(200 * time.Millisecond):
	}
	same()
	done()
	d2 := <-got
	if f, _ := os.ReadFile(creds); !strings.Contains(string(f), "AK2") {
		t.Fatalf("second key set not written: %q", f)
	}
	d2()
	if _, err := os.Stat(creds); !os.IsNotExist(err) {
		t.Fatal("credentials file left behind after the builds")
	}

	// A line break would inject a section into the file.
	bad := &buildcachev1.CacheRef{Type: "s3", SecretAttrs: map[string]string{"access_key_id": "A\n[x]", "secret_access_key": "S"}}
	if _, _, _, err := cacheSecrets(context.Background(), tools, &buildcachev1.CacheDescriptors{Exports: []*buildcachev1.CacheRef{bad}}, dir, warn); err == nil {
		t.Fatal("line break accepted")
	}
}

func TestDaemonSpec(t *testing.T) {
	c := &Config{Registry: "127.0.0.1:5100", RegistryInsecure: true, Mirrors: true, MirrorPrefix: "mirror"}
	toml, spec := c.daemonSpec()
	if !strings.Contains(toml, `mirrors = ["127.0.0.1:5100/mirror/docker.io"]`) || strings.Count(toml, "http = true") != 1 || !strings.HasPrefix(spec, specVersion+":") {
		t.Fatalf("toml:\n%s\nspec %s", toml, spec)
	}
	c.MirrorUpstreams = []string{"ghcr.io"}
	if toml2, spec2 := c.daemonSpec(); spec2 == spec || strings.Contains(toml2, "docker.io") || !strings.Contains(toml2, "ghcr.io") {
		t.Fatalf("upstream list ignored:\n%s", toml2)
	}
	c.DaemonExtraArgs = []string{"--config=/etc/buildkit/buildkitd.toml"}
	if toml3, _ := c.daemonSpec(); toml3 != "" {
		t.Fatal("overrode the operator's own --config")
	}
	c.DaemonExtraArgs, c.Mirrors = nil, false
	if toml4, _ := c.daemonSpec(); toml4 != "" {
		t.Fatal("mirrors off still writes them")
	}
}
