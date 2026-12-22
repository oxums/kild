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

// P4 WASM functions, phases W0 and W1 (docs/15): the starter, an uploaded
// component, a streamed answer, limits that end one call only, a refused host
// and a rollback by digest, through the public API and the real runner.

// probe is the runner's own test component (tools/f-wasm/guests/src/probe.rs).
func probe(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "tools", "f-wasm", "tests", "guests", "probe.wasm"))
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

func TestFunctionsWasm(t *testing.T) {
	c := item(t, "functions.wasm")
	p := newProject(t, c)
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
	v = putWasm(t, c, v, probe(t))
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
		var said string
		for _, inv := range invocations(t, c, v.ID) {
			said += inv.Error + "\n"
		}
		if !strings.Contains(said, want) {
			t.Errorf("%s: no invocation names %s: %s", path, want, said)
		}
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
