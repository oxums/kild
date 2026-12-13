package outbound

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The Standard Webhooks spec's published test vector.
func TestSignSpecVector(t *testing.T) {
	secret := "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	body := []byte(`{"test": 2432232314}`)
	got, err := Sign("msg_p5jXN8AQM9LWM0D4loKWxJek", time.Unix(1614265330, 0), body, secret)
	if err != nil {
		t.Fatal(err)
	}
	if want := "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestVerifyRoundTripRotationAndReplay(t *testing.T) {
	old, cur := NewSecret(), NewSecret()
	now := time.Now()
	body := []byte(`{"type":"deployment.live"}`)
	h := http.Header{}
	if err := SetHeaders(h, "msg_1", now, body, cur, old); err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Fields(h.Get(HeaderSignature))); n != 2 {
		t.Fatalf("want two signatures during rotation, got %d", n)
	}
	for _, s := range []string{cur, old} {
		if err := Verify(s, h, body, 0, now); err != nil {
			t.Fatalf("verify with %s: %v", s[:10], err)
		}
	}
	if err := Verify(NewSecret(), h, body, 0, now); !errors.Is(err, ErrNoMatch) {
		t.Fatalf("other secret: %v", err)
	}
	if err := Verify(cur, h, []byte(`{"type":"tampered"}`), 0, now); !errors.Is(err, ErrNoMatch) {
		t.Fatalf("tampered body: %v", err)
	}
	if err := Verify(cur, h, body, time.Minute, now.Add(10*time.Minute)); !errors.Is(err, ErrTimestampRange) {
		t.Fatalf("replay outside window: %v", err)
	}
	if err := Verify(cur, http.Header{}, body, 0, now); !errors.Is(err, ErrMissingHeaders) {
		t.Fatalf("missing headers: %v", err)
	}
	if _, err := Sign("m", now, body, "whsec_short"); !errors.Is(err, ErrBadSecret) {
		t.Fatalf("short secret: %v", err)
	}
}
