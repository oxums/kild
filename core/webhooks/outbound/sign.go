package outbound

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Standard Webhooks signing (https://www.standardwebhooks.com, spec
// github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md),
// the scheme Svix, Clerk, Resend and others use. Like Stripe's
// Stripe-Signature, the timestamp is part of the signed content so a
// receiver can refuse replays outside a tolerance window.
//
//	webhook-id:        a unique message id (the same on every retry: receivers dedupe on it)
//	webhook-timestamp: Unix seconds
//	webhook-signature: "v1,<base64 HMAC-SHA256(key, id + "." + timestamp + "." + body)>",
//	                   space-separated when several secrets are valid (rotation)
const (
	HeaderID        = "webhook-id"
	HeaderTimestamp = "webhook-timestamp"
	HeaderSignature = "webhook-signature"
	SecretPrefix    = "whsec_"
	// DefaultTolerance is the replay window receivers should allow (the spec's 5 minutes).
	DefaultTolerance = 5 * time.Minute
)

var (
	ErrBadSecret       = errors.New("webhook secret must look like whsec_<base64>")
	ErrNoMatch         = errors.New("no webhook signature matches")
	ErrTimestampRange  = errors.New("webhook timestamp outside the tolerance window")
	ErrMissingHeaders  = errors.New("webhook-id, webhook-timestamp and webhook-signature headers are required")
	ErrBadTimestamp    = errors.New("webhook-timestamp is not Unix seconds")
	secretRawBytes     = 32
	minSecretRawLength = 24
)

// NewSecret returns a new signing secret "whsec_<base64 of 32 random bytes>".
func NewSecret() string {
	b := make([]byte, secretRawBytes)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return SecretPrefix + base64.StdEncoding.EncodeToString(b)
}

func secretKey(secret string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, SecretPrefix))
	if err != nil || len(key) < minSecretRawLength {
		return nil, ErrBadSecret
	}
	return key, nil
}

// Sign returns the webhook-signature header value for body, signed with
// every secret given (the current one first; during rotation the previous
// one too, so receivers that have not updated yet still verify).
func Sign(msgID string, ts time.Time, body []byte, secrets ...string) (string, error) {
	var sigs []string
	for _, s := range secrets {
		if s == "" {
			continue
		}
		key, err := secretKey(s)
		if err != nil {
			return "", err
		}
		sigs = append(sigs, "v1,"+sign(key, msgID, ts.Unix(), body))
	}
	if len(sigs) == 0 {
		return "", ErrBadSecret
	}
	return strings.Join(sigs, " "), nil
}

func sign(key []byte, msgID string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msgID + "." + strconv.FormatInt(ts, 10) + "."))
	m.Write(body)
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// SetHeaders sets the three Standard Webhooks headers on h.
func SetHeaders(h http.Header, msgID string, ts time.Time, body []byte, secrets ...string) error {
	sig, err := Sign(msgID, ts, body, secrets...)
	if err != nil {
		return err
	}
	h.Set(HeaderID, msgID)
	h.Set(HeaderTimestamp, strconv.FormatInt(ts.Unix(), 10))
	h.Set(HeaderSignature, sig)
	return nil
}

// Verify checks a received webhook against secret: the headers, a signature
// match in constant time, and the timestamp within tolerance of now (both
// directions). This is what a receiver runs; Kild uses it in tests and in
// `kild webhooks verify`.
func Verify(secret string, h http.Header, body []byte, tolerance time.Duration, now time.Time) error {
	id, tsRaw, sigs := h.Get(HeaderID), h.Get(HeaderTimestamp), h.Get(HeaderSignature)
	if id == "" || tsRaw == "" || sigs == "" {
		return ErrMissingHeaders
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return ErrBadTimestamp
	}
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return fmt.Errorf("%w: sent %s ago, tolerance %s", ErrTimestampRange, d.Round(time.Second), tolerance)
	}
	key, err := secretKey(secret)
	if err != nil {
		return err
	}
	want := []byte(sign(key, id, ts, body))
	for _, part := range strings.Fields(sigs) {
		version, sig, ok := strings.Cut(part, ",")
		if ok && version == "v1" && hmac.Equal([]byte(sig), want) {
			return nil
		}
	}
	return ErrNoMatch
}
