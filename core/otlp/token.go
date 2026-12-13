// Package otlp is Kild's OpenTelemetry front door (docs/09): a receiver for
// OTLP over gRPC and HTTP that workloads report to with the OTEL_* variables
// Kild injects, and exporters that forward everything Kild collects to
// external OTLP, Prometheus remote-write and Loki endpoints.
//
// Where a record comes from is decided by its ingest token, never by what the
// sender claims: the token names the project, environment and service it was
// minted for, and those become the record's labels.
package otlp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// Claims are what an ingest token proves.
type Claims struct {
	Project, Environment, Service string
}

const tokenPrefix = "kotlp1."

var b64 = base64.RawURLEncoding

// Mint returns the ingest token for a service: its ids and an HMAC-SHA256
// over them (truncated to 128 bits). Stateless: rotating the key revokes
// every token at once.
func Mint(key []byte, c Claims) string {
	body := b64.EncodeToString([]byte(c.Project + "\x00" + c.Environment + "\x00" + c.Service))
	return tokenPrefix + body + "." + b64.EncodeToString(sign(key, body))
}

func sign(key []byte, body string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(tokenPrefix + body))
	return m.Sum(nil)[:16]
}

// ErrToken is a missing, malformed or forged token.
var ErrToken = errors.New("missing or invalid Kild ingest token")

// Verify checks a token (with or without "Bearer ") and returns its claims.
func Verify(key []byte, tok string) (Claims, error) {
	tok = strings.TrimSpace(tok)
	if len(tok) > 7 && strings.EqualFold(tok[:7], "bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	rest, ok := strings.CutPrefix(tok, tokenPrefix)
	if !ok || len(key) == 0 {
		return Claims{}, ErrToken
	}
	body, mac, ok := strings.Cut(rest, ".")
	if !ok {
		return Claims{}, ErrToken
	}
	got, err := b64.DecodeString(mac)
	if err != nil || !hmac.Equal(got, sign(key, body)) {
		return Claims{}, ErrToken
	}
	raw, err := b64.DecodeString(body)
	if err != nil {
		return Claims{}, ErrToken
	}
	parts := strings.Split(string(raw), "\x00")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return Claims{}, ErrToken
	}
	return Claims{Project: parts[0], Environment: parts[1], Service: parts[2]}, nil
}
