package wasm

// The edge cases, and the test that pins each:
//
//	the binary is missing, then installed .......... TestMissingBinary
//	the process refuses to start, hangs ............ TestStartFails
//	settings: defaults, contradictions, bad ranges . TestSettings
//	Go and Rust disagree on the protocol ........... TestProtocolMatchesRust
//	the server's own variables reach the process ... TestDeployAndInvoke
//	upload: wrong digest, too big, wrong size, cut
//	  off, empty, no description, twice ............ TestUploads
//	the same upload twice at once .................. TestUploadsAtOnce
//	a link out of the artifact directory ........... TestArtifactLinks
//	unused components are removed, new ones kept ... TestSweep
//	deploy without the component ................... TestDeployAndInvoke
//	deploy of source files, bad ids, limits ........ TestValidate
//	the same deploy again; only the policy changed . TestDeployAgain
//	a component that does not load ................. TestDeployRefused
//	the file on disk was damaged ................... TestDamagedArtifact
//	a deploy that takes too long and then succeeds . TestDeployTooSlow
//	a component that stops the process ............. TestQuarantine
//	a bad deploy next to a good one ................ TestDeploysAtOnce
//	one of many stops each new process ............. TestFindsTheBadOne
//	calls during a crash and a restart ............. TestCrash
//	the process lives and does not answer .......... TestHangs
//	a signed call kept for the next process ........ TestRestore
//	new settings with a call running ............... TestSwap
//	new settings that do not start ................. TestSwapFails
//	settings that need no new process .............. TestLiveSettings
//	a new binary, a replaced DNS file .............. TestHostChanges
//	this server's addresses change ................. TestAddresses, TestNodeRules
//	restart of the component, a broken state file .. TestRestore
//	the component was killed, not closed ........... TestKilledComponent
//	close while a call runs ........................ TestCloseEndsTheProcess
//	a list of hosts, none, or "*" .................. TestNet
//	timeouts, busy, too big, half an answer ........ TestAnswers
//	logs: of a call, late, lost, paging ............ TestLogs
//	remove twice, while the process is down ........ TestRemove
//	everything at once ............................. TestTogether
//	gVisor wanted and not there, there, or broken .. TestGvisorWrapMissing, TestGvisorWrap
//	fuel, warm instances, a trusted .cwasm ......... TestLimitsReachTheRunner
//	a state directory too long for a socket ........ TestSocketPath
//	a function's token for Kild's data API ......... dataapi_test.go

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/helpers"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/fnstream"
	"github.com/lu2000luk/kild/sdk/go/require"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

func TestSettings(t *testing.T) {
	for _, i := range schema.Lint(instanceSchema, schema.Limits{}) {
		t.Error(i)
	}
	for _, p := range require.Lint([]require.Requirement{hostreq.FWasm, hostreq.Runsc}) {
		t.Error(p)
	}
	cfg, err := parse(nil)
	if err != nil || cfg.Binary != "f-wasm" || cfg.MemoryBytes != 128<<20 || cfg.Sandbox != "strict" || !slices.Equal(cfg.EgressDefault, []string{"*"}) {
		t.Fatalf("defaults %+v, %v", cfg, err)
	}
	if errs := check(json.RawMessage(`{}`)).Errors; len(errs) > 0 {
		t.Errorf("the defaults are refused: %v", errs)
	}
	for raw, path := range map[string]string{
		`{"defaultTimeoutMs":5000,"maxTimeoutMs":1000}`: "/defaultTimeoutMs",
		`{"maxMemoryTotal":1048576}`:                    "/maxMemoryTotal",
		`{"denyCidrs":["10.0.0.0/8","10.0.0.0/33"]}`:    "/denyCidrs/1",
		`{"allowCidrs":["example.com"]}`:                "/allowCidrs/0",
	} {
		if errs := check(json.RawMessage(raw)).Errors; len(errs) != 1 || errs[0].Path != path {
			t.Errorf("%s: errors %v, want one at %s", raw, errs, path)
		}
	}
}

// config.rs takes exactly the fields this package sends.
func TestProtocolMatchesRust(t *testing.T) {
	src, err := os.ReadFile("../../../tools/f-wasm/src/config.rs")
	if err != nil {
		t.Skip("the Rust source is not here")
	}
	for name, v := range map[string]any{"Config": hello{}, "Node": node{}, "FunctionSpec": spec{Compiled: &compiledSpec{}}, "Compiled": compiledSpec{}, "Egress": egress{}, "Listen": listen{}, "Access": access{}} {
		body := regexp.MustCompile(`(?s)pub struct ` + name + ` \{(.*?)\n\}`).FindSubmatch(src)
		if body == nil {
			t.Errorf("config.rs has no %s", name)
			continue
		}
		var want, got []string
		for _, f := range regexp.MustCompile(`(?m)^\s+pub (\w+):`).FindAllSubmatch(body[1], -1) {
			parts := strings.Split(string(f[1]), "_")
			for i := 1; i < len(parts); i++ {
				parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
			}
			want = append(want, strings.Join(parts, ""))
		}
		raw, _ := json.Marshal(v)
		var fields map[string]any
		_ = json.Unmarshal(raw, &fields)
		for k := range fields {
			got = append(got, k)
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: this package sends %v, config.rs takes %v", name, got, want)
		}
	}
}

func (b *bench) caps() *functionv1.Capabilities {
	b.Helper()
	res, err := b.c.GetCapabilities(b.Context(), connect.NewRequest(&functionv1.GetCapabilitiesRequest{}))
	if err != nil {
		b.Fatal(err)
	}
	return res.Msg.Capabilities
}

func TestMissingBinary(t *testing.T) {
	b := &bench{T: t, state: t.TempDir(), bin: t.TempDir()}
	b.open("")
	if c := b.caps(); c.Available || !strings.Contains(c.UnavailableReason, "(binary)") {
		t.Errorf("capabilities %v, want unavailable and which setting to correct", c)
	}
	if err := b.upload(component("x"), "x"); err != nil {
		t.Fatal(err)
	}
	_, err := b.tryDeploy(manifestOf("f", "1", "x"))
	wantErr(t, err, connect.CodeFailedPrecondition, "was not found")
	fakeBinary(t, b.bin)
	if _, err := b.tryDeploy(manifestOf("f", "1", "x")); err != nil {
		t.Errorf("deploy after the binary was installed: %v", err)
	}
	if c := b.caps(); !c.Available || !slices.Equal(c.Runtimes, []string{"f-wasm fake"}) || !c.Artifacts || !c.HttpStream || !c.EgressPolicy {
		t.Errorf("capabilities %v", c)
	}
	// The default name says how to get it.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	old := helpers.Default()
	defer helpers.SetDefault(old)
	helpers.SetDefault(helpers.New(helpers.Options{DataDir: t.TempDir(), Manifest: &helpers.Manifest{}})) // a system it has no release for
	if _, err := findBinary("f-wasm"); err == nil || !strings.Contains(err.Error(), "releases") || !strings.Contains(err.Error(), "tools/f-wasm") {
		t.Errorf("error %v, want where to get f-wasm", err)
	}
}

func TestStartFails(t *testing.T) {
	b := &bench{T: t, state: t.TempDir(), bin: t.TempDir()}
	fakeBinary(t, b.bin)
	b.mode(fakeMode{Fatal: "the sandbox did not start"})
	b.open("")
	b.eventually("the reason in the capabilities", func() bool {
		c := b.caps()
		return !c.Available && strings.Contains(c.UnavailableReason, "the sandbox did not start")
	})
	_, err := b.invoke("f", "/")
	wantErr(t, err, connect.CodeNotFound, "deploy it first")
	b.mode(fakeMode{Hang: true})
	if err := b.r.configure(t.Context(), b.config(`{"startTimeoutMs":300}`)); err != nil {
		t.Fatal(err)
	}
	b.eventually("a start that takes too long", func() bool { return strings.Contains(b.caps().UnavailableReason, "startTimeoutMs") })
	b.mode(fakeMode{})
	if err := b.r.configure(t.Context(), b.config("")); err != nil {
		t.Fatal(err)
	}
	b.deploy("f", "1", "x")
}

func TestDeployAndInvoke(t *testing.T) {
	t.Setenv("KILD_SECRET", "s3cret")
	b := newBench(t, "")
	m := manifestOf("f", "1", "x")
	m.Permissions = &functionv1.Permissions{Net: []string{"api.example.com:443"}}
	m.Egress = &functionv1.Egress{Allowlist: true, AllowCidrs: []string{"203.0.113.7/24", "198.51.100.1"}, AllowDomains: []string{"API.Stripe.com."}, Device: "kildgw0"}
	res, err := b.tryDeploy(m)
	if err != nil || !res.MissingArtifact || res.Deployment != nil || b.state1("f") != nil {
		t.Fatalf("deploy without the component: %v, %v; want missing_artifact and no change", res, err)
	}
	if err := b.upload(m.Artifact, "x"); err != nil {
		t.Fatal(err)
	}
	if res, err = b.tryDeploy(m); err != nil || res.MissingArtifact || res.Deployment.Runtime != "f-wasm fake" {
		t.Fatalf("deploy: %v, %v", res, err)
	}
	out, err := b.c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "f", InvocationId: "inv_1", Trigger: functionv1.Trigger_TRIGGER_QUEUE,
		Traceparent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		Request: &functionv1.HttpRequest{Method: "PUT", Path: "a%2Fb", Query: "c=1", Body: []byte("hi"), Headers: []*functionv1.Header{
			{Name: "Host", Value: "app.example.com"}, {Name: "X-A", Value: "1"}, {Name: "x-a", Value: "2"}, {Name: "Connection", Value: "close"}, {Name: "Transfer-Encoding", Value: "chunked"}}}}))
	if err != nil {
		t.Fatal(err)
	}
	e := b.read(out.Msg)
	if e.Method != "PUT" || e.URI != "/a%2Fb?c=1" || e.Host != "app.example.com" || e.Body != "hi" || !slices.Equal(e.Header["X-A"], []string{"1", "2"}) ||
		e.Header.Get("X-Kild-Fn-Trigger") != "queue" || e.Header.Get("Traceparent") == "" {
		t.Errorf("the function saw %+v", e)
	}
	if out.Msg.Usage.GetPeakMemoryBytes() != 65536 || out.Msg.DurationMs != 3 || len(out.Msg.Headers) == 0 {
		t.Errorf("answer %v", out.Msg)
	}
	for _, h := range out.Msg.Headers {
		if strings.HasPrefix(h.Name, "x-kild-fn-") {
			t.Errorf("header %s of the protocol reached the caller", h.Name)
		}
	}
	s := e.Spec
	if len(s.Env) != 2 || s.Env["KILD_TRIGGER_TOKEN"] != "tok" || s.Env["A"] != "1" {
		t.Errorf("env %v, want A and the trigger token", s.Env)
	}
	want := egress{Allowlist: true, Cidrs: []string{"203.0.113.0/24", "198.51.100.1/32"}, Domains: []string{"api.stripe.com"}, Device: "kildgw0", Net: []string{"api.example.com:443"}}
	if fmt.Sprint(s.Egress) != fmt.Sprint(want) || s.TimeoutMs != 30000 || s.Concurrency != 64 || s.MemoryBytes != 128<<20 {
		t.Errorf("spec %+v", s)
	}
	if strings.Contains(b.journal(), "leaked") {
		t.Errorf("the server's variables reached the process:\n%s", b.journal())
	}
	_, err = b.c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "f", InvocationId: "inv_1"}))
	wantErr(t, err, connect.CodeFailedPrecondition, "already ran")

	ep, err := b.c.GetStreamEndpoint(t.Context(), connect.NewRequest(&functionv1.GetStreamEndpointRequest{}))
	if err != nil || len(ep.Msg.Endpoint.Key) != 32 || ep.Msg.Endpoint.MaxAgeMs != 30000 {
		t.Fatalf("endpoint %v, %v", ep, err)
	}
	c := fnstream.New(ep.Msg.Endpoint)
	defer c.Close()
	r, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	sres, err := c.Do(t.Context(), r, fnstream.Call{FunctionID: "f", InvocationID: "s1", Trigger: "http", Timeout: time.Second})
	if err != nil || sres.StatusCode != 200 {
		t.Fatalf("a call on the endpoint: %v, %v", sres, err)
	}
	_ = sres.Body.Close()
}

// Without a list the function's net is the setting; "*" is no list.
func TestNet(t *testing.T) {
	r := newRunner(t.TempDir(), nil)
	r.arts = &artifacts{}
	for _, c := range []struct {
		own, def []string
		want     string
	}{
		{nil, []string{"*"}, "null"}, {nil, []string{}, "[]"}, {nil, []string{"a.com"}, `["a.com"]`},
		{[]string{"b.com"}, []string{"*"}, `["b.com"]`}, {[]string{"b.com", "*"}, []string{"a.com"}, "null"},
	} {
		r.cfg.EgressDefault = c.def
		s, _ := r.spec(&functionv1.Manifest{Artifact: component("x"), Permissions: &functionv1.Permissions{Net: c.own}})
		if raw, _ := json.Marshal(s.Egress.Net); string(raw) != c.want {
			t.Errorf("own %v, default %v: net %s, want %s", c.own, c.def, raw, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	b := newBench(t, `{"maxArtifactBytes":2000,"memoryBytes":67108864}`)
	for want, change := range map[string]func(*functionv1.Manifest){
		"/functionId":            func(m *functionv1.Manifest) { m.FunctionId = "" },
		"/files":                 func(m *functionv1.Manifest) { m.Files = []*functionv1.File{{Path: "index.ts"}} },
		"/files/1/path":          func(m *functionv1.Manifest) { m.Files = []*functionv1.File{{Path: "index.ts"}, {Path: "../x"}} },
		"/artifact":              func(m *functionv1.Manifest) { m.Artifact = nil },
		"/artifact/digest":       func(m *functionv1.Manifest) { m.Artifact.Digest = "sha256:../../x" },
		"/artifact/size":         func(m *functionv1.Manifest) { m.Artifact.Size = 2001 },
		"/artifact/mediaType":    func(m *functionv1.Manifest) { m.Artifact.MediaType = "text/plain" },
		"/limits/timeoutMs":      func(m *functionv1.Manifest) { m.Limits = &functionv1.Limits{TimeoutMs: 30*60_000 + 1} },
		"/limits/memoryBytes":    func(m *functionv1.Manifest) { m.Limits = &functionv1.Limits{MemoryBytes: 128 << 20} },
		"/egress/allowCidrs/0":   func(m *functionv1.Manifest) { m.Egress = &functionv1.Egress{AllowCidrs: []string{"x"}} },
		"/egress/allowDomains/0": func(m *functionv1.Manifest) { m.Egress = &functionv1.Egress{AllowDomains: []string{" "}} },
		"/egressAllow":           func(m *functionv1.Manifest) { m.EgressAllow = []string{"-"} },
	} {
		m := manifestOf("f", "1", "x")
		change(m)
		res, err := b.c.Validate(t.Context(), connect.NewRequest(&functionv1.ValidateRequest{Manifest: m}))
		if err != nil {
			t.Fatal(err)
		}
		if errs := res.Msg.Diagnostics.Errors; len(errs) == 0 || errs[0].Path != want {
			t.Errorf("errors %v, want the first at %s", errs, want)
		}
		_, err = b.tryDeploy(m)
		wantErr(t, err, connect.CodeInvalidArgument, want)
	}
	_, err := b.tryDeploy(nil)
	wantErr(t, err, connect.CodeInvalidArgument)
}

func (b *bench) stored() []string {
	var out []string
	for _, e := range b.r.arts.list() {
		out = append(out, e.Name())
	}
	return out
}

func TestUploads(t *testing.T) {
	b := newBench(t, `{"maxArtifactBytes":1024}`)
	good := component("hello world")
	wrong := component("hello world")
	wrong.Digest = component("other").Digest
	big := component(strings.Repeat("x", 1025))
	for name, c := range map[string]struct {
		art    *functionv1.Artifact
		chunks []string
		says   string
	}{
		"wrong digest":   {wrong, []string{"hello ", "world"}, "hash to"},
		"cut off":        {good, []string{"hello "}, "after 6 of 11 bytes"},
		"nothing":        {good, nil, "after 0 of 11 bytes"},
		"more than said": {good, []string{"hello ", "world", "!"}, "larger than the 11 bytes"},
		"too big":        {big, []string{strings.Repeat("x", 1025)}, "maxArtifactBytes"},
		"empty":          {component(""), nil, "is empty"},
		"no name":        {&functionv1.Artifact{Size: 1, MediaType: artifactType}, nil, "not a digest"},
	} {
		wantErr(t, b.upload(c.art, c.chunks...), connect.CodeInvalidArgument, c.says)
		if got := b.stored(); len(got) > 0 {
			t.Fatalf("%s: %v was kept", name, got)
		}
	}
	// The connection breaks in the middle.
	ctx, cancel := context.WithCancel(t.Context())
	up := b.c.PutArtifact(ctx)
	_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Artifact{Artifact: good}})
	_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: []byte("hello ")}})
	cancel()
	_, _ = up.CloseAndReceive()
	b.eventually("the partial file is gone", func() bool { return len(b.stored()) == 0 })

	up = b.c.PutArtifact(t.Context())
	_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: []byte("x")}})
	_, err := up.CloseAndReceive()
	wantErr(t, err, connect.CodeInvalidArgument, "first message")

	for range 2 {
		if err := b.upload(good, "hello ", "world"); err != nil {
			t.Fatal(err)
		}
	}
	if got := b.stored(); len(got) != 1 || "sha256:"+got[0] != good.Digest || !b.r.arts.intact(good.Digest) {
		t.Errorf("stored %v", got)
	}
	if st, err := os.Stat(b.r.arts.path(good.Digest)); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", st.Mode(), err)
	}
}

func TestUploadsAtOnce(t *testing.T) {
	b := newBench(t, "")
	code := strings.Repeat("component ", 50_000)
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			if err := b.upload(component(code), code[:200_000], code[200_000:]); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if got := b.stored(); len(got) != 1 || !b.r.arts.intact(component(code).Digest) {
		t.Errorf("stored %v", got)
	}
}

func TestArtifactLinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "artifacts", "sha256")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	a, err := openArtifacts(dir)
	if err == nil {
		defer func() { _ = a.root.Close() }()
		err = a.put(component("x"), func() ([]byte, error) { return []byte("x"), nil })
	}
	if es, _ := os.ReadDir(outside); err == nil || len(es) > 0 {
		t.Errorf("a component was written through a link: %v, %v", es, err)
	}
}

func TestSweep(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "used")
	if err := b.upload(component("unused"), "unused"); err != nil {
		t.Fatal(err)
	}
	b.r.sweep()
	if n := len(b.stored()); n != 2 {
		t.Fatalf("%d components, want 2: an upload stays for the deploy after it", n)
	}
	old := time.Now().Add(-artifactGrace - time.Minute)
	for _, c := range []string{"used", "unused"} {
		if err := os.Chtimes(b.r.arts.path(component(c).Digest), old, old); err != nil {
			t.Fatal(err)
		}
	}
	b.r.sweep()
	if got := b.stored(); len(got) != 1 || "sha256:"+got[0] != component("used").Digest {
		t.Errorf("stored %v, want only the used one", got)
	}
}

func TestDeployAgain(t *testing.T) {
	b := newBench(t, "")
	first := b.deploy("f", "1", "x")
	if again := b.deploy("f", "1", "x"); again.DeployedAtMs != first.DeployedAtMs || strings.Count(b.journal(), "deploy f 1") != 1 {
		t.Errorf("the same deploy was done again:\n%s", b.journal())
	}
	m := manifestOf("f", "1", "x")
	m.Egress = &functionv1.Egress{Allowlist: true}
	m.Env["A"] = "2"
	m.Limits = &functionv1.Limits{TimeoutMs: 700}
	if _, err := b.tryDeploy(m); err != nil {
		t.Fatal(err)
	}
	if s := b.echo("f").Spec; !s.Egress.Allowlist || s.Env["A"] != "2" || s.TimeoutMs != 700 {
		t.Errorf("another policy with the same version was not applied: %+v", s)
	}
}

func TestDeployRefused(t *testing.T) {
	b := newBench(t, "")
	code := "refuse it exports nothing"
	if err := b.upload(component(code), code); err != nil {
		t.Fatal(err)
	}
	_, err := b.tryDeploy(manifestOf("new", "1", code))
	wantErr(t, err, connect.CodeFailedPrecondition, "it exports nothing")
	if b.state1("new") != nil {
		t.Error("a function that never loaded is listed")
	}
	b.deploy("f", "1", "x")
	_, err = b.tryDeploy(manifestOf("f", "2", code))
	wantErr(t, err, connect.CodeFailedPrecondition, "it exports nothing")
	if v := b.echo("f").Spec.Version; v != "1" || b.state1("f").Version != "1" {
		t.Errorf("version %s serves, want 1", v)
	}
}

func TestDamagedArtifact(t *testing.T) {
	b := newBench(t, "")
	if err := b.upload(component("abc"), "abc"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.r.arts.path(component("abc").Digest), []byte("xyz"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := b.tryDeploy(manifestOf("f", "1", "abc")); err != nil || !res.MissingArtifact {
		t.Fatalf("deploy: %v, %v; want the component to be asked for again", res, err)
	}
	b.deploy("f", "1", "abc")
}

func TestDeployTooSlow(t *testing.T) {
	b := newBench(t, `{"compileTimeoutMs":200}`)
	b.deploy("f", "1", "x")
	slow := "slow 600;"
	if err := b.upload(component(slow), slow); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"f", "g"} {
		_, err := b.tryDeploy(manifestOf(id, "2", slow))
		wantErr(t, err, connect.CodeDeadlineExceeded, "compileTimeoutMs")
	}
	// Its version was reported as failed, so it must not serve later either.
	b.eventually("the late ones are put back", func() bool {
		j := b.journal()
		return strings.Count(j, "deploy f 1") == 2 && strings.Contains(j, "remove g")
	})
	if v := b.echo("f").Spec.Version; v != "1" || b.state1("g") != nil {
		t.Errorf("version %s serves, want 1", v)
	}
}

func TestQuarantine(t *testing.T) {
	b := newBench(t, "")
	b.deploy("ok", "1", "x")
	b.deploy("f", "1", "x")
	pid := b.echo("ok").Pid
	if err := b.upload(component("crash"), "crash"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"new", "f"} { // without and with a version before it
		for range 2 {
			_, err := b.tryDeploy(manifestOf(id, "2", "crash"))
			wantErr(t, err, connect.CodeFailedPrecondition, "not loaded again")
		}
	}
	if n := strings.Count(b.journal(), " 2\n"); n != 2 {
		t.Errorf("the bad version was loaded %d times, want once per function:\n%s", n, b.journal())
	}
	if e := b.echo("ok"); e.Pid == pid {
		t.Error("the process did not stop")
	}
	if v := b.echo("f").Spec.Version; v != "1" {
		t.Errorf("version %s of f serves, want the one before", v)
	}
	if d := b.state1("new"); d == nil || d.State != "failed" || !strings.Contains(d.Message, "Deploy the function again") {
		t.Errorf("state %v, want failed and what to do", d)
	}
	_, err := b.invoke("new", "/")
	wantErr(t, err, connect.CodeUnavailable, "not loaded again") // not NotFound: the core would deploy it again
	b.r.close()
	b.open("")
	if d := b.state1("new"); d == nil || d.State != "failed" || b.echo("ok").Spec.Version != "1" {
		t.Errorf("after a restart: %v", d)
	}
	b.deploy("new", "3", "x")
	b.echo("new")
}

// A process that was told to end says nothing about what it was loading.
func TestStoppedWhileLoading(t *testing.T) {
	b := newBench(t, "")
	b.deploy("ok", "1", "x")
	pid := b.echo("ok").Pid
	b.deploy("f", "1", "stopped") // systemd stops the runner with the server
	if b.echo("f").Pid == pid {
		t.Fatal("the process did not stop")
	}

	// New settings replace the process, and the old one leaves while it compiles.
	code := "slow 1500;"
	if err := b.upload(component(code), code); err != nil {
		t.Fatal(err)
	}
	pid = b.echo("ok").Pid
	done := make(chan error, 1)
	go func() {
		_, err := b.tryDeploy(manifestOf("g", "1", code))
		done <- err
	}()
	b.eventually("the old process compiles g", func() bool { return strings.Contains(b.journal(), "deploy g 1") })
	if err := b.r.configure(t.Context(), b.config(`{"poolSlots":100}`)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("deploy of g: %v", err)
	}
	if b.echo("g").Pid == pid {
		t.Error("the process was not replaced")
	}
}

func TestVersionIsAskedAgain(t *testing.T) {
	b := newBench(t, "")
	available := func() bool {
		res, err := b.c.GetCapabilities(t.Context(), connect.NewRequest(&functionv1.GetCapabilitiesRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Capabilities.Available
	}
	b.mode(fakeMode{Killed: true})
	if available() {
		t.Error("a runner that does not run is available")
	}
	b.mode(fakeMode{})
	if !available() {
		t.Error("the same binary runs now, and the runner is still not available")
	}
}

func TestDeploysAtOnce(t *testing.T) {
	b := newBench(t, "")
	b.deploy("ok", "1", "x")
	var all sync.WaitGroup
	for id, code := range map[string]string{"good": "slow 200;", "bad": "crash"} {
		if err := b.upload(component(code), code); err != nil {
			t.Fatal(err)
		}
		all.Go(func() {
			if _, err := b.tryDeploy(manifestOf(id, "1", code)); (err != nil) != (id == "bad") {
				t.Errorf("deploy of %s: %v", id, err)
			}
		})
	}
	all.Wait()
	b.eventually("the good ones run", func() bool { return b.state1("good").State == "running" && b.state1("ok").State == "running" })
	if s := b.state1("bad").State; s != "failed" {
		t.Errorf("the bad one is %s, want failed", s)
	}
}

func TestFindsTheBadOne(t *testing.T) {
	b := newBench(t, `{"compileJobs":4}`)
	ids := []string{"a", "b", "c", "d", "e"}
	for _, id := range ids {
		b.deploy(id, "1", "x")
	}
	b.mode(fakeMode{Crash: "c"})
	_, _ = b.invoke("a", "/crash")
	b.eventually("c is found", func() bool { return b.state1("c").State == "failed" })
	b.eventually("the others run", func() bool {
		return !slices.ContainsFunc(ids, func(id string) bool { return id != "c" && b.state1(id).State != "running" })
	})
	b.echo("a")
}

func TestCrash(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	pid := b.echo("f").Pid
	done := make(chan *functionv1.InvokeResponse, 1)
	go func() {
		res, _ := b.invoke("f", "/wait?n=5000")
		done <- res
	}()
	time.Sleep(100 * time.Millisecond)
	res, err := b.invoke("f", "/crash")
	if err != nil || res.Status != 502 || !strings.Contains(res.Error, "a hole in the runner") {
		t.Errorf("the call that broke the process: %v, %v", res, err)
	}
	if res := <-done; res.GetStatus() != 502 || !strings.Contains(res.GetError(), "stopped while the function ran") {
		t.Errorf("a call that was running: %v", res)
	}
	if e := b.echo("f"); e.Pid == pid { // waits for the new process
		t.Error("the process did not stop")
	}
}

// TestLateCallNeverBegins: a call may say within which time it has to begin. A function that is ready later does not get it.
func TestLateCallNeverBegins(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	call := func(wait uint32) (*functionv1.InvokeResponse, error) {
		res, err := b.c.Invoke(b.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "f", WaitMs: wait, Request: &functionv1.HttpRequest{Method: "POST", Path: "/"}}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	_, _ = b.invoke("f", "/crash") // the next call waits for another process
	_, err := call(1)
	wantErr(t, err, connect.CodeUnavailable, "was not ready within 1ms")
	if res, err := call(15_000); err != nil || res.Status != 200 {
		t.Errorf("one that can wait: %v, %v", res, err)
	}
}

func TestHangs(t *testing.T) {
	b := newBench(t, "")
	b.mode(fakeMode{Deaf: true})
	b.open(`{"startTimeoutMs": 1000}`)
	b.deploy("f", "1", "x")
	pid := b.echo("f").Pid
	b.mode(fakeMode{})
	b.eventually("another process", func() bool {
		res, err := b.invoke("f", "/") // one that runs while the process is ended fails
		return err == nil && res.Status == 200 && b.read(res).Pid != pid
	})
}

func TestSwap(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	b.deploy("g", "1", "x")
	old := b.echo("f").Pid
	ep := b.r.current().endpoint.Address
	running := make(chan echoed, 1)
	go func() {
		res, err := b.invoke("f", "/wait?n=1000")
		if err != nil {
			t.Error(err)
		}
		running <- b.read(res)
	}()
	time.Sleep(100 * time.Millisecond)
	if err := b.r.configure(t.Context(), b.config(`{"poolSlots":10}`)); err != nil {
		t.Fatal(err)
	}
	b.eventually("the new process serves", func() bool { return b.echo("g").Pid != old })
	select {
	case <-running:
		t.Error("the new process did not serve while the old one still ran a call")
	default:
	}
	if e := <-running; e.Pid != old {
		t.Errorf("the running call ended on process %d, want %d", e.Pid, old)
	}
	if b.r.current().endpoint.Address == ep {
		t.Error("both processes have one address")
	}
	b.eventually("the old process was told to drain", func() bool { return strings.Contains(b.journal(), fmt.Sprintf("drain %d", old)) })
	b.eventually("the old process is gone", func() bool {
		b.r.mu.Lock()
		defer b.r.mu.Unlock()
		return len(b.r.procs) == 1
	})
}

func TestSwapFails(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	pid := b.echo("f").Pid
	b.mode(fakeMode{Fatal: "no address space"})
	err := b.r.configure(t.Context(), b.config(`{"poolSlots":30000}`))
	if err == nil || !strings.Contains(err.Error(), "no address space") || !strings.Contains(err.Error(), "old ones") {
		t.Errorf("error %v, want why it did not start", err)
	}
	if b.echo("f").Pid != pid || b.r.settings().PoolSlots != 1000 {
		t.Error("the old process and settings are not in use")
	}
	b.mode(fakeMode{Hang: true})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := b.r.configure(ctx, b.config(`{"poolSlots":30000}`)); err == nil {
		t.Error("settings were accepted after their request had ended")
	}
	b.echo("f")
}

func TestLiveSettings(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	pid := b.echo("f").Pid
	if err := b.r.configure(t.Context(), b.config(`{"defaultTimeoutMs":1234,"egressDefault":["a.com"]}`)); err != nil {
		t.Fatal(err)
	}
	b.eventually("the function gets the new default", func() bool { return b.echo("f").Spec.TimeoutMs == 1234 })
	if e := b.echo("f"); e.Pid != pid || !slices.Equal(e.Spec.Egress.Net, []string{"a.com"}) {
		t.Errorf("%+v, want the same process with the new list", e)
	}
}

func TestHostChanges(t *testing.T) {
	was := dnsFiles
	resolv := filepath.Join(t.TempDir(), "resolv.conf")
	dnsFiles = []string{resolv, resolv + ".missing"}
	b := newBench(t, "")
	t.Cleanup(func() { b.r.close(); dnsFiles = was })
	b.deploy("f", "1", "x")
	last := b.echo("f").Pid
	replaced := func(what string) {
		t.Helper()
		b.eventually(what, func() bool { return b.echo("f").Pid != last })
		last = b.echo("f").Pid
	}
	replace := func() {
		if err := os.WriteFile(resolv+".new", []byte("nameserver 1.1.1.1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(resolv+".new", resolv); err != nil {
			t.Fatal(err)
		}
	}
	replace()
	replaced("a DNS file that was not there")
	replace()
	replaced("a DNS file was replaced")
	b.mode(fakeMode{Version: "2"})
	fakeBinary(t, b.bin)
	replaced("a new binary")
	if v := b.state1("f").Runtime; v != "f-wasm fake2" {
		t.Errorf("runtime %s, want the new one", v)
	}
	if err := os.Rename(filepath.Join(b.bin, exeName("f-wasm")), filepath.Join(b.bin, "away")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if b.echo("f").Pid != last {
		t.Error("the process was replaced because its binary was removed")
	}
}

func ipNet(s string) net.Addr {
	ip, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	n.IP = ip
	return n
}

func TestAddresses(t *testing.T) {
	var addrs atomic.Value
	addrs.Store([]net.Addr{ipNet("203.0.113.9/24")})
	was := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) { return addrs.Load().([]net.Addr), nil }
	b := newBench(t, `{"hostCheckMs":50}`)
	t.Cleanup(func() { b.r.close(); interfaceAddrs = was })
	b.deploy("f", "1", "x")
	if strings.Contains(b.journal(), "node ") {
		t.Errorf("rules were sent again without a change:\n%s", b.journal())
	}
	addrs.Store([]net.Addr{ipNet("192.0.2.4/28")})
	b.eventually("the new address", func() bool { return strings.Contains(b.journal(), `"host":["192.0.2.0/28","192.0.2.4/32"]`) })
	if n := strings.Count(b.journal(), "node "); n != 1 {
		t.Errorf("the rules were sent %d times, want once", n)
	}
}

func TestNodeRules(t *testing.T) {
	was := interfaceAddrs
	defer func() { interfaceAddrs = was }()
	interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{ipNet("127.0.0.1/8"), ipNet("::1/128"), ipNet("fe80::1/64"), ipNet("198.51.100.7/24"), ipNet("198.51.100.7/24"),
			ipNet("2001:db8:1::5/64"), ipNet("100.64.0.3/32"), ipNet("10.9.0.2/0"), &net.UnixAddr{}}, nil
	}
	cfg, _ := parse(json.RawMessage(`{"allowCidrs":["10.1.2.3/16"],"denyCidrs":["8.8.8.8"],"hostPorts":[443]}`))
	n, err := nodeRules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"10.9.0.2/32", "100.64.0.3/32", "198.51.100.0/24", "198.51.100.7/32", "2001:db8:1::/64", "2001:db8:1::5/128"}; !slices.Equal(n.Host, want) {
		t.Errorf("host %v, want %v", n.Host, want)
	}
	if !slices.Contains(n.Deny, "8.8.8.8/32") || !slices.Contains(n.Deny, "169.254.0.0/16") || !slices.Equal(n.Allow, []string{"10.1.0.0/16"}) || !slices.Equal(n.HostPorts, []uint16{443}) {
		t.Errorf("rules %+v", n)
	}
	interfaceAddrs = func() ([]net.Addr, error) { return nil, os.ErrPermission }
	if _, err := nodeRules(cfg); err == nil {
		t.Error("without the server's addresses functions could reach it")
	}
}

func TestMemory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(p, []byte("MemTotal:       8000000 kB\nMemFree: 1 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := halfMemory(p); got != 4000000*1024 {
		t.Errorf("half is %d", got)
	}
	if got := halfMemory(p + ".missing"); got != fallbackMemory {
		t.Errorf("without meminfo: %d", got)
	}
}

func TestRestore(t *testing.T) {
	b := newBench(t, "")
	at := b.deploy("f", "1", "x").DeployedAtMs
	key := b.r.current().endpoint.Key
	b.r.close()
	files, _ := filepath.Glob(filepath.Join(b.state, "functions", "*"))
	if len(files) != 1 {
		t.Fatalf("saved %v", files)
	}
	if st, err := os.Stat(files[0]); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v, %v; want 0600", files[0], st.Mode(), err)
	}
	if err := os.WriteFile(filepath.Join(b.state, "functions", "broken.json"), []byte(`{"mani`), 0o600); err != nil {
		t.Fatal(err)
	}
	b.open("")
	if e := b.echo("f"); e.Spec.Env["KILD_TRIGGER_TOKEN"] != "tok" {
		t.Errorf("restored %+v", e.Spec)
	}
	if d := b.state1("f"); d.State != "running" || d.DeployedAtMs != at {
		t.Errorf("state %v", d)
	}
	if bytes.Equal(b.r.current().endpoint.Key, key) {
		t.Error("the new process takes calls signed for the old one")
	}

	// What could not be saved does not come back as what it was before.
	if err := os.Mkdir(files[0]+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	b.deploy("f", "2", "x")
	b.r.close()
	b.open("")
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	if f := b.r.fns["f"]; f != nil {
		t.Errorf("version %s came back", f.m.Version)
	}
}

func TestKilledComponent(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	old := b.r
	b.open("") // the one before was not closed
	b.echo("f")
	select {
	case <-old.finished:
	default:
		t.Error("two runners use one state directory")
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if len(old.procs) != 0 {
		t.Error("the killed component's process still runs")
	}
}

func TestCloseEndsTheProcess(t *testing.T) {
	b := newBench(t, `{"drainMs":300}`)
	b.deploy("f", "1", "x")
	p := b.r.current()
	go func() { _, _ = b.invoke("f", "/wait?n=20000") }()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	b.r.close()
	select {
	case <-p.done:
	default:
		t.Error("the process still runs")
	}
	if took := time.Since(start); took > closeWait+time.Second {
		t.Errorf("closing took %s", took)
	}
	b.r.close() // again is fine
}

func TestAnswers(t *testing.T) {
	b := newBench(t, `{"maxResponseBytes":1000}`)
	if err := b.upload(component("x"), "x"); err != nil {
		t.Fatal(err)
	}
	m := manifestOf("f", "1", "x")
	m.Limits = &functionv1.Limits{TimeoutMs: 300, Concurrency: 1}
	if _, err := b.tryDeploy(m); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]struct {
		status uint32
		says   string
	}{
		"/":           {200, ""},
		"/big?n=1000": {200, ""},
		"/big?n=1001": {502, "maxResponseBytes"},
		"/half":       {502, "crashed"},
		"/wait?n=900": {504, "limits.timeoutMs"},
	} {
		res, err := b.invoke("f", path)
		if err != nil || res.Status != want.status || !strings.Contains(res.Error, want.says) || want.says != "" && len(res.Body) > 0 {
			t.Errorf("%s: %v, %v; want %d %q", path, res, err, want.status, want.says)
		}
	}
	busy := make(chan struct{})
	go func() { defer close(busy); _, _ = b.invoke("f", "/wait?n=250") }()
	time.Sleep(80 * time.Millisecond)
	if res, err := b.invoke("f", "/"); err != nil || res.Status != 429 || !strings.Contains(res.Error, "limits.concurrency") {
		t.Errorf("a call too many: %v, %v", res, err)
	}
	<-busy
	// The caller gives up: so does the function.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := b.c.Invoke(ctx, connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "f", InvocationId: "left", Request: &functionv1.HttpRequest{Path: "/wait", Query: "n=299"}}))
	wantErr(t, err, connect.CodeDeadlineExceeded)
	b.eventually("the call was stopped", func() bool { return strings.Contains(b.journal(), "stopped left") })
	_, err = b.invoke("f", "/lost")
	wantErr(t, err, connect.CodeUnavailable, "loading it again")
	b.echo("f")
	_, err = b.c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "f", Request: &functionv1.HttpRequest{Path: "/%zz"}}))
	wantErr(t, err, connect.CodeInvalidArgument, "path")
}

func TestLogs(t *testing.T) {
	b := newBench(t, `{"logLines":20}`)
	b.deploy("f", "1", "x")
	b.deploy("quiet", "1", "x")
	logs := func(req *functionv1.LogsRequest) *functionv1.LogsResponse {
		t.Helper()
		res, err := b.c.Logs(t.Context(), connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	call := func(inv, path, query string) *functionv1.InvokeResponse {
		t.Helper()
		res, err := b.c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "f", InvocationId: inv, Request: &functionv1.HttpRequest{Path: path, Query: query}}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	var all sync.WaitGroup
	for _, inv := range []string{"i1", "i2", "i3"} {
		all.Go(func() {
			res := call(inv, "/log", "n=5")
			if len(res.Logs) != 5 || !strings.HasSuffix(res.Logs[4].Text, "5 of "+inv) {
				t.Errorf("%s: logs %v", inv, res.Logs)
			}
		})
	}
	all.Wait()
	if res := call("i4", "/late", ""); len(res.Logs) != 2 {
		t.Errorf("lines that came after the answer: %v", res.Logs)
	}
	start := time.Now()
	if got := logs(&functionv1.LogsRequest{FunctionId: "f", InvocationId: "i2", Limit: 5}); len(got.Lines) != 5 || got.NextSeq != 0 || time.Since(start) > 200*time.Millisecond {
		t.Errorf("i2's lines: %v after %s", got, time.Since(start))
	}
	if got := logs(&functionv1.LogsRequest{FunctionId: "f", InvocationId: "nobody"}); len(got.Lines) != 0 {
		t.Errorf("an unknown call has lines: %v", got)
	}
	page := logs(&functionv1.LogsRequest{FunctionId: "f", Limit: 10})
	if len(page.Lines) != 10 || page.NextSeq != 10 {
		t.Errorf("first page: %d lines, next %d", len(page.Lines), page.NextSeq)
	}
	if rest := logs(&functionv1.LogsRequest{FunctionId: "f", AfterSeq: page.NextSeq}); len(rest.Lines) != 7 || rest.NextSeq != 17 {
		t.Errorf("second page: %d lines, next %d", len(rest.Lines), rest.NextSeq)
	}
	if end := logs(&functionv1.LogsRequest{FunctionId: "f", AfterSeq: 17}); len(end.Lines) != 0 || end.NextSeq != 17 {
		t.Errorf("after the end: %v", end)
	}
	call("i5", "/log", "n=30")
	if all := logs(&functionv1.LogsRequest{FunctionId: "f"}); len(all.Lines) != 20 || all.Lines[19].Seq != 47 {
		t.Errorf("%d lines kept, want 20", len(all.Lines))
	}
	b.mode(fakeMode{Dropped: 12})
	_, _ = b.invoke("f", "/crash")
	call("i6", "/log", "n=1")
	b.eventually("the note about lost lines", func() bool {
		return slices.ContainsFunc(logs(&functionv1.LogsRequest{FunctionId: "f"}).Lines, func(l *functionv1.LogLine) bool {
			return l.Level == "warn" && strings.HasPrefix(l.Text, "12 log lines")
		})
	})
	if got := logs(&functionv1.LogsRequest{FunctionId: "quiet"}); len(got.Lines) != 0 {
		t.Errorf("another function got the note: %v", got.Lines)
	}
	_, err := b.c.Logs(t.Context(), connect.NewRequest(&functionv1.LogsRequest{FunctionId: "none"}))
	wantErr(t, err, connect.CodeNotFound)
}

func TestRemove(t *testing.T) {
	b := newBench(t, "")
	remove := func(id string) error {
		_, err := b.c.Remove(t.Context(), connect.NewRequest(&functionv1.RemoveRequest{FunctionId: id}))
		return err
	}
	b.deploy("f", "1", "x")
	for range 2 {
		if err := remove("f"); err != nil {
			t.Error(err)
		}
	}
	_, err := b.invoke("f", "/")
	wantErr(t, err, connect.CodeNotFound)
	if b.state1("f") != nil || !strings.Contains(b.journal(), "remove f") {
		t.Error("the function is still there")
	}
	wantErr(t, remove(""), connect.CodeInvalidArgument, "/functionId")
	b.deploy("g", "1", "x")
	b.mode(fakeMode{Fatal: "no"})
	_, _ = b.invoke("g", "/crash")
	if err := remove("g"); err != nil {
		t.Errorf("remove without a process: %v", err)
	}
	b.r.close()
	b.mode(fakeMode{})
	b.open("")
	if b.state1("f") != nil || b.state1("g") != nil {
		t.Error("a removed function came back")
	}
}

func TestTogether(t *testing.T) {
	b := newBench(t, "")
	b.deploy("stays", "1", "x")
	stop := time.Now().Add(3 * time.Second)
	var all sync.WaitGroup
	for i := range 4 {
		all.Go(func() {
			id := fmt.Sprintf("f%d", i%2) // two at a time on one function
			for n := 0; time.Now().Before(stop); n++ {
				code := fmt.Sprintf("x%d", n%3)
				if err := b.upload(component(code), code); err != nil {
					t.Error(err)
				}
				if _, err := b.tryDeploy(manifestOf(id, fmt.Sprintf("%d-%d", i, n), code)); err != nil {
					t.Error(err)
				}
				// The other one may remove it, or remove and deploy it, while the call is on its way.
				if _, err := b.invoke(id, "/log?n=3"); err != nil && connect.CodeOf(err) != connect.CodeNotFound && connect.CodeOf(err) != connect.CodeUnavailable {
					t.Error(err)
				}
				if _, err := b.c.Remove(t.Context(), connect.NewRequest(&functionv1.RemoveRequest{FunctionId: id})); err != nil {
					t.Error(err)
				}
			}
		})
	}
	for range 4 {
		all.Go(func() { // no call of a function that stays is ever lost
			for time.Now().Before(stop) {
				if res, err := b.invoke("stays", "/"); err != nil || res.Status != 200 {
					t.Errorf("a call was lost: %v, %v", res, err)
				}
				b.state1("stays")
				b.caps()
			}
		})
	}
	all.Go(func() {
		for n := 0; time.Now().Before(stop); n++ {
			if err := b.r.configure(t.Context(), b.config(fmt.Sprintf(`{"poolSlots":%d}`, 100+n))); err != nil {
				t.Error(err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
	all.Wait()
	if strings.Count(b.journal(), "start ") < 3 {
		t.Errorf("the process was not replaced:\n%s", b.journal())
	}
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	if len(b.r.locks) != 0 {
		t.Errorf("locks left: %v", b.r.locks)
	}
}

func TestSocketPath(t *testing.T) {
	l, cleanup, err := socketIn(filepath.Join(t.TempDir(), strings.Repeat("d", 120)), "x.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if runtime.GOOS != "linux" {
		if l.Network != "tcp" || l.Address != "127.0.0.1:0" {
			t.Errorf("listen %v", l)
		}
		return
	}
	st, err := os.Stat(filepath.Dir(l.Address))
	if len(l.Address) > maxSocketPath || err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("socket %v in %v, %v", l, st, err)
	}
}
