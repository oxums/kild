package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

func testConfig() Config {
	var c Config
	_ = json.Unmarshal([]byte(`{"namePrefix":"kild-","maxMounts":3,"maxFiles":64,"maxFileKiB":1024,"defaultPids":4096,"shmSizeMiB":64,
		"stopGraceMs":10000,"logDriver":"json-file","logMaxMiB":20,"logFiles":5,"restartPolicy":"no","noFile":1048576,"aliasDomain":"internal",
		"healthDefaults":{"intervalMs":10000,"timeoutMs":5000,"retries":3}}`), &c)
	return c
}

func goodSpec() *containerv1.WorkloadSpec {
	return &containerv1.WorkloadSpec{
		WorkloadId: "w1", Image: &containerv1.Image{Ref: "nginx:alpine"},
		Process:   &containerv1.Process{Command: []string{"nginx", "-g", "daemon off;"}},
		Env:       map[string]string{"A": "1"},
		Resources: &containerv1.Resources{CpuMillis: 500, MemoryBytes: 128 << 20, Pids: 256, IoWeight: 100},
		Mounts:    []*containerv1.Mount{{VolumeId: "vol1", Path: "/data/", Name: "data"}},
		Ports:     []*containerv1.Port{{Port: 80, Protocol: containerv1.Protocol_PROTOCOL_TCP}, {Port: 53, Protocol: containerv1.Protocol_PROTOCOL_UDP}},
		Health:    &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Port: 80, Path: "/healthz"}}, Continuous: true},
		Stop:      &containerv1.StopPolicy{Signal: "SIGQUIT", GracePeriodMs: 2500},
		Labels:    map[string]string{"kild.environment": "env1", "kild.resource": "r1", "team": "a"},
	}
}

// What a stop frees is told apart from files, which the kernel takes back anyway. With cgroup v1 nobody can.
func TestMemoryKinds(t *testing.T) {
	for in, want := range map[string]string{
		`{"memory_stats":{"stats":{"anon":100,"shmem":20,"file":70,"inactive_file":30}}}`: "120 50",
		`{"memory_stats":{"stats":{"anon":0,"shmem":9,"file":3}}}`:                        "9 0",
		`{"memory_stats":{"stats":{"total_inactive_file":30,"rss":5}}}`:                   "unknown 0",
	} {
		var d statsDoc
		if err := json.Unmarshal([]byte(in), &d); err != nil {
			t.Fatal(err)
		}
		var s containerv1.WorkloadStats
		d.memoryKinds(&s)
		got := "unknown"
		if s.MemoryAnonBytes != nil {
			got = strconv.FormatUint(*s.MemoryAnonBytes, 10)
		}
		if got += " " + strconv.FormatUint(s.MemoryFileBytes, 10); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// The create request is the allowlist: nothing privileged can come out of it.
func TestBuildCreateAllowlist(t *testing.T) {
	c := testConfig()
	spec := goodSpec()
	p := plan{Instance: "inst", Handle: "kild-w1", Image: "docker.io/library/nginx:alpine", Network: "kild-env-env1",
		Volumes: map[string]string{"vol1": "kild-vol-vol1"}, Hostname: "web", Aliases: []string{"web", "web.internal"}}
	body := buildCreate(spec, p, c, "hash", time.UnixMilli(1000))
	raw, _ := json.Marshal(body)
	js := string(raw)
	for _, forbidden := range []string{"Privileged", "PidMode", "IpcMode", "Devices", "Binds", `"bind"`, "UsernsMode", "/var/run/docker.sock"} {
		if strings.Contains(js, forbidden) {
			t.Errorf("create body contains %s: %s", forbidden, js)
		}
	}
	hc := body.HostConfig
	if hc.CapDrop[0] != "ALL" || len(hc.CapAdd) != len(defaultCaps) || hc.SecurityOpt[0] != "no-new-privileges" {
		t.Errorf("security: drop %v add %v opt %v", hc.CapDrop, hc.CapAdd, hc.SecurityOpt)
	}
	if hc.NanoCPUs != 500_000_000 || hc.Memory != 128<<20 || hc.MemorySwap != hc.Memory || *hc.PidsLimit != 256 || hc.BlkioWeight != 100 {
		t.Errorf("limits: %+v", hc)
	}
	if len(hc.Mounts) != 1 || hc.Mounts[0] != (mountSpec{Type: "volume", Source: "kild-vol-vol1", Target: "/data"}) {
		t.Errorf("mounts: %+v", hc.Mounts)
	}
	if hc.NetworkMode != "kild-env-env1" || len(body.NetworkingConfig.EndpointsConfig["kild-env-env1"].Aliases) != 2 {
		t.Errorf("network: %s %+v", hc.NetworkMode, body.NetworkingConfig)
	}
	if body.Labels[labelManaged] != ID || body.Labels[labelInstance] != "inst" || body.Labels["kild.environment"] != "env1" || body.Labels["kild.label.team"] != "a" {
		t.Errorf("labels: %v", body.Labels)
	}
	if _, ok := body.ExposedPorts["53/udp"]; !ok || body.StopSignal != "SIGQUIT" || *body.StopTimeout != 3 {
		t.Errorf("ports %v stop %s %d", body.ExposedPorts, body.StopSignal, *body.StopTimeout)
	}
	if body.Healthcheck == nil || !strings.Contains(body.Healthcheck.Test[1], "http://127.0.0.1:80/healthz") {
		t.Errorf("health: %+v", body.Healthcheck)
	}
	if !strings.Contains(strings.Join(body.Env, "\n"), "KILD_VOLUME_MOUNT_PATH=/data") {
		t.Errorf("volume env missing: %v", body.Env)
	}
	if got := decodeSpec(body.Labels); got.WorkloadId != "w1" || got.Labels["team"] != "a" {
		t.Errorf("spec label round trip: %v", got)
	}
}

// Where NVIDIA's runtime is Docker's default one, a variable is enough to get
// every GPU of the machine. Neither an image nor a service gets one so (D381).
func TestVariablesGetNoGPU(t *testing.T) {
	var image string
	var env []string
	var asked int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/images/"):
			if asked++; image == "unknown" && asked > 1 {
				http.Error(w, `{"message":"the store is broken"}`, http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Architecture": "amd64", "Config": map[string]any{"Env": strings.Fields(image)}})
		case r.URL.Path == "/containers/create":
			var body createBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			env = body.Env
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost: // the start
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	b := newBackend(&sdk.Env{InstanceID: "vars", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if _, err := b.cfg.Set(json.RawMessage(`{"pullPolicy":"missing"}`)); err != nil {
		t.Fatal(err)
	}
	b.cl = &client{endpoint: srv.URL, base: srv.URL, http: srv.Client(), stream: srv.Client()}
	const none = "NVIDIA_VISIBLE_DEVICES=void"
	for _, c := range []struct {
		image, service string
		want           []string
	}{
		{"PATH=/bin", "", []string{"A=1"}},
		{"NVIDIA_VISIBLE_DEVICES=all", "", []string{"A=1", none}},
		{"CUDA_VERSION=9.0", "", []string{"A=1", none}},
		{"DOCKER_RESOURCE_GPU=all", "", []string{"A=1", "DOCKER_RESOURCE_GPU=void"}},
		{"PATH=/bin", "NVIDIA_VISIBLE_DEVICES", []string{"A=1", none}},
		{"NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_VISIBLE_DEVICES", []string{"A=1", none}},
		{"unknown", "", []string{"A=1", none}},
	} {
		image, env, asked = c.image, nil, 0
		spec := &containerv1.WorkloadSpec{WorkloadId: "w1", Image: &containerv1.Image{Ref: "app:1"}, Env: map[string]string{"A": "1"}}
		if c.service != "" {
			spec.Env[c.service] = "all"
			if d := validate(spec, testConfig(), engineInfo{}); len(d.Errors) > 0 || !slices.Contains(d.Ignored, "/env/"+c.service) {
				t.Errorf("the service is not told: %v", d)
			}
		}
		if err := b.create(t.Context(), &op{handle: "h", spec: spec}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(env, c.want) {
			t.Errorf("an image with %q and a service with %q: the container has %q, want %q", c.image, c.service, env, c.want)
		}
	}
	spec := goodSpec()
	spec.Resources.Gpus = 1
	if d := validate(spec, testConfig(), engineInfo{}); len(d.Errors) != 1 || d.Errors[0].Path != "/resources/gpus" || !strings.Contains(d.Errors[0].Message, "c/container or c/gvisor") {
		t.Errorf("a service with a GPU: %v", d.Errors)
	}
}

func TestValidate(t *testing.T) {
	e := engineInfo{Arch: "amd64", NCPU: 4}
	if d := validate(goodSpec(), testConfig(), e); len(d.Errors) > 0 {
		t.Fatalf("good spec rejected: %v", d.Errors)
	}
	s := goodSpec()
	s.Network = &containerv1.NetworkJoin{NetnsPath: "/run/netns/x"}
	s.Architecture = containerv1.Architecture_ARCHITECTURE_RISCV64
	s.Health = &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Http{Http: &containerv1.HttpProbe{Port: 80, Path: "/x';rm -rf /"}}}
	d := validate(s, testConfig(), e)
	want := map[string]bool{"/network/netnsPath": false, "/architecture": false, "/health/http/path": false}
	for _, er := range d.Errors {
		if _, ok := want[er.Path]; ok {
			want[er.Path] = true
		}
	}
	for p, ok := range want {
		if !ok {
			t.Errorf("no error at %s: %v", p, d.Errors)
		}
	}
	e.Emulated = []containerv1.Architecture{containerv1.Architecture_ARCHITECTURE_RISCV64}
	s = goodSpec()
	s.Architecture = containerv1.Architecture_ARCHITECTURE_RISCV64
	if d := validate(s, testConfig(), e); len(d.Errors) > 0 {
		t.Errorf("emulated architecture rejected: %v", d.Errors)
	}
}

func TestHandleFor(t *testing.T) {
	if h := handleFor("kild-", "abc_1.2"); h != "kild-abc_1.2" {
		t.Errorf("readable id: %s", h)
	}
	h := handleFor("kild-", "has spaces/and slashes")
	if !nameGrammar.MatchString(h) || h != handleFor("kild-", "has spaces/and slashes") {
		t.Errorf("hashed id: %s", h)
	}
}

func TestDemux(t *testing.T) {
	var buf bytes.Buffer
	frame := func(s byte, p string) {
		hdr := []byte{s, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(p))) //nolint:gosec // test data
		buf.Write(hdr)
		buf.WriteString(p)
	}
	frame(1, "out")
	frame(2, "err")
	frame(1, "")
	var got []string
	err := demux(&buf, func(s byte, p []byte) error {
		got = append(got, string(rune('0'+s))+string(p))
		return nil
	})
	if err != nil || strings.Join(got, ",") != "1out,2err,1" {
		t.Errorf("demux: %v %v", got, err)
	}
}

func TestLineSplitter(t *testing.T) {
	sp := &lineSplitter{carry: map[containerv1.LogStream][]byte{}}
	sp.add(containerv1.LogStream_LOG_STREAM_STDOUT, []byte("2026-01-02T03:04:05.123456789Z hel"))
	sp.add(containerv1.LogStream_LOG_STREAM_STDOUT, []byte("lo\r\nno-ts"))
	sp.flush()
	if len(sp.out) != 2 || sp.out[0].Text != "hello" || sp.out[0].TimeMs != time.Date(2026, 1, 2, 3, 4, 5, 123e6, time.UTC).UnixMilli() || sp.out[1].Text != "no-ts" {
		t.Errorf("lines: %v", sp.out)
	}
}

func TestFilesTar(t *testing.T) {
	data, err := filesTar([]*containerv1.FileMount{{Path: "/etc/app/conf.toml", Content: []byte("x=1"), Mode: 0o600, Uid: 10}})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	h, err := tr.Next()
	if err != nil || h.Name != "etc/app/conf.toml" || h.Mode != 0o600 || h.Uid != 10 {
		t.Fatalf("entry: %+v %v", h, err)
	}
	b, _ := io.ReadAll(tr)
	if string(b) != "x=1" {
		t.Errorf("content %q", b)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Errorf("want one entry (no directory entries that would chown existing dirs)")
	}
}

func TestRegistryAuth(t *testing.T) {
	a, err := registryAuth(`{"auths":{"ghcr.io":{"username":"me","password":"tok"}}}`, "ghcr.io", nil)
	if err != nil {
		t.Fatal(err)
	}
	dec, _ := base64.URLEncoding.DecodeString(a)
	if !strings.Contains(string(dec), `"password":"tok"`) || !strings.Contains(string(dec), `"serveraddress":"ghcr.io"`) {
		t.Errorf("auth %s", dec)
	}
	if a, _ := registryAuth(`{"auths":{"ghcr.io":{"username":"me","password":"tok"}}}`, "docker.io", nil); a != "" {
		t.Errorf("auth for another host: %s", a)
	}
	// The login Kild sends comes first, and only to its own host.
	old, login := `{"auths":{"ghcr.io":{"username":"me","password":"tok"}}}`, &containerv1.ImageAuth{Server: "ghcr.io", Username: "new", Password: "fresh"}
	a, _ = registryAuth(old, "ghcr.io", login)
	if dec, _ := base64.URLEncoding.DecodeString(a); !strings.Contains(string(dec), `"password":"fresh"`) {
		t.Errorf("the setting won over the login: %s", dec)
	}
	if a, _ := registryAuth("", "ghcr.io.example.com", login); a != "" {
		t.Errorf("a look-alike host got the login: %s", a)
	}
	a, _ = registryAuth("", "docker.io", &containerv1.ImageAuth{Server: "index.docker.io", Username: "u", Password: "p"})
	if a == "" {
		t.Error("docker.io did not get the login of index.docker.io")
	}
}

func TestEndpoints(t *testing.T) {
	c := testConfig()
	c.APIVersion = "1.41"
	if _, err := newClient("tcp://example.com:2376", &c); err == nil || !strings.Contains(err.Error(), "TLS client certificate") {
		t.Errorf("plain tcp must be refused: %v", err)
	}
	if _, err := newClient("http://x", &c); err == nil {
		t.Errorf("http:// must be refused")
	}
	cl, err := newClient("ssh://me@host:2222", &c)
	if err != nil || cl.base != "http://docker/v1.41" {
		t.Errorf("ssh: %v", err)
	}
	if apiMinor("1.41") != 41 || apiMinor("2.0") != -1 {
		t.Errorf("apiMinor")
	}
}

// TestConformance runs the container suite against a real daemon. Set
// KILD_DOCKER_CONFORMANCE to an instance config (JSON) or "1" for the
// defaults; objects are named kild-docker-* so they are easy to find.
func TestConformance(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE (1, or a config JSON) to run against a real Docker or Podman daemon")
	}
	if cfg == "1" {
		cfg = `{}`
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(cfg), &m); err != nil {
		t.Fatal(err)
	}
	if m["namePrefix"] == nil {
		m["namePrefix"] = "kild-docker-"
	}
	raw, _ := json.Marshal(m)
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "container", Filter: os.Getenv("KILD_DOCKER_RUN"),
		Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: raw})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		t.Logf("%-10s %-20s passed=%v skipped=%v %s %v", r.Kind, r.Scenario, r.Passed, r.Skipped, r.Duration.Round(time.Millisecond), r.Messages)
	}
	conformance.Report(t, results)
}

// TestDaemonFacts prints what c/docker learns from a real daemon and the
// errors it gives for broken setups (same switch as TestConformance).
func TestDaemonFacts(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	b := newBackend(&sdk.Env{InstanceID: "facts", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	full, _ := json.Marshal(defaultsOver(t, cfg))
	if err := b.configure(context.Background(), full); err != nil {
		t.Fatal(err)
	}
	fp, err := b.Fingerprint(context.Background(), connect.NewRequest(&containerv1.FingerprintRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	caps, _ := b.GetCapabilities(context.Background(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	t.Logf("fingerprint: %v", fp.Msg)
	t.Logf("capabilities: %v", caps.Msg.Capabilities)
	t.Logf("test connection: %v", b.test(context.Background(), full))
	for name, over := range map[string]map[string]any{
		"missing socket":  {"endpoint": "unix:///run/kild-docker-missing.sock"},
		"api too old":     {"apiVersion": "1.99"},
		"api below range": {"apiVersion": "1.12"},
		"plain tcp":       {"endpoint": "tcp://127.0.0.1:2375"},
	} {
		m := defaultsOver(t, cfg)
		for k, v := range over {
			m[k] = v
		}
		c, _ := json.Marshal(m)
		cc, _ := sdk.Decode[Config](c)
		_, _, err := probe(context.Background(), &cc)
		t.Logf("%s: %v", name, err)
	}
}

func defaultsOver(t *testing.T, cfg string) map[string]any {
	var schema struct {
		Properties map[string]struct {
			Default any `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(instanceSchema, &schema); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	for k, p := range schema.Properties {
		if p.Default != nil {
			m[k] = p.Default
		}
	}
	m["healthDefaults"] = map[string]any{"intervalMs": 10000, "timeoutMs": 5000, "retries": 3}
	if cfg != "1" {
		var over map[string]any
		if err := json.Unmarshal([]byte(cfg), &over); err != nil {
			t.Fatal(err)
		}
		for k, v := range over {
			m[k] = v
		}
	}
	return m
}

// TestFeatures checks on a real daemon what the conformance suite does not:
// limits read back from the cgroup, file mounts (archive API), a named
// volume, environment-network aliases and the daemon-side health check.
func TestFeatures(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	ctx := context.Background()
	m := defaultsOver(t, cfg)
	m["namePrefix"] = "kild-docker-"
	full, _ := json.Marshal(m)
	b := newBackend(&sdk.Env{InstanceID: "features", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if err := b.configure(ctx, full); err != nil {
		t.Fatal(err)
	}
	cl, _ := b.conn()
	vol := "v" + strconv.FormatInt(time.Now().UnixNano(), 36)
	labels := map[string]string{"kild.environment": "feat"}
	web := &containerv1.WorkloadSpec{WorkloadId: "feat-web", Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"},
		Resources: &containerv1.Resources{CpuMillis: 500, MemoryBytes: 64 << 20, Pids: 100},
		Files:     []*containerv1.FileMount{{Path: "/etc/kild/hello.txt", Content: []byte("hi from kild"), Mode: 0o640}},
		Mounts:    []*containerv1.Mount{{VolumeId: vol, Path: "/data"}},
		Health:    &containerv1.HealthCheck{Probe: &containerv1.HealthCheck_Exec{Exec: "test -f /etc/kild/hello.txt"}, IntervalMs: 500, Continuous: true},
		Network:   &containerv1.NetworkJoin{Hostname: "web"}, Labels: labels}
	client := &containerv1.WorkloadSpec{WorkloadId: "feat-client", Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"}, Labels: labels}
	defer func() {
		for _, s := range []*containerv1.WorkloadSpec{web, client} {
			_, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: handleFor("kild-docker-", s.WorkloadId)}))
		}
		_ = cl.do(ctx, "DELETE", "/volumes/"+objName("kild-docker-", "vol", vol), nil, nil, nil) // the test made it; c/docker never removes volumes
	}()
	for _, s := range []*containerv1.WorkloadSpec{web, client} {
		if _, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: s})); err != nil {
			t.Fatal(err)
		}
	}
	h := handleFor("kild-docker-", web.WorkloadId)
	deadline := time.Now().Add(60 * time.Second)
	for {
		w, err := b.describe(ctx, h)
		if err == nil && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && w.Health == containerv1.Health_HEALTH_HEALTHY {
			break
		}
		if op := b.opWorkload(h); op != nil && op.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
			t.Fatalf("apply failed: %s", op.Message)
		}
		if time.Now().After(deadline) {
			t.Fatalf("web never became healthy: %v %v", w, err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	out := func(handle string, cmd ...string) string {
		var created struct {
			ID string `json:"Id"`
		}
		if err := cl.do(ctx, "POST", "/containers/"+handle+"/exec", nil, map[string]any{"AttachStdout": true, "AttachStderr": true, "Cmd": cmd}, &created); err != nil {
			t.Fatalf("exec %v: %v", cmd, err)
		}
		conn, br, err := cl.hijack(ctx, "/exec/"+created.ID+"/start", map[string]any{"Detach": false})
		if err != nil {
			t.Fatalf("exec %v: %v", cmd, err)
		}
		defer func() { _ = conn.Close() }()
		var sb strings.Builder
		_ = demux(br, func(_ byte, p []byte) error { sb.Write(p); return nil })
		return strings.TrimSpace(sb.String())
	}
	e := b.info()
	t.Logf("engine %s rootless=%v unenforced=%v", e.Engine, e.Rootless, e.NoLimits)
	t.Logf("cgroup: %q", out(h, "sh", "-c", "cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/cpu.max /sys/fs/cgroup/pids.max 2>&1 | tr '\\n' ' '"))
	if got := out(h, "sh", "-c", "cat /etc/kild/hello.txt; stat -c ' %a' /etc/kild/hello.txt"); got != "hi from kild 640" {
		t.Errorf("file mount: %q", got)
	}
	if got := out(h, "sh", "-c", "touch /data/x && ls /data && echo $KILD_VOLUME_MOUNT_PATH"); got != "x\n/data" {
		t.Errorf("volume: %q", got)
	}
	if got := out(handleFor("kild-docker-", client.WorkloadId), "sh", "-c", "wget -q -O /dev/null http://web.internal/ && echo ok-internal; wget -q -O /dev/null http://web/ && echo ok-short"); got != "ok-internal\nok-short" {
		t.Errorf("aliases: %q", got)
	}
	if got := out(h, "sh", "-c", "grep -E '^Cap(Eff|Prm)|NoNewPrivs' /proc/1/status | tr '\\t\\n' '  '"); !strings.Contains(got, "NoNewPrivs: 1") {
		t.Errorf("security: %q", got)
	} else {
		t.Logf("security: %s", got)
	}
}

func TestParseStatLine(t *testing.T) {
	cases := []struct {
		line          string
		name          string
		dir, link     bool
		special       bool
		mode          uint32
		size, mtimeMs int64
	}{
		{line: "81a4:10:1700000000:0:0:/tmp/a:b.txt", name: "a:b.txt", mode: 0o644, size: 10, mtimeMs: 1700000000000},
		{line: "41ed:4096:1:1000:1000:/tmp/sub", name: "sub", dir: true, mode: 0o755, mtimeMs: 1000},
		{line: "a1ff:7:1:0:0:/tmp/l", name: "l", link: true, mode: 0o777, mtimeMs: 1000},
		{line: "21b6:0:1:0:0:/tmp/null", name: "null", special: true, mode: 0o666, mtimeMs: 1000},
	}
	for _, c := range cases {
		e := parseStatLine(c.line, "/tmp")
		if e == nil || e.Name != c.name || e.IsDir != c.dir || e.IsLink != c.link || e.Special != c.special || e.Mode != c.mode || int64(e.Size) != c.size || e.ModifiedMs != c.mtimeMs {
			t.Errorf("%q: got %+v", c.line, e)
		}
	}
	for _, bad := range []string{"", "find: x: Permission denied", "zz:1:1:0:0:/tmp/x", "81a4:1:1:0:0:/etc/x"} {
		if e := parseStatLine(bad, "/tmp"); e != nil {
			t.Errorf("%q: want nil, got %+v", bad, e)
		}
	}
	if e := parseStatLine("41ed:1:1:0:0:/proc", "/"); e == nil || !e.Special {
		t.Errorf("/proc must be listed as special: %+v", e)
	}
}

func TestHostPattern(t *testing.T) {
	for _, ok := range []string{"127.0.0.1", "web.internal", "::1", "db_1"} {
		if !hostPattern.MatchString(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "-e/bin/sh", "a b", "a;b", "$(x)"} {
		if hostPattern.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestForwardAndList checks the paths conformance does not reach: the
// port-forward helper for an image without nc (nginx's Debian image), and
// directory listings through exec and through the archive fallback.
func TestForwardAndList(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	ctx := context.Background()
	m := defaultsOver(t, cfg)
	m["namePrefix"] = "kild-docker-"
	full, _ := json.Marshal(m)
	b := newBackend(&sdk.Env{InstanceID: "forward", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if err := b.configure(ctx, full); err != nil {
		t.Fatal(err)
	}
	cl, _ := b.conn()
	spec := &containerv1.WorkloadSpec{WorkloadId: "fwd-web", Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27"}}
	h := handleFor("kild-docker-", spec.WorkloadId)
	defer func() { _, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})) }()
	if _, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec})); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(120 * time.Second)
	var ins inspectDoc
	for {
		var err error
		if ins, err = b.inspect(ctx, h); err == nil && ins.State.Status == "running" {
			break
		}
		if op := b.opWorkload(h); op != nil && op.State == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
			t.Fatalf("apply failed: %s", op.Message)
		}
		if time.Now().After(deadline) {
			t.Fatalf("never running: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if _, err := b.relay(ctx, h, h, "127.0.0.1", 80); !errors.Is(err, errNoRelay) {
		t.Fatalf("nginx:1.27 should have no relay tool, got %v", err)
	}
	var reply string
	for range 30 {
		start := time.Now()
		r, err := b.helperRelay(ctx, h, ins.State.StartedAt, "127.0.0.1", 80)
		if err != nil {
			t.Logf("helper: %v", err)
			time.Sleep(time.Second)
			continue
		}
		_, _ = r.Write([]byte("GET / HTTP/1.0\r\nHost: localhost\r\n\r\n"))
		data, _ := io.ReadAll(io.LimitReader(r, 64))
		_ = r.Close()
		reply = string(data)
		t.Logf("helper forward took %s", time.Since(start).Round(time.Millisecond))
		if strings.HasPrefix(reply, "HTTP/1.") {
			break
		}
	}
	if !strings.HasPrefix(reply, "HTTP/1.") {
		t.Fatalf("no HTTP reply through the helper: %q", reply)
	}
	t0 := time.Now()
	r, err := b.helperRelay(ctx, h, ins.State.StartedAt, "127.0.0.1", 81)
	if err == nil { // Docker: the stream ends instead, see relay
		_ = r.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.Copy(io.Discard, r)
		_ = r.Close()
		err = r.wait()
	}
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("closed port: want Unavailable, got %v", err)
	} else {
		t.Logf("closed port after %s: %v", time.Since(t0).Round(time.Millisecond), err)
	}
	for _, dir := range []string{"/", "/etc"} {
		t0 := time.Now()
		viaExec, err := b.listExec(ctx, h, dir)
		if err != nil {
			t.Fatalf("listExec %s: %v", dir, err)
		}
		t1 := time.Now()
		viaTar, err := b.listArchive(ctx, h, dir)
		if err != nil {
			t.Fatalf("listArchive %s: %v", dir, err)
		}
		names := func(r *filesv1.FilesResponse) map[string]bool {
			s := map[string]bool{}
			for _, e := range r.Entries {
				s[e.Name] = true
			}
			return s
		}
		a, z := names(viaExec), names(viaTar)
		t.Logf("%s: exec %d entries in %s, archive %d entries in %s (truncated %v)", dir, len(a), t1.Sub(t0).Round(time.Millisecond), len(z), time.Since(t1).Round(time.Millisecond), viaTar.Truncated)
		for n := range a {
			if !z[n] && !viaTar.Truncated && !underSystemPath(path.Join(dir, n)) { // Podman's archive leaves out the /proc, /sys and /dev mount points
				t.Errorf("%s: %s listed by exec, not by the archive", dir, n)
			}
		}
	}
	if _, err := b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})); err != nil {
		t.Fatal(err)
	}
	if err := cl.do(ctx, "GET", "/containers/"+b.helperName(h)+"/json", nil, nil, nil); !isStatus(err, 404) {
		t.Errorf("helper left after Delete: %v", err)
	}
}

// TestFilesLive runs the file calls against a real daemon with full errors
// (conformance reports only codes).
func TestFilesLive(t *testing.T) {
	cfg := os.Getenv("KILD_DOCKER_CONFORMANCE")
	if cfg == "" {
		t.Skip("set KILD_DOCKER_CONFORMANCE to run against a real daemon")
	}
	ctx := context.Background()
	m := defaultsOver(t, cfg)
	m["namePrefix"] = "kild-docker-"
	full, _ := json.Marshal(m)
	b := newBackend(&sdk.Env{InstanceID: "fileslive", Logger: slog.New(slog.DiscardHandler)})
	defer b.close()
	if err := b.configure(ctx, full); err != nil {
		t.Fatal(err)
	}
	spec := &containerv1.WorkloadSpec{WorkloadId: "files-web", Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"}}
	h := handleFor("kild-docker-", spec.WorkloadId)
	defer func() { _, _ = b.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})) }()
	if _, err := b.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: spec})); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(60 * time.Second); ; {
		if ins, err := b.inspect(ctx, h); err == nil && ins.State.Status == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never running")
		}
		time.Sleep(300 * time.Millisecond)
	}
	base := "/tmp/kild-live/a"
	res, err := b.mkdir(ctx, h, &filesv1.MkdirOp{Path: base + "/sub", Parents: true})
	t.Logf("mkdir -p: %+v %v", res, err)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.mkdir(ctx, h, &filesv1.MkdirOp{Path: "/tmp/nope/x"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("mkdir without parents: %v", err)
	}
	if _, err := b.mkdir(ctx, h, &filesv1.MkdirOp{Path: base}); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("mkdir existing: %v", err)
	}
	ls, err := b.list(ctx, h, &filesv1.ListOp{Path: "/tmp/kild-live"})
	t.Logf("list: %v %v", ls, err)
	st, err := b.stat(ctx, h, "/tmp/../../tmp/kild-live/a/sub")
	t.Logf("stat: %v %v", st, err)
	if err != nil || !st.Info.IsDir {
		t.Errorf("stat sub: %v %v", st, err)
	}
	if _, err := b.remove(ctx, h, &filesv1.RemoveOp{Path: "/tmp/kild-live"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("remove non-empty: %v", err)
	}
	if _, err := b.chmod(ctx, h, &filesv1.ChmodOp{Path: base, Mode: 0o700}); err != nil {
		t.Errorf("chmod: %v", err)
	}
	if _, err := b.rename(ctx, h, &filesv1.RenameOp{From: base, To: "/tmp/kild-live/b"}); err != nil {
		t.Errorf("rename: %v", err)
	}
	if st, err := b.stat(ctx, h, "/tmp/kild-live/b"); err != nil || st.Info.Mode != 0o700 {
		t.Errorf("after rename+chmod: %v %v", st, err)
	}
	if _, err := b.remove(ctx, h, &filesv1.RemoveOp{Path: "/tmp/kild-live", Recursive: true}); err != nil {
		t.Errorf("remove -r: %v", err)
	}
	if _, err := b.stat(ctx, h, "/tmp/kild-live"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("stat removed: %v", err)
	}
}

// Docker counts memory and swap together, and takes no swap limit without one for memory (D409, edge case 5).
func TestDockerMemorySwap(t *testing.T) {
	const m = 128 << 20
	n := func(v int64) *int64 { return &v }
	for name, c := range map[string]struct {
		memory uint64
		swap   *int64
		want   int64
	}{
		"nothing said":             {m, nil, m},
		"none":                     {m, n(0), m},
		"an amount":                {m, n(64 << 20), m + 64<<20},
		"any":                      {m, n(-1), -1},
		"without a memory limit":   {0, n(64 << 20), 0},
		"nothing said, no limit":   {0, nil, 0},
		"any without memory limit": {0, n(-1), 0},
	} {
		spec := goodSpec()
		spec.Resources.MemoryBytes, spec.Resources.MemorySwapBytes = c.memory, c.swap
		hc := buildCreate(spec, plan{Instance: "inst", Handle: "kild-w1", Image: "x", Network: "n"}, Config{}, "hash", time.UnixMilli(1000)).HostConfig
		if hc.Memory != int64(c.memory) || hc.MemorySwap != c.want { //nolint:gosec // small
			t.Errorf("%s: memory %d and swap %d, want %d", name, hc.Memory, hc.MemorySwap, c.want)
		}
		if got, want := swapNow(spec.Resources), c.want; c.memory > 0 && got != want && (want != -1 || got != anySwap) {
			t.Errorf("%s, while it runs: %d, want %d", name, got, want)
		}
	}
	a, b := goodSpec(), goodSpec()
	b.Resources.MemorySwapBytes = n(64 << 20)
	if specHash(a) != specHash(b) || b.Resources.MemorySwapBytes == nil {
		t.Error("another swap limit makes another container")
	}
	b = goodSpec()
	b.EnvDefaults = map[string]string{"GOMEMLIMIT": "1"}
	if specHash(a) != specHash(b) || len(b.EnvDefaults) != 1 {
		t.Error("another advice about memory makes another container (D419)")
	}
	for name, c := range map[string]struct {
		e           engineInfo
		ready, live bool
	}{"docker": {engineInfo{Engine: "docker", SwapLimit: true}, true, true}, "no accounting": {engineInfo{Engine: "docker"}, false, true},
		// Podman's Docker API never says yes on cgroup v2.
		"podman":                 {engineInfo{Engine: "podman", CgroupVersion: "2"}, true, false},
		"podman, no controllers": {engineInfo{Engine: "podman", CgroupVersion: "2", NoLimits: []string{"memory"}}, false, false},
		"podman, cgroup v1":      {engineInfo{Engine: "podman", CgroupVersion: "1"}, false, false}} {
		if l := swapLimit(c.e); l.Ready != c.ready || l.Live != c.live || !l.NeedsMemoryLimit || (l.Reason == "") != c.ready {
			t.Errorf("%s: %+v", name, l)
		}
	}
}
