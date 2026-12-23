package sdkcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	"github.com/lu2000luk/kild/core/component"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

// Behaviours 1 to 3, and 5: when it refuses to start, and the one line it prints when it does.
func TestSdkStart(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		for name, c := range map[string]struct {
			o    opts
			want string
		}{
			"by hand":        {opts{unset: sdk.EnvMagic}, "kild conformance"},
			"other protocol": {opts{env: []string{sdk.EnvProtocol + "=2,3"}}, "2,3"},
			"no token":       {opts{unset: sdk.EnvToken}, sdk.EnvToken},
		} {
			t.Run(name, func(t *testing.T) {
				r := spawn(t, s, c.o)
				if code := r.exit(15 * time.Second); code != 1 {
					t.Errorf("exit code %d, want 1", code)
				}
				if name == "by hand" && !strings.Contains(r.stderr.String(), "conformance "+strings.Join(s.args, " ")) {
					t.Errorf("the command in %q does not start this component (%s)", r.stderr, s.args)
				}
				if r.stdout.String() != "" || !strings.Contains(r.stderr.String(), c.want) {
					t.Errorf("stdout %q (want nothing), stderr %q (want %q)", r.stdout, r.stderr, c.want)
				}
			})
		}
		t.Run("start line", func(t *testing.T) {
			r := start(t, s, opts{env: []string{sdk.EnvProtocol + "=1, 2"}})
			if _, err := r.ensure(ctx(t), "x"); err != nil {
				t.Fatal(err)
			}
			if got := r.stdout.String(); got != r.hs.String()+"\n" {
				t.Errorf("stdout is %q, want only the start line", got)
			}
			if s.unix && r.hs.Address != r.socket {
				t.Errorf("it listens on %s, not on the socket it was given (%s)", r.hs, r.socket)
			}
		})
	})
}

// Behaviour 7: no call without the right token, whatever is asked for.
func TestSdkToken(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{unix: "tcp"})
		if r.hs.Network != "tcp" || !strings.HasPrefix(r.hs.Address, "127.0.0.1:") {
			t.Fatalf("transport tcp gave %s", r.hs)
		}
		for _, auth := range []string{"", "Bearer ", "Bearer wrong", "Bearer " + token + "x", "Bearer " + token[:len(token)-1], token, "Basic " + token, "Bearer tökén"} {
			c := client(r.hs, auth)
			for _, path := range []string{"/kild.component.v1.ComponentService/GetInfo", "/grpc.health.v1.Health/Check", "/kild.egress.v1.EgressService/Ensure", "/nothing", "/"} {
				res, err := c.Post(base+path, "application/proto", nil)
				if err != nil {
					t.Fatalf("%q %s: %v", auth, path, err)
				}
				_ = res.Body.Close()
				if res.StatusCode != http.StatusUnauthorized {
					t.Errorf("Authorization %q on %s: HTTP %d, want 401", auth, path, res.StatusCode)
				}
			}
			c.CloseIdleConnections()
		}
		if _, err := r.ensure(ctx(t), "x"); err != nil {
			t.Errorf("with the token: %v", err)
		}
	})
}

// Behaviour 8: a crash in a handler is that call's error only.
func TestSdkHandlerPanic(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{})
		other := make(chan error, 1)
		go func() {
			_, err := r.ensure(ctx(t), "wait:700")
			other <- err
		}()
		time.Sleep(100 * time.Millisecond)
		if _, err := r.ensure(ctx(t), "panic"); err == nil {
			t.Error("a crashing handler answered without an error")
		}
		st, err := r.cache().BlobGet(ctx(t), connect.NewRequest(&buildcachev1.BlobGetRequest{Key: &buildcachev1.BlobKey{Key: "panic"}}))
		if err == nil {
			for st.Receive() {
			}
			err = st.Err()
		}
		if err == nil {
			t.Error("a crashing stream ended without an error")
		}
		if err := <-other; err != nil {
			t.Errorf("a call that was running meanwhile: %v", err)
		}
		if got, err := r.ensure(ctx(t), "abcd"); got != "4" || err != nil {
			t.Errorf("the next call: %q, %v", got, err)
		}
		eventually(t, 3*time.Second, "reasons on standard error", func() bool {
			return strings.Contains(r.stderr.String(), "the handler crashed on purpose") && strings.Contains(r.stderr.String(), "the stream crashed on purpose")
		})
	})
}

// Behaviours 9 and 10.
func TestSdkErrors(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{})
		_, err := r.ensure(ctx(t), "missing")
		wantCode(t, err, connect.CodeNotFound, "no such project")
		_, err = r.egress().Release(ctx(t), connect.NewRequest(&egressv1.ReleaseRequest{}))
		wantCode(t, err, connect.CodeUnimplemented, "")
		for _, path := range []string{"/kild.egress.v1.EgressService/Nothing", "/kild.dns.v1.DnsService/GetCapabilities"} {
			_, err = connect.NewClient[egressv1.ReleaseRequest, egressv1.ReleaseResponse](r.http, base+path).CallUnary(ctx(t), connect.NewRequest(&egressv1.ReleaseRequest{}))
			wantCode(t, err, connect.CodeUnimplemented, "")
		}
	})
}

// Behaviour 11: 4 MiB is the default limit of most libraries, so 5 must pass, both ways.
func TestSdkLargeMessage(t *testing.T) {
	t.Parallel()
	const size = 5 << 20
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{})
		if got, err := r.ensure(ctx(t), strings.Repeat("p", size)); err != nil || got != fmt.Sprint(size) {
			t.Errorf("to the component: %q, %v", got, err)
		}
		if got, err := r.ensure(ctx(t), fmt.Sprintf("size:%d", size)); err != nil || len(got) != size {
			t.Errorf("from the component: %d bytes, %v", len(got), err)
		}
		if !s.bidi {
			return
		}
		put := r.cache().BlobPut(ctx(t))
		if err := put.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Chunk{Chunk: make([]byte, size)}}); err != nil {
			t.Fatal(err)
		}
		if res, err := put.CloseAndReceive(); err != nil || res.Msg.Info.Size != size {
			t.Errorf("in a stream: %v, %v", res, err)
		}
	})
}

// Behaviour 6: every shape of call, and messages in their order.
func TestSdkStreams(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{})
		st, err := r.cache().BlobGet(ctx(t), connect.NewRequest(&buildcachev1.BlobGetRequest{Key: &buildcachev1.BlobKey{Key: "200"}}))
		if err != nil {
			t.Fatal(err)
		}
		if !st.Receive() || st.Msg().GetInfo() == nil {
			t.Fatalf("the first message is %v (%v), want info", st.Msg(), st.Err())
		}
		n := 0
		for ; st.Receive(); n++ {
			if got := string(st.Msg().GetChunk()); got != fmt.Sprint(n) {
				t.Fatalf("message %d is %q", n, got)
			}
		}
		if n != 200 || st.Err() != nil {
			t.Fatalf("%d messages, %v", n, st.Err())
		}
		if !s.bidi {
			return
		}
		put := r.cache().BlobPut(ctx(t))
		for range 100 {
			if err := put.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Chunk{Chunk: make([]byte, 1000)}}); err != nil {
				t.Fatal(err)
			}
		}
		if res, err := put.CloseAndReceive(); err != nil || res.Msg.Info.Size != 100_000 {
			t.Fatalf("client streaming: %v, %v", res, err)
		}
		// Both ways at once: each answer must come before the next question is sent.
		sock := r.function().Socket(ctx(t))
		for i := range 50 {
			want := fmt.Sprint("frame ", i)
			if err := sock.Send(&functionv1.SocketRequest{Msg: &functionv1.SocketRequest_Frame{Frame: &functionv1.SocketFrame{Data: []byte(want)}}}); err != nil {
				t.Fatal(err)
			}
			got, err := sock.Receive()
			if err != nil || string(got.GetFrame().GetData()) != want {
				t.Fatalf("frame %d came back as %v, %v", i, got, err)
			}
		}
		if err := sock.CloseRequest(); err != nil {
			t.Fatal(err)
		}
		if _, err := sock.Receive(); !errors.Is(err, io.EOF) {
			t.Fatalf("the stream's end: %v", err)
		}
	})
}

// Behaviour 12.
func blocked(t *testing.T, s target, handlers int) {
	r := start(t, s, opts{})
	r.configure(t, `{"name":"check"}`)
	var wg sync.WaitGroup
	for range handlers {
		wg.Go(func() {
			if _, err := r.ensure(ctx(t), "block:2500"); err != nil {
				t.Errorf("a blocking handler: %v", err)
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	for range 5 {
		start := time.Now()
		if got, err := r.health(t); err != nil || got != grpchealth.StatusServing {
			t.Errorf("health is %v, %v", got, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("health took %s while handlers were blocked", d)
		}
	}
	if got, err := r.ensure(ctx(t), "name"); got != "check" || err != nil {
		t.Errorf("another call: %q, %v", got, err)
	}
	wg.Wait()
}

func TestSdkBlockingHandler(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		if s.blocking || s.name == "python" {
			t.Skip("TypeScript's handlers share one thread (sdk/BEHAVIOUR.md); Python's have the test below")
		}
		blocked(t, s, 2*runtime.NumCPU()) // more than Rust has worker threads
	})
}

// A Python handler in blocking code has a thread of its own; health has another pool, so many of them do not matter either.
func TestPySdkBlockingHandler(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		if s.name != "python" {
			t.Skip("Python only")
		}
		blocked(t, s, 30)
	})
}

func (r *run) configure(t *testing.T, cfg string) {
	t.Helper()
	if _, err := r.component().Configure(ctx(t), connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(cfg)})); err != nil {
		t.Fatalf("configure %s: %v", cfg, err)
	}
}

func (r *run) health(t *testing.T) (grpchealth.Status, error) {
	t.Helper()
	res, err := grpchealth.NewClient(r.http, base).Check(ctx(t), &grpchealth.CheckRequest{})
	if err != nil {
		return 0, err
	}
	return res.Status, nil
}

// Behaviours 13 to 20.
func TestSdkComponentService(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{})
		c := r.component()
		if got, err := r.health(t); err != nil || got != grpchealth.StatusNotServing {
			t.Errorf("health before Configure is %v, %v", got, err)
		}
		in, err := c.GetInfo(ctx(t), connect.NewRequest(&componentv1.GetInfoRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		contracts := map[string][]string{}
		for _, v := range in.Msg.Contracts {
			contracts[v.Name] = v.Versions
		}
		if in.Msg.Id != "e/sdk-check" || in.Msg.Kind != "egress" || in.Msg.Version != "0.1.0" || in.Msg.DisplayName != "SDK check" || in.Msg.ConfigVersion != 2 ||
			in.Msg.ConfigReload != componentv1.ConfigReload_CONFIG_RELOAD_LIVE || fmt.Sprint(contracts) != "map[component:[1.0] egress:[1.0]]" || !json.Valid(in.Msg.InstanceSchema) {
			t.Errorf("GetInfo: %v", in.Msg)
		}

		// Configure: what it refuses leaves everything as it was.
		conf := func(cfg string, version uint32) error {
			_, err := c.Configure(ctx(t), connect.NewRequest(&componentv1.ConfigureRequest{Config: []byte(cfg), ConfigVersion: version}))
			return err
		}
		if err := conf(`{"name":"first"}`, 2); err != nil {
			t.Fatal(err)
		}
		wantCode(t, conf(`{"name":"old"}`, 1), connect.CodeFailedPrecondition, "config version 1, want 2")
		wantCode(t, conf(`{"name":"x"}`, 0), connect.CodeInvalidArgument, "/name minLength: got 1, want 2")
		wantCode(t, conf(`{"name":"taken"}`, 0), connect.CodeInvalidArgument, "/name is taken")
		wantCode(t, conf(`{"name":"reject"}`, 0), connect.CodeFailedPrecondition, "the name reject is reserved")
		wantCode(t, conf(``, 0), connect.CodeInvalidArgument, "missing property 'name'")
		if got, err := r.ensure(ctx(t), "name"); got != "first" || err != nil {
			t.Errorf("the configuration in use is %q (%v), want the first", got, err)
		}
		if got, err := r.health(t); err != nil || got != grpchealth.StatusServing {
			t.Errorf("health is %v, %v", got, err)
		}
		r.configure(t, `{"name":"unlucky","port":13}`)
		if got, err := r.health(t); err != nil || got != grpchealth.StatusNotServing {
			t.Errorf("health with a failing check is %v, %v", got, err)
		}
		eventually(t, 3*time.Second, "warning with the reason", func() bool { return strings.Contains(r.stderr.String(), "port 13 is unlucky") })

		test := func(cfg string) string {
			res, err := c.TestConfig(ctx(t), connect.NewRequest(&componentv1.TestConfigRequest{Config: []byte(cfg)}))
			if err != nil {
				t.Fatal(err)
			}
			out := fmt.Sprintf("%v %s:", res.Msg.Ok, res.Msg.Message)
			for _, st := range res.Msg.Steps {
				out += fmt.Sprintf(" [%s %v]", st.Name, st.Ok)
			}
			return out
		}
		for cfg, want := range map[string]string{
			`{"name":"fine"}`:    "true reached: [Config is valid true] [Reach it true]",
			`{"name":"offline"}`: "false cannot reach it: [Config is valid true] [Reach it false]",
			`{"name":"x"}`:       "false /name minLength: got 1, want 2: [Config is valid false]",
		} {
			if got := test(cfg); got != want {
				t.Errorf("TestConfig %s: %q, want %q", cfg, got, want)
			}
		}

		ro, err := c.ResolveOptions(ctx(t), connect.NewRequest(&componentv1.ResolveOptionsRequest{Query: "eu"}))
		if err != nil || len(ro.Msg.Options) != 1 || ro.Msg.Options[0].Value != "eu" {
			t.Errorf("ResolveOptions: %v, %v", ro, err)
		}
		mig := func(from uint32, cfg string) (*componentv1.MigrateConfigResponse, error) {
			res, err := c.MigrateConfig(ctx(t), connect.NewRequest(&componentv1.MigrateConfigRequest{FromVersion: from, Config: []byte(cfg)}))
			if err != nil {
				return nil, err
			}
			return res.Msg, nil
		}
		if m, err := mig(2, `{ "name" : "same" }`); err != nil || string(m.Config) != `{ "name" : "same" }` || m.ConfigVersion != 2 {
			t.Errorf("migrating the current version must return the same bytes: %v, %v", m, err)
		}
		if m, err := mig(1, `{}`); err != nil || m.ConfigVersion != 2 || !slices.Equal(m.Notes, []string{"renamed"}) || strings.ReplaceAll(string(m.Config), " ", "") != `{"name":"migrated"}` {
			t.Errorf("migrating: %v, %v", m, err)
		}
		_, err = mig(3, `{}`)
		wantCode(t, err, connect.CodeFailedPrecondition, "newer than this component")
		for desired, want := range map[string]string{"": "saw 0 bytes", `{"a":1}`: "saw 7 bytes"} {
			res, err := c.Reconcile(ctx(t), connect.NewRequest(&componentv1.ReconcileRequest{Desired: []byte(desired)}))
			if err != nil || !slices.Equal(res.Msg.Actions, []string{want}) {
				t.Errorf("Reconcile %q: %v, %v", desired, res, err)
			}
		}
	})
}

// Behaviour 14: for a bad configuration, the path, the code and the message are the ones Go gives.
func TestSdkConfigErrors(t *testing.T) {
	t.Parallel()
	configs := []string{
		``, ` `, `{}`, `{"name":"ok"}`,
		`{"name":"ok","foo":1}`,                         // an unknown key
		`{"port":1}`,                                    // a required key is missing
		`{"foo":1}`,                                     // both
		`[]`, `null`, `"x"`, `3`, `true`, `{"name":""}`, // types and lengths
		`{"name":3}`, `{"name":null}`, `{"name":["a"]}`, `{"name":"` + strings.Repeat("é", 20) + `"}`, `{"name":"` + strings.Repeat("é", 21) + `"}`,
		`{"name":"ok","port":0}`, `{"name":"ok","port":65536}`, `{"name":"ok","port":1.5}`, `{"name":"ok","port":2.0}`, `{"name":"ok","port":true}`, `{"name":"ok","port":"1"}`,
		`{"name":"ok","mode":"c"}`, `{"name":"ok","mode":1}`,
		`{"name":"ok","tags":["a","b","c"]}`, `{"name":"ok","tags":["a",1]}`, `{"name":"ok","tags":{}}`,
		`{"name":"ok","sub":{}}`, `{"name":"ok","sub":{"q":1}}`, `{"name":"ok","sub":{"q":"","more":1}}`,
	}
	each(t, func(t *testing.T, s target) {
		r := start(t, s, opts{})
		in, err := r.component().GetInfo(ctx(t), connect.NewRequest(&componentv1.GetInfoRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		sch, err := schema.Compile(in.Msg.InstanceSchema)
		if err != nil {
			t.Fatal(err)
		}
		list := func(errs []*componentv1.FieldError) string {
			var out []string
			for _, e := range errs {
				if e.Code == "json" { // the parser's own words follow
					e.Message, _, _ = strings.Cut(e.Message, ":")
				}
				out = append(out, fmt.Sprintf("%s %s %q", e.Path, e.Code, e.Message))
			}
			slices.Sort(out)
			return strings.Join(out, "\n")
		}
		for _, cfg := range append(configs, `{"name":`, `{"name":"ok"} x`) {
			res, err := r.component().ValidateConfig(ctx(t), connect.NewRequest(&componentv1.ValidateConfigRequest{Config: []byte(cfg)}))
			if err != nil {
				t.Errorf("%s: %v", cfg, err)
				continue
			}
			if got, want := list(res.Msg.Diagnostics.GetErrors()), list(sch.Validate([]byte(cfg))); got != want {
				t.Errorf("%s:\ngot  %s\nwant %s", cfg, got, want)
			}
		}
	})
}

// Behaviour 21.
func TestSdkLogs(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		lines := func(level string) (out []map[string]any) {
			r := start(t, s, opts{env: []string{sdk.EnvLogLevel + "=" + level}})
			r.configure(t, `{"name":"logged"}`)
			_ = r.stdin.Close()
			r.exit(10 * time.Second)
			for line := range strings.Lines(r.stderr.String()) {
				var m map[string]any
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Errorf("not a JSON line: %q", line)
					continue
				}
				if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(m["time"])); err != nil {
					t.Errorf("time: %v", err)
				}
				out = append(out, m)
			}
			return out
		}
		has := func(ls []map[string]any, level, msg string) bool {
			return slices.ContainsFunc(ls, func(m map[string]any) bool {
				return m["level"] == level && m["msg"] == msg && (msg != "configured" || m["name"] == "logged")
			})
		}
		if ls := lines("debug"); !has(ls, "DEBUG", "configuring") || !has(ls, "INFO", "configured") {
			t.Errorf("at debug: %v", ls)
		}
		if ls := lines("info"); has(ls, "DEBUG", "configuring") || !has(ls, "INFO", "configured") {
			t.Errorf("at info: %v", ls)
		}
		if ls := lines("error"); has(ls, "INFO", "configured") {
			t.Errorf("at error: %v", ls)
		}
	})
}

// Behaviours 22 to 24: nothing holds a stop up, and close runs.
func TestSdkShutdownStream(t *testing.T) {
	t.Parallel()
	const grace, slack = 3 * time.Second, 1500 * time.Millisecond
	each(t, func(t *testing.T, s target) {
		stops := map[string]func(*run) error{"end of stdin": func(r *run) error { return r.stdin.Close() }}
		if runtime.GOOS != "windows" { // Windows cannot send a signal to another process
			stops["SIGTERM"] = func(r *run) error { return r.cmd.Process.Signal(syscall.SIGTERM) }
			stops["SIGINT"] = func(r *run) error { return r.cmd.Process.Signal(os.Interrupt) }
		}
		finished := func(t *testing.T, r *run) {
			t.Helper()
			if _, err := os.Stat(filepath.Join(r.dir, "closed")); err != nil {
				t.Error("close did not run")
			}
			if _, err := os.Stat(r.hs.Address); r.hs.Network == "unix" && err == nil {
				t.Error("its socket is still there")
			}
		}
		for name, stop := range stops {
			t.Run("idle, "+name, func(t *testing.T) {
				t.Parallel()
				r := start(t, s, opts{})
				if _, err := r.ensure(ctx(t), "x"); err != nil { // the host keeps its connection open
					t.Fatal(err)
				}
				if err := stop(r); err != nil {
					t.Fatal(err)
				}
				if code := r.exit(grace - 500*time.Millisecond); code != 0 {
					t.Errorf("exit code %d", code)
				}
				finished(t, r)
			})
			t.Run("endless stream, "+name, func(t *testing.T) {
				t.Parallel()
				r := start(t, s, opts{})
				st, err := r.cache().BlobGet(ctx(t), connect.NewRequest(&buildcachev1.BlobGetRequest{Key: &buildcachev1.BlobKey{Key: "endless"}}))
				if err != nil || !st.Receive() || !st.Receive() {
					t.Fatalf("the stream did not start: %v", err)
				}
				if err := stop(r); err != nil {
					t.Fatal(err)
				}
				for st.Receive() {
				}
				if code := r.exit(grace + slack); code != 0 {
					t.Errorf("exit code %d", code)
				}
				finished(t, r)
			})
		}
		t.Run("a running call finishes", func(t *testing.T) {
			t.Parallel()
			r := start(t, s, opts{})
			res := make(chan error, 1)
			go func() {
				_, err := r.ensure(ctx(t), "wait:1200")
				res <- err
			}()
			time.Sleep(200 * time.Millisecond)
			_ = r.stdin.Close()
			if err := <-res; err != nil {
				t.Errorf("the call that was running: %v", err)
			}
			if code := r.exit(grace); code != 0 {
				t.Errorf("exit code %d", code)
			}
			finished(t, r)
		})
		t.Run("a close that hangs", func(t *testing.T) {
			t.Parallel()
			r := start(t, s, opts{env: []string{"SDK_CHECK_CLOSE=hang"}})
			_ = r.stdin.Close()
			if code := r.exit(grace + time.Second + slack); code != 0 {
				t.Errorf("exit code %d", code)
			}
			finished(t, r)
		})
		t.Run("a handler stuck in blocking code", func(t *testing.T) {
			t.Parallel()
			if s.blocking {
				t.Skip("one thread: the host kills it (sdk/BEHAVIOUR.md)")
			}
			r := start(t, s, opts{})
			c, cancel := context.WithCancel(ctx(t))
			defer cancel()
			go func() { _, _ = r.ensure(c, "block:30000") }()
			time.Sleep(200 * time.Millisecond)
			_ = r.stdin.Close()
			if code := r.exit(grace + time.Second + slack); code != 0 {
				t.Errorf("exit code %d", code)
			}
			finished(t, r)
		})
	})
}

// Behaviour 4: a path at the limit works; one over it falls back to TCP, or says what to change.
func TestSdkSocketPath(t *testing.T) {
	t.Parallel()
	limit := map[string]int{"linux": 107, "darwin": 103}[runtime.GOOS]
	each(t, func(t *testing.T, s target) {
		path := func(t *testing.T, n int) string {
			dir := shortDir(t)
			return filepath.Join(dir, strings.Repeat("s", n-len(dir)-1))
		}
		if limit > 0 {
			t.Run("at the limit", func(t *testing.T) {
				p := path(t, limit)
				_ = os.WriteFile(p, nil, 0o600) // and a stale file from a run that crashed
				r := start(t, s, opts{socket: p, unix: "unix"})
				if r.hs.Network != "unix" || r.hs.Address != p {
					t.Fatalf("it listens on %s, want %s", r.hs, p)
				}
				if _, err := r.ensure(ctx(t), "x"); err != nil {
					t.Error(err)
				}
			})
		}
		t.Run("too long, auto", func(t *testing.T) {
			r := start(t, s, opts{socket: path(t, 160)})
			if r.hs.Network != "tcp" {
				t.Fatalf("it listens on %s, want loopback TCP", r.hs)
			}
			if _, err := r.ensure(ctx(t), "x"); err != nil {
				t.Error(err)
			}
			if s.unix && !strings.Contains(r.stderr.String(), "socket") {
				t.Error("its log does not say why it uses TCP")
			}
		})
		t.Run("too long, unix", func(t *testing.T) {
			p := path(t, 160)
			r := spawn(t, s, opts{socket: p, unix: "unix"})
			if code := r.exit(15 * time.Second); code != 1 {
				t.Errorf("exit code %d, want 1", code)
			}
			want := []string{"component.transport"}
			if s.unix {
				want = append(want, filepath.Base(p), "component.socket.dir")
			}
			for _, w := range want {
				if !strings.Contains(r.stderr.String(), w) {
					t.Errorf("the error does not name %s", w)
				}
			}
		})
	})
}

// Behaviour 22: the host is killed without a word. The component must notice, close and go.
func TestSdkParentDeath(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, s target) {
		dir := shortDir(t)
		parent := parentCommand(dir, s.args)
		out, err := parent.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := parent.Start(); err != nil {
			t.Fatal(err)
		}
		line := make([]byte, 512)
		n, err := out.Read(line)
		if err != nil {
			t.Fatal(err)
		}
		hs, err := sdk.ParseHandshake(string(line[:n]))
		if err != nil {
			t.Fatal(err)
		}
		c := client(hs, "Bearer "+token)
		defer c.CloseIdleConnections()
		if _, err := (&run{http: c}).ensure(ctx(t), "x"); err != nil {
			t.Fatal(err)
		}
		_ = parent.Process.Kill()
		_ = parent.Wait()
		eventually(t, 5*time.Second, "end of the component after its parent died", func() bool {
			_, closed := os.Stat(filepath.Join(dir, "closed"))
			_, err := (&run{http: client(hs, "Bearer "+token)}).ensure(ctx(t), "x")
			return closed == nil && err != nil
		})
	})
}

// ---- under the real host ----

func hostFor(t *testing.T, s target) *component.Host {
	h := component.New(component.Options{StateDir: shortDir(t)})
	h.Register(component.Definition{ID: "e/sdk-check", Mode: component.ModeProcess, Binary: s.args[0], Args: s.args[1:]})
	if err := h.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = h.Close(c)
	})
	return h
}

func create(t *testing.T, h *component.Host) string {
	t.Helper()
	snap, err := h.Create(ctx(t), component.CreateRequest{Component: "e/sdk-check", Name: "check", Config: json.RawMessage(`{"name":"check"}`)})
	if err != nil {
		t.Fatal(err)
	}
	return snap.ID
}

// Behaviour 5: whole lines on standard output are log lines; half a line in front of the start line is explained.
func TestSdkStdoutNoise(t *testing.T) {
	t.Run("whole lines", func(t *testing.T) {
		t.Setenv("SDK_CHECK_NOISE", "line")
		each(t, func(t *testing.T, s target) {
			h := hostFor(t, s)
			id := create(t, h)
			eventually(t, 15*time.Second, "serving instance", func() bool { sn, _ := h.Get(id); return sn.State == component.StateServing })
			conn, err := h.Conn(id)
			if err != nil {
				t.Fatal(err)
			}
			r := &run{http: conn.HTTPClient}
			for range 3 {
				if _, err := r.ensure(ctx(t), "print"); err != nil {
					t.Fatal(err)
				}
			}
			for _, want := range []string{"hello from the component", "noise from a handler"} {
				eventually(t, 3*time.Second, fmt.Sprintf("log line %q", want), func() bool {
					ls, _ := h.Logs(id)
					return slices.ContainsFunc(ls, func(l component.LogLine) bool { return l.Msg == want && l.Stream == "stdout" })
				})
			}
		})
	})
	t.Run("half a line", func(t *testing.T) {
		t.Setenv("SDK_CHECK_NOISE", "partial")
		t.Setenv("KILD_COMPONENT_HANDSHAKE_TIMEOUT", "5000")
		each(t, func(t *testing.T, s target) {
			_, err := hostFor(t, s).Describe(ctx(t), "e/sdk-check")
			if err == nil || !strings.Contains(err.Error(), "no handshake") || !strings.Contains(err.Error(), "hellokild|1|") || !strings.Contains(err.Error(), "newline") {
				t.Errorf("got %v", err)
			}
		})
	})
}

// A contract version the host does not have: it refuses the instance and names both sides.
func TestSdkContractSkew(t *testing.T) {
	t.Setenv("SDK_CHECK_CONTRACT", "99.0")
	each(t, func(t *testing.T, s target) {
		h := hostFor(t, s)
		id := create(t, h)
		eventually(t, 15*time.Second, "degraded instance that names 99.0", func() bool {
			sn, err := h.Get(id)
			return err == nil && sn.State == component.StateDegraded && strings.Contains(sn.Reason, "99.0") && strings.Contains(sn.Reason, component.Supported["egress"][0])
		})
	})
}
