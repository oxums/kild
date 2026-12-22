package wasm_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/wasm"
)

// TestLanguagesAnswer calls what presets.TestPresets compiled from each
// language's starter: HTTP, a schedule and a queue message, on the real runner.
func TestLanguagesAnswer(t *testing.T) {
	dir := os.Getenv("KILD_TEST_WASM_OUT")
	if dir == "" {
		t.Skip("set KILD_TEST_WASM_OUT to the folder that presets.TestPresets filled: just test-wasm-presets")
	}
	bin := realBinary()
	if bin == "" {
		t.Fatal("f-wasm is not built: run cargo build in tools/f-wasm, or name one in KILD_F_WASM")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := filepath.Glob(filepath.Join(dir, "*.wasm"))
	if err != nil || len(compiled) == 0 {
		t.Fatalf("no .wasm files in %s (%v)", dir, err)
	}
	h := component.New(component.Options{StateDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h.Register(component.Definition{ID: wasm.ID, Mode: component.ModeInProc, Factory: wasm.New})
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	if err := h.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]any{"binary": bin})
	inst, err := h.Create(t.Context(), component.CreateRequest{Component: wasm.ID, Name: "languages", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range compiled {
		lang := strings.TrimSuffix(filepath.Base(file), ".wasm")
		t.Run(lang, func(t *testing.T) { callLanguage(t, h, inst.ID, lang, file) })
	}
}

func callLanguage(t *testing.T, h *component.Host, instance, lang, file string) {
	code, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var c functionv1connect.FunctionServiceClient
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		conn, err := h.Conn(instance)
		if err == nil {
			c = functionv1connect.NewFunctionServiceClient(conn.HTTPClient, conn.BaseURL)
			if _, err = c.List(t.Context(), connect.NewRequest(&functionv1.ListRequest{})); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the runner did not start: %v", err)
		}
	}
	sum := sha256.Sum256(code)
	art := &functionv1.Artifact{Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: uint64(len(code)), MediaType: "application/wasm"}
	up := c.PutArtifact(t.Context())
	_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Artifact{Artifact: art}})
	for rest := code; len(rest) > 0; {
		n := min(len(rest), 256<<10)
		_ = up.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: rest[:n]}})
		rest = rest[n:]
	}
	if _, err := up.CloseAndReceive(); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := c.Deploy(t.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: &functionv1.Manifest{
		FunctionId: lang, Version: "1", Artifact: art, TriggerToken: "tok", Limits: &functionv1.Limits{TimeoutMs: 30_000}}})); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d bytes, ready to run after %s", len(code), time.Since(started).Round(time.Millisecond))
	for _, call := range []struct {
		trigger, query, body string
		printed              string
		answer               string // JSON it has to be; "": any 2xx
	}{
		{"", "name=Ada", "", "Hello Ada from /hi", `{"message":"Hello, Ada!"}`},
		{"schedule", "", `{"cron":"*/5 * * * *","scheduledTime":1766440000000}`, "Scheduled run (*/5 * * * *)", ""},
		{"queue", "", `{"queue":"orders","messages":[{"id":"m1","body":{"order":42},"attempts":1}]}`, "orders m1: ", `{"retry":[]}`},
	} {
		req := &functionv1.HttpRequest{Method: "GET", Path: "/hi", Query: call.query}
		if call.trigger != "" {
			req = &functionv1.HttpRequest{Method: "POST", Path: "/", Body: []byte(call.body), Headers: []*functionv1.Header{
				{Name: "content-type", Value: "application/json"}, {Name: "x-kild-trigger", Value: call.trigger}, {Name: "x-kild-trigger-token", Value: "tok"}}}
		}
		started := time.Now()
		res, err := c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: lang, InvocationId: lang + call.trigger, Request: req}))
		if err != nil {
			t.Errorf("%q: %v", call.trigger, err)
			continue
		}
		m := res.Msg
		var printed strings.Builder
		for _, l := range m.Logs {
			printed.WriteString(l.Text + "\n")
		}
		if m.Status/100 != 2 || m.Error != "" || !strings.Contains(printed.String(), call.printed) || call.answer != "" && compact(m.Body) != call.answer {
			t.Errorf("%q answered %d %s (error %q, printed %q), want %s and %q", call.trigger, m.Status, m.Body, m.Error, printed.String(), call.answer, call.printed)
		}
		t.Logf("%q: %s", call.trigger, time.Since(started).Round(time.Millisecond))
	}
}

// compact is a JSON body without its white space.
func compact(b []byte) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	out, _ := json.Marshal(v)
	return string(out)
}
