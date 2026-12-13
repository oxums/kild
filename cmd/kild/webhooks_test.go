package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

func TestWebhooksVerify(t *testing.T) {
	secret := outbound.NewSecret()
	body := []byte(`{"type":"webhook.test","timestamp":"2026-01-02T15:04:05Z","data":{}}`)
	now := time.Now()
	h := http.Header{}
	if err := outbound.SetHeaders(h, "msg_1", now, body, secret); err != nil {
		t.Fatal(err)
	}
	run := func(sig string) error {
		t.Helper()
		r, w, _ := os.Pipe()
		_, _ = w.Write(body)
		_ = w.Close()
		old := os.Stdin
		os.Stdin = r
		defer func() { os.Stdin = old }()
		var eb bytes.Buffer
		oldOut, oldErr := stdout, stderr
		stdout, stderr = &tw{w: io.Discard, width: 100}, &tw{w: &eb, width: 100}
		defer func() { stdout, stderr = oldOut, oldErr }()
		cmd := verifyCmd()
		cmd.SetArgs([]string{"--secret", secret, "--id", "msg_1", "--timestamp", strconv.FormatInt(now.Unix(), 10), "--signature", sig})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return cmd.Execute()
	}
	if err := run(h.Get(outbound.HeaderSignature)); err != nil {
		t.Fatalf("valid signature refused: %v", err)
	}
	if err := run("v1,AAAA"); err == nil {
		t.Fatal("forged signature accepted")
	}
}
