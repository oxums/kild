package sqlapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/dataapi"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/wasm"
	"github.com/lu2000luk/kild/sdk/go"
)

// TestSpinPostgresReal: a component built against Spin's own Postgres interface
// queries a real Postgres, through the real runner and this API (D367).
func TestSpinPostgresReal(t *testing.T) {
	bin := os.Getenv("KILD_F_WASM")
	if bin == "" {
		t.Skip("KILD_F_WASM is not set: it names a built tools/f-wasm")
	}
	code, err := os.ReadFile("../../../tools/f-wasm/tests/guests/spin.wasm")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(code)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	onEngines(t, func(t *testing.T, r *rig, e *real) {
		if e.name != "postgres" {
			t.Skip("Spin's interface is for Postgres")
		}
		e.admin("create table visits (id int8, who text, raw bytea, at date, about jsonb)")
		e.admin("grant all on visits to public")
		p, err := wasm.New(&sdk.Env{InstanceID: "cmp_1", StateDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(r.log, nil))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		cfg, _ := json.Marshal(map[string]any{"binary": bin, "sandbox": map[bool]string{true: "strict", false: "best-effort"}[runtime.GOOS == "linux"]})
		if err := p.Configure(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		p.Mount(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		c := functionv1connect.NewFunctionServiceClient(srv.Client(), srv.URL)
		put := c.PutArtifact(t.Context())
		component := &functionv1.Artifact{Digest: digest, Size: uint64(len(code)), MediaType: "application/wasm"}
		for _, m := range []*functionv1.PutArtifactRequest{{Msg: &functionv1.PutArtifactRequest_Artifact{Artifact: component}}, {Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: code}}} {
			if err := put.Send(m); err != nil && !errors.Is(err, io.EOF) { // EOF: the reason comes below
				t.Fatal(err)
			}
		}
		if _, err := put.CloseAndReceive(); err != nil {
			t.Fatal(err)
		}
		if _, err := c.SetDataApi(t.Context(), connect.NewRequest(&functionv1.SetDataApiRequest{Address: strings.TrimPrefix(r.http.URL, "http://"), Key: "a-key-of-this-test",
			Functions: []*functionv1.DataAccess{{FunctionId: "fn_a", Token: dataapi.MintFunction(r.key, "fn_a", time.Now().Add(time.Hour)), EndsAtMs: time.Now().Add(time.Hour).UnixMilli()}}})); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Deploy(t.Context(), connect.NewRequest(&functionv1.DeployRequest{Manifest: &functionv1.Manifest{FunctionId: "fn_a", ProjectId: "prj_1", EnvironmentId: "env_1", Name: "spin", Version: "v1",
			Artifact: component, Limits: &functionv1.Limits{TimeoutMs: 20_000}}})); err != nil {
			t.Fatal(err, r.log)
		}
		ask := func(what, body string) string {
			t.Helper()
			res, err := c.Invoke(t.Context(), connect.NewRequest(&functionv1.InvokeRequest{FunctionId: "fn_a",
				Request: &functionv1.HttpRequest{Method: "POST", Path: "/sql/" + what, Body: []byte("postgresql://kild:any@main.internal:5432/app\n" + body)}}))
			if err != nil {
				t.Fatal(err, r.log)
			}
			return string(res.Msg.Body)
		}
		// The guest's parameters: the largest int8, it's, 00 ff and NULL.
		if got, want := ask("query", "insert into visits values ($1, $2, $3, $4, '{\"a\": 1}') returning id, who, raw, at, about, 1.50::numeric as price, true as ok, 0.5::float8 as half"),
			`[Column { name: "id", data-type: DbDataType::Int64 }, Column { name: "who", data-type: DbDataType::Str }, Column { name: "raw", data-type: DbDataType::Binary }, Column { name: "at", data-type: DbDataType::Other }, Column { name: "about", data-type: DbDataType::Other }, Column { name: "price", data-type: DbDataType::Other }, Column { name: "ok", data-type: DbDataType::Boolean }, Column { name: "half", data-type: DbDataType::Floating64 }] `+
				`[[DbValue::Int64(9223372036854775807), DbValue::Str("it's"), DbValue::Binary([0, 255]), DbValue::DbNull, DbValue::Str("{\"a\":1}"), DbValue::Str("1.50"), DbValue::Boolean(true), DbValue::Floating64(0.5)]]`; strings.ReplaceAll(got, `{\"a\": 1}`, `{\"a\":1}`) != want {
			t.Errorf("a row:\n%s\nwant\n%s", got, want)
		}
		if got := ask("execute", "update visits set who = 'x'"); got != "1" {
			t.Errorf("execute: %s, want 1 row", got)
		}
		for statement, want := range map[string]string{"select 1 from from": "syntax error", "selec 1": "does not run SELEC", "select * from nowhere": "nowhere"} {
			if got := ask("execute", statement); !strings.Contains(got, "QueryFailed") || !strings.Contains(got, want) {
				t.Errorf("a wrong statement: %s", got)
			}
		}
		r.set(SetEnabled.Key, false)
		if got := ask("execute", "select 1"); !strings.Contains(got, "ConnectionFailed") || !strings.Contains(got, SetEnabled.Key) {
			t.Errorf("while SQL over HTTP is off: %s", got)
		}
	})
}
