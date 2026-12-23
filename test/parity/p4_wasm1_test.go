package parity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// P4 WASM functions (docs/15), phases W0 to W2 (not in a file called *_wasm_test.go:
// to Go that is for GOARCH=wasm, and it leaves it out without a word): the starter, an uploaded
// component, a streamed answer, limits that end one call only, a refused host
// and a rollback by digest, through the public API and the real runner.

// guest is one of the runner's own test components (tools/f-wasm/guests/src).
func guest(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "tools", "f-wasm", "tests", "guests", name+".wasm"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// putWasm uploads a component as the function's code and waits until it serves.
func putWasm(t *testing.T, c *client, v fnView, wasm []byte) fnView {
	t.Helper()
	status, body := sendWasm(t, c, v.ID, wasm)
	if status != 200 {
		t.Fatalf("upload: %d %s", status, body)
	}
	return waitServing(t, c, v.ID, v.Serving.ID)
}

func sendWasm(t *testing.T, c *client, id string, wasm []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest("PUT", c.base+"/v1/functions/"+id+"/artifact?name=probe.wasm", bytes.NewReader(wasm))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/wasm")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func digestOf(t *testing.T, v fnView) string {
	t.Helper()
	var sp struct{ Artifact struct{ Digest string } }
	if err := json.Unmarshal(v.Spec, &sp); err != nil || sp.Artifact.Digest == "" {
		t.Fatalf("the spec names no component (%v): %s", err, v.Spec)
	}
	return sp.Artifact.Digest
}

// wasmRunner is the f/wasm instance, made if there is none; without its program the test is skipped.
func wasmRunner(t *testing.T, c *client) string {
	t.Helper()
	id, avail, reason := runnerOf(t, c, "f/wasm")
	if id == "" {
		var cv struct{ ID string }
		c.ok(t, "POST", "/v1/components", map[string]any{"component": "f/wasm", "name": "parity wasm"}, &cv)
		id = cv.ID
		t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+id, nil, nil) })
	}
	eventually(t, func() string { return "f/wasm never became available: " + reason }, func() bool {
		_, avail, reason = runnerOf(t, c, "f/wasm")
		return avail || strings.Contains(reason, "was not found")
	})
	if !avail {
		t.Skip("the f-wasm binary is not installed here (not verified): " + reason)
	}
	return id
}

func TestFunctionsWasm(t *testing.T) {
	c := item(t, "functions.wasm")
	p := newProject(t, c)
	id := wasmRunner(t, c)
	pub := newClient(c.base)

	// The starter answers at once, with no build and nothing uploaded.
	v := newFunction(t, p, "probe", id, true)
	first, firstDigest := v.Serving.ID, digestOf(t, v)
	var hello struct{ Message string }
	pub.ok(t, "GET", "/fn/"+v.ID+"/", nil, &hello)
	if hello.Message != "Hello from WebAssembly on Kild" {
		t.Fatalf("the starter answered %+v", hello)
	}

	// Only components are taken, and a refused upload changes nothing.
	if status, body := sendWasm(t, c, v.ID, []byte("\x00asm\x01\x00\x00\x00")); status < 400 || status >= 500 || !strings.Contains(body, "component") {
		t.Errorf("a core module: %d %s, want it refused with what to build instead", status, body)
	}
	v = putWasm(t, c, v, guest(t, "probe"))
	if digestOf(t, v) == firstDigest {
		t.Fatal("the upload did not change the component")
	}

	// The first part arrives while the function still sleeps before the next.
	start := time.Now()
	res, err := http.Get(c.base + "/fn/" + v.ID + "/stream?1000")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	lines := bufio.NewReader(res.Body)
	line, err := lines.ReadString('\n')
	if err != nil || line != "part 0\n" {
		t.Fatalf("the first part: %q %v", line, err)
	}
	early := time.Since(start)
	rest, err := io.ReadAll(lines)
	if err != nil || string(rest) != "part 1\npart 2\n" {
		t.Fatalf("the rest: %q %v", rest, err)
	}
	if all := time.Since(start); all-early < time.Second {
		t.Errorf("the first part came after %s of %s: the answer was not streamed", early, all)
	}
	if res.Header.Get("X-Kild-Fn-Result") != "" || res.Header.Get("X-Kild-Fn-Error") != "" {
		t.Errorf("the function could forge the runner's own headers: %v", res.Header)
	}

	// A loop and a hungry call end alone, and say which setting decides.
	other := newFunction(t, p, "neighbour", id, true)
	v = saveSpec(t, c, v, func(sp map[string]any) { sp["limits"] = map[string]any{"timeoutMs": 1000, "memoryMb": 16} })
	for path, want := range map[string]string{"/loop": "limits.timeoutMs", "/alloc?64": "limits.memoryMb"} {
		status, _, body, err := pub.raw("GET", "/fn/"+v.ID+path, nil)
		if err != nil || status < 500 {
			t.Errorf("%s: %d %s %v, want it ended", path, status, body, err)
		}
		var said string // recorded once the answer is out
		eventually(t, func() string { return path + ": no invocation names " + want + ": " + said }, func() bool {
			said = ""
			for _, inv := range invocations(t, c, v.ID) {
				said += inv.Error + "\n"
			}
			return strings.Contains(said, want)
		})
		pub.ok(t, "GET", "/fn/"+other.ID+"/", nil, &hello)
	}

	// Hosts outside the project's allow-list: refused, and the log names the policy.
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/egress", map[string]any{"mode": "allowlist", "allow": []string{"api.example.com"}}, nil)
	var seen string
	eventually(t, func() string { return "the runner never got the policy: " + seen }, func() bool {
		status, _, body, err := pub.raw("GET", "/fn/"+v.ID+"/fetch?http://blocked.example.net/", nil)
		if err != nil || status != 200 || !strings.Contains(string(body), "HttpRequestDenied") {
			seen = fmt.Sprint(status, string(body), err)
			return false
		}
		var log struct{ Lines []struct{ Text string } }
		c.ok(t, "GET", "/v1/functions/"+v.ID+"/runner-logs", nil, &log)
		seen = fmt.Sprint(log.Lines)
		return strings.Contains(seen, "egress policy")
	})

	// Rolling back runs the earlier component, by its digest, without a build.
	var d deployment
	c.ok(t, "POST", "/v1/deployments/"+first+"/rollback", nil, &d)
	waitServing(t, c, v.ID, v.Serving.ID)
	pub.ok(t, "GET", "/fn/"+v.ID+"/", nil, &hello)
	if status, h, _, err := c.raw("GET", "/v1/functions/"+v.ID+"/artifact?deployment="+d.ID, nil); err != nil || status != 200 || h.Get("Docker-Content-Digest") != firstDigest {
		t.Errorf("the rollback runs %s (%d, %v), want %s", h.Get("Docker-Content-Digest"), status, err, firstDigest)
	}
}

// Phase W2: the typed exports, fuel, warm instances and precompiled components.
func TestFunctionsWasmWorld(t *testing.T) {
	c := item(t, "functions.wasm_world")
	opsSet(t, c, "queue.retry.base", 50)
	opsSet(t, c, "queue.retry.max", 200)
	p := newProject(t, c)
	v := putWasm(t, c, newFunction(t, p, "events", wasmRunner(t, c), true), guest(t, "events"))
	var shown struct{ Exports []string }
	c.ok(t, "GET", "/v1/functions/"+v.ID, nil, &shown)
	if strings.Join(shown.Exports, " ") != "http schedule queue" {
		t.Errorf("exports %v", shown.Exports)
	}
	pub := newClient(c.base)
	count := func() string {
		t.Helper()
		status, _, body, err := pub.raw("GET", "/fn/"+v.ID+"/count", nil)
		if err != nil || status != 200 {
			t.Fatalf("/count: %d %s %v", status, body, err)
		}
		return string(body)
	}
	if a, b := count(), count(); a != "1" || b != "1" {
		t.Errorf("an instance answered twice without limits.reuse: %s, %s", a, b)
	}

	if status, body := sendWasm(t, c, v.ID, []byte("\x7fELF\x02\x01\x01\x00 machine code")); status < 400 || status >= 500 || !strings.Contains(body, "functions.wasm.allow_precompiled") {
		t.Errorf("a .cwasm nobody trusts: %d %s", status, body)
	}

	v = saveSpec(t, c, v, func(sp map[string]any) {
		sp["limits"] = map[string]any{"reuse": true, "fuel": 50_000_000}
		sp["schedules"] = []any{map[string]any{"cron": "@every 2s"}}
		sp["queues"] = []any{map[string]any{"queue": "mail", "batchSize": 5}}
	})
	eventually(t, func() string { return "no instance was used again" }, func() bool { return count() != "1" })
	if status, _, body, err := pub.raw("GET", "/fn/"+v.ID+"/loop", nil); err != nil || status < 500 {
		t.Errorf("/loop: %d %s %v, want it ended", status, body, err)
	}

	var sent struct{ IDs []string }
	c.ok(t, "POST", p.envPath()+"/queues/mail/messages", map[string]any{"messages": []any{"one", "again"}, "maxAttempts": 2}, &sent)
	var dead struct {
		Items []struct{ ID, LastError string }
	}
	eventually(t, func() string { return fmt.Sprintf("only the message that queue() handed back dies: %+v", dead.Items) }, func() bool {
		c.ok(t, "GET", p.envPath()+"/queues/mail/messages?state=dead", nil, &dead)
		return len(dead.Items) == 1 && dead.Items[0].ID == sent.IDs[1]
	})
	var seen []fnInvocation
	eventually(t, func() string { return fmt.Sprintf("a scheduled() call and a loop that names limits.fuel: %+v", seen) }, func() bool {
		var scheduled, fuel bool
		seen = invocations(t, c, v.ID)
		for _, inv := range seen {
			scheduled = scheduled || inv.Trigger == "schedule" && inv.Status == 204
			fuel = fuel || strings.Contains(inv.Error, "limits.fuel")
		}
		return scheduled && fuel
	})
}
