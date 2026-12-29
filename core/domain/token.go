package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"math/big"
	"strings"
)

// TokenType is the <type> part of a token. It never contains '_'.
type TokenType string

const (
	TokenPersonal  TokenType = "pat"   // personal access token
	TokenProject   TokenType = "prj"   // bound to one environment; for CI
	TokenOAuth     TokenType = "oauth" // MCP clients and third-party apps
	TokenFederated TokenType = "fed"   // short-lived, exchanged for an OIDC token
	TokenDeploy    TokenType = "dep"   // bound to one environment; may only read and deploy
	TokenSession   TokenType = "ses"   // browser session cookie value
	TokenSetup     TokenType = "setup" // one-time first-admin link
	TokenPassword  TokenType = "pwd"   // one-time link to set a new password
)

const (
	tokenRandomLen   = 32 // base62 chars ≈ 190 bits
	tokenChecksumLen = 6
	base62           = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

var ErrBadToken = errors.New("malformed token")

// NewSecret returns a token "kild_<type>_<random>_<checksum>" and the hash to
// store. The checksum (CRC32 in base62) lets secret scanners and the server
// reject typos without a database lookup, as GitHub's tokens do.
func NewSecret(t TokenType) (token, hash string) {
	var b strings.Builder
	max := big.NewInt(int64(len(base62)))
	for range tokenRandomLen {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err) // crypto/rand never fails on supported platforms
		}
		b.WriteByte(base62[n.Int64()])
	}
	body := "kild_" + string(t) + "_" + b.String()
	token = body + "_" + checksum(body)
	return token, HashSecret(token)
}

// ParseSecret checks a token's shape and checksum and returns its type.
func ParseSecret(token string) (TokenType, error) {
	parts := strings.Split(token, "_")
	if len(parts) != 4 || parts[0] != "kild" || len(parts[2]) != tokenRandomLen || len(parts[3]) != tokenChecksumLen {
		return "", ErrBadToken
	}
	if checksum(strings.Join(parts[:3], "_")) != parts[3] {
		return "", ErrBadToken
	}
	return TokenType(parts[1]), nil
}

// HashSecret is the stored form of a token. Tokens carry ~190 random bits, so
// a fast hash is safe; a slow password hash would only add latency per request.
func HashSecret(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// SecretHint is the suffix shown in token lists.
func SecretHint(token string) string {
	if len(token) < 4 {
		return ""
	}
	return "…" + token[len(token)-4:]
}

func checksum(s string) string {
	n := crc32.ChecksumIEEE([]byte(s))
	out := make([]byte, tokenChecksumLen)
	for i := tokenChecksumLen - 1; i >= 0; i-- {
		out[i] = base62[n%62]
		n /= 62
	}
	return string(out)
}
