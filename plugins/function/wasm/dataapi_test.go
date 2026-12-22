package wasm

// The edge cases, and the test that pins each:
//
//	a token in a file, the log, List or an error ... TestDataAPI, TestDataAPIInvalid
//	a new process has them before its functions .... TestDataAPIRestart
//	a call still runs on the process before ........ TestDataAPISwap
//	the process does not take them ................. TestDataAPIHangs
//	two at once: the older one never wins .......... TestDataAPIOrder
//	remove, and a removal that comes late .......... TestDataAPIRemove
//	a deploy that never comes ...................... TestDataAPIForgets

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

const apiAddress, apiKey = "127.0.0.1:40123", "OPEN-SESAME"

var hour = time.Now().Add(time.Hour).UnixMilli()

// inAnHour is an end no test reaches; n tells one from another.
func inAnHour(n int) int64 { return hour + int64(n) }

func data(id, token string, ends int64) *functionv1.DataAccess {
	return &functionv1.DataAccess{FunctionId: id, Token: token, EndsAtMs: ends}
}

func (b *bench) give(all ...*functionv1.DataAccess) error {
	_, err := b.c.SetDataApi(b.Context(), connect.NewRequest(&functionv1.SetDataApiRequest{Address: apiAddress, Key: apiKey, Functions: all}))
	return err
}

func (b *bench) mustGive(all ...*functionv1.DataAccess) {
	b.Helper()
	if err := b.give(all...); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) has(id, token string, ends int64) {
	b.Helper()
	if e, d := b.echo(id), b.state1(id); e.API.Token != token || e.API.Ends != ends || d.TokenEndsAtMs != ends {
		b.Errorf("%s has %+v and List says %d, want %s until %d", id, e.API, d.TokenEndsAtMs, token, ends)
	}
}

func TestDataAPI(t *testing.T) {
	b := newBench(t, "")
	if !b.caps().DataApi {
		t.Error("the capability is missing")
	}
	first, second := inAnHour(1), inAnHour(2)
	b.mustGive(&functionv1.DataAccess{FunctionId: "f", Token: "kdt_f1", EndsAtMs: first, Origin: "https://kild.example.com"}, data("g", "kdt_g1", first))
	if d := b.deploy("f", "1", "x"); d.TokenEndsAtMs != first {
		t.Errorf("deployed with %v, want a token until %d", d, first)
	}
	b.deploy("g", "1", "x")
	b.deploy("none", "1", "x")
	b.has("f", "kdt_f1", first)
	if o := b.echo("f").API.Origin; o != "https://kild.example.com" {
		t.Errorf("origin %q", o)
	}
	b.has("none", "", 0)
	b.mustGive(data("f", "kdt_f2", second))
	b.has("f", "kdt_f2", second)
	b.has("g", "kdt_g1", first) // it was not named
	b.mustGive(data("g", "", 0))
	b.has("g", "", 0)
	if n := strings.Count(b.journal(), "deploy "); n != 3 {
		t.Errorf("%d deploys, want 3: a new token is no new version", n)
	}

	b.r.close()
	for _, dir := range []string{b.state, b.bin} {
		_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || strings.HasPrefix(e.Name(), exeName("f-wasm")) {
				return err
			}
			if raw, err := os.ReadFile(p); err != nil || strings.Contains(string(raw), "kdt_") {
				t.Errorf("%s has a token, or cannot be read (%v)", p, err)
			}
			return nil
		})
	}
	b.log.mu.Lock()
	logged := string(b.log.all)
	b.log.mu.Unlock()
	if strings.Contains(logged, "kdt_") || !strings.Contains(logged, "is ready") {
		t.Errorf("the log has a token, or nothing:\n%s", logged)
	}
	b.open("")
	b.has("f", "", 0) // the core hands them over again
}

func TestDataAPIInvalid(t *testing.T) {
	b := newBench(t, "")
	const secret = "kdt_secret"
	ok := inAnHour(0)
	for _, address := range []string{"", secret, "127.0.0.1", "127.0.0.1:0", "localhost:80", "0.0.0.0:80", "10.0.0.1:80", "203.0.113.1:80", "[::1%1]:80", "[::ffff:10.0.0.1]:80", "http://127.0.0.1:80"} {
		_, err := b.c.SetDataApi(t.Context(), connect.NewRequest(&functionv1.SetDataApiRequest{Address: address, Key: apiKey}))
		wantErr(t, err, connect.CodeInvalidArgument, "/address")
		if strings.Contains(fmt.Sprint(err), secret) {
			t.Errorf("the error has the token: %v", err)
		}
	}
	for _, key := range []string{"", secret + " x", secret + "\r\nx: y", secret + "é"} {
		_, err := b.c.SetDataApi(t.Context(), connect.NewRequest(&functionv1.SetDataApiRequest{Address: apiAddress, Key: key}))
		wantErr(t, err, connect.CodeInvalidArgument, "/key")
		if strings.Contains(fmt.Sprint(err), secret) {
			t.Errorf("the error has the key: %v", err)
		}
	}
	origin := func(o string) *functionv1.DataAccess {
		return &functionv1.DataAccess{FunctionId: "f", Token: secret, EndsAtMs: ok, Origin: o}
	}
	for _, c := range []struct {
		at string
		a  *functionv1.DataAccess
	}{
		{"functionId", data("", secret, ok)}, {"endsAtMs", data("f", secret, 0)}, {"endsAtMs", data("f", secret, -1)},
		{"origin", origin("kild.example.com")}, {"origin", origin("ftp://kild.example.com")}, {"origin", origin("https://")},
		{"origin", origin("https://kild.example.com/")}, {"origin", origin("https://kild.example.com/v1")}, {"origin", origin("https://kild.example.com?a")},
		{"origin", origin("https://" + secret + "@kild.example.com")}, {"origin", origin("https://kild.example.com:x" + secret)}, {"origin", origin(secret)},
	} {
		err := b.give(data("other", secret, ok), c.a)
		wantErr(t, err, connect.CodeInvalidArgument, "/functions/1/"+c.at)
		if strings.Contains(fmt.Sprint(err), secret) {
			t.Errorf("the error has the token: %v", err)
		}
	}
	b.deploy("other", "1", "x")
	b.has("other", "", 0) // a request that is refused changes nothing
	for _, address := range []string{"[::1]:80", "[::ffff:127.0.0.1]:80", "127.1.2.3:65535"} {
		if _, err := b.c.SetDataApi(t.Context(), connect.NewRequest(&functionv1.SetDataApiRequest{Address: address, Key: apiKey, Functions: []*functionv1.DataAccess{data("other", secret, ok), data("gone", "", 0)}})); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
}

func TestDataAPIRestart(t *testing.T) {
	b := newBench(t, "")
	ends := inAnHour(0)
	b.deploy("f", "1", "x")
	b.deploy("g", "1", "x")
	b.mustGive(data("f", "kdt_f", ends), data("g", "kdt_g", ends))
	pid := b.echo("f").Pid
	_, _ = b.invoke("f", "/crash")
	if b.echo("f").Pid == pid {
		t.Fatal("the process did not stop")
	}
	b.has("f", "kdt_f", ends)
	b.has("g", "kdt_g", ends)
	_, last, _ := strings.Cut(b.journal(), "deploy g 1\n")
	_, last, _ = strings.Cut(last, "start ")
	if first := strings.Index(last, "deploy "); first < 0 || strings.Count(last[:first], "api ") != 2 {
		t.Errorf("the new process got a function before the tokens:\n%s", last)
	}
	// They are kept for a process that does not run yet, too.
	b.mode(fakeMode{Fatal: "no"})
	_, _ = b.invoke("f", "/crash")
	b.eventually("no process", func() bool { return b.r.current() == nil })
	b.mustGive(data("f", "kdt_f2", ends+1))
	if d := b.state1("f"); d.TokenEndsAtMs != 0 {
		t.Errorf("List says %d and no process has a token", d.TokenEndsAtMs)
	}
	b.mode(fakeMode{})
	b.r.wake()
	b.eventually("the function runs", func() bool { return b.state1("f").State == "running" })
	b.has("f", "kdt_f2", ends+1)
}

func TestDataAPISwap(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	b.mustGive(data("f", "kdt_1", inAnHour(1)))
	old := b.echo("f").Pid
	running := make(chan echoed, 1)
	go func() {
		res, err := b.invoke("f", "/wait?n=4000")
		if err != nil {
			t.Error(err)
		}
		running <- b.read(res)
	}()
	time.Sleep(100 * time.Millisecond)
	if err := b.r.configure(t.Context(), b.config(`{"poolSlots":10}`)); err != nil {
		t.Fatal(err)
	}
	b.eventually("the new process serves", func() bool { return b.echo("f").Pid != old })
	b.has("f", "kdt_1", inAnHour(1))
	b.mustGive(data("f", "kdt_2", inAnHour(2)))
	b.has("f", "kdt_2", inAnHour(2))
	if line := fmt.Sprintf("api %d %s %s f %d\n", old, apiAddress, apiKey, inAnHour(2)); !strings.Contains(b.journal(), line) {
		t.Errorf("the old process still runs a call and did not get the new token:\n%s", b.journal())
	}
	if e := <-running; e.Pid != old {
		t.Errorf("the call ended on %d, want %d", e.Pid, old)
	}
}

func TestDataAPIHangs(t *testing.T) {
	b := &bench{T: t, state: t.TempDir(), bin: t.TempDir()}
	fakeBinary(t, b.bin)
	b.mode(fakeMode{Deaf: true})
	b.open(`{"startTimeoutMs":1000}`)
	b.deploy("f", "1", "x")
	b.mode(fakeMode{})
	err := b.give(data("f", "kdt_f", inAnHour(0)))
	wantErr(t, err, connect.CodeUnavailable, "try again")
	if strings.Contains(fmt.Sprint(err), "kdt_") {
		t.Errorf("the error has the token: %v", err)
	}
	// The next process has it without another call.
	b.eventually("the next process", func() bool { d := b.state1("f"); return d.State == "running" && d.TokenEndsAtMs != 0 })
	b.has("f", "kdt_f", inAnHour(0))
}

func TestDataAPIOrder(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	for round := range 40 {
		var all sync.WaitGroup
		for n := range 6 {
			all.Go(func() {
				if err := b.give(data("f", fmt.Sprintf("kdt_%d_%d", round, n), inAnHour(n+1))); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
		b.r.mu.Lock()
		want := b.r.access["f"]
		b.r.mu.Unlock()
		if got := b.echo("f").API; got != want {
			t.Fatalf("round %d: the process has %+v, the newest is %+v", round, got, want)
		}
	}
}

func TestDataAPIRemove(t *testing.T) {
	b := newBench(t, `{"compileTimeoutMs":300}`)
	ends := inAnHour(0)
	b.deploy("f", "1", "x")
	b.mustGive(data("f", "kdt_f", ends))
	if _, err := b.c.Remove(t.Context(), connect.NewRequest(&functionv1.RemoveRequest{FunctionId: "f"})); err != nil {
		t.Fatal(err)
	}
	b.r.mu.Lock()
	left := len(b.r.access) + len(b.r.cur.access)
	b.r.mu.Unlock()
	if left != 0 {
		t.Errorf("%d tokens are left", left)
	}
	b.deploy("f", "1", "x")
	b.has("f", "", 0)

	// A deploy nobody waited for is undone, and the token of the next one stays.
	slow := "slow 900;"
	if err := b.upload(component(slow), slow); err != nil {
		t.Fatal(err)
	}
	b.mustGive(data("g", "kdt_g", ends))
	_, err := b.tryDeploy(manifestOf("g", "1", slow))
	wantErr(t, err, connect.CodeDeadlineExceeded)
	b.eventually("it is undone", func() bool { return strings.Contains(b.journal(), "remove g") })
	b.eventually("g is deployed", func() bool {
		if err := b.upload(component("x"), "x"); err != nil {
			t.Fatal(err)
		}
		_, err := b.tryDeploy(manifestOf("g", "2", "x"))
		return err == nil
	})
	b.has("g", "kdt_g", ends)
}

func TestDataAPIForgets(t *testing.T) {
	b := newBench(t, "")
	b.deploy("f", "1", "x")
	b.mustGive(data("f", "kdt_f", 1), data("never", "kdt_n", inAnHour(0)))
	b.mustGive(data("late", "kdt_l", 1))
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	if len(b.r.access) != 2 || b.r.access["f"].Token == "" || b.r.access["never"].Token == "" || len(b.r.cur.access) != 2 {
		t.Errorf("kept %d, the process %d; want f, which is deployed, and never, whose token is good", len(b.r.access), len(b.r.cur.access))
	}
}
