package fake_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	"github.com/lu2000luk/kild/plugins/source/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

var fast = json.RawMessage(`{"ciSeconds":0}`)

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "source", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}, Config: fast})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// TestWebhookSignature checks the HMAC gate, which the contract suite cannot see.
func TestWebhookSignature(t *testing.T) {
	srv, err := sdk.NewServer(fake.New, &sdk.Env{Logger: sdk.NewLogger(nopWriter{}, "error")}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := []byte(`{"owner":"acme","repositories":["web"],"forgeUrl":"https://git.example.com","defaultBranch":"main","ciSeconds":0,"maxChangedFiles":10,"tokenTTLSeconds":60,"webhookSecret":"s3cret"}`)
	if err := srv.Plugin().Configure(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.Plugin().Mount(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	c := sourcev1connect.NewSourceServiceClient(ts.Client(), ts.URL)
	body := []byte(`{"repository":"acme/web","ref":"refs/heads/main","commit":"abc1234"}`)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	good := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	res, err := c.ParseWebhook(context.Background(), connect.NewRequest(&sourcev1.ParseWebhookRequest{
		Headers: map[string]string{"x-kild-event": "push", "x-kild-signature": good}, Body: body}))
	if err != nil || len(res.Msg.Events) != 1 || res.Msg.Events[0].Type != sourcev1.EventType_EVENT_TYPE_PUSH {
		t.Fatalf("signed push: %v, %v", res, err)
	}
	_, err = c.ParseWebhook(context.Background(), connect.NewRequest(&sourcev1.ParseWebhookRequest{
		Headers: map[string]string{"x-kild-event": "push", "x-kild-signature": "sha256=00"}, Body: body}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("bad signature: got %v, want unauthenticated", err)
	}
	res, err = c.ParseWebhook(context.Background(), connect.NewRequest(&sourcev1.ParseWebhookRequest{
		Headers: map[string]string{"x-kild-event": "star", "x-kild-signature": good}, Body: body}))
	if err != nil || len(res.Msg.Events) != 0 {
		t.Fatalf("unknown event: %v, %v", res, err)
	}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
