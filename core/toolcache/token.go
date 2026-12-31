package toolcache

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Scope names (D231). Shared is written by trusted builds and read by
// everyone in the project; a pull request reads it and writes its own; a
// person's token from `kild cache env` writes theirs.
const ScopeShared = "shared"

// SharedProject is whose entries are those the projects of a workspace share. No
// project has such an id.
const SharedProject = "_shared"

// scopeProtected is the part of it that builds of protected environments wrote, of
// projects where no other may (toolcache.shared_write).
const scopeProtected = "protected"

// PRScope is a pull request's own scope.
func PRScope(n string) string { return "pr-" + n }

// UserScope is a person's own scope.
func UserScope(id string) string { return "user-" + id }

// Claims are what a tool cache token proves. It is checked with the key
// alone: no store read per request.
type Claims struct {
	Workspace string   `json:"w"`
	Project   string   `json:"p"`
	Instance  string   `json:"i"`            // the build cache component holding the blobs
	Read      []string `json:"r"`            // scopes read, in order (own first)
	Write     string   `json:"wr,omitempty"` // the scope written; empty: read-only
	Tools     []string `json:"t,omitempty"`  // empty: every tool
	Subject   string   `json:"s,omitempty"`  // a deployment or user id, for logs
	Expires   int64    `json:"x"`            // unix seconds
	Nonce     string   `json:"n"`            // tells tokens apart (rate limits)
	// Merged: whoever has it may use what the projects of the workspace share (D471): a
	// build, or a person who can deploy. Whether they share is looked up per request.
	Merged bool `json:"g,omitempty"`
	// Protected: of a build of a protected environment. Where only those write "shared"
	// (toolcache.shared_write), only this writes what other such projects read.
	Protected bool  `json:"e,omitempty"`
	Main      int64 `json:"m,omitempty"` // made in a session that came through the main instance (D388), then: unix seconds
}

// Allows reports whether the token covers tool.
func (c Claims) Allows(tool string) bool { return len(c.Tools) == 0 || slices.Contains(c.Tools, tool) }

const tokenPrefix = "ktc1."

var b64 = base64.RawURLEncoding

// Token errors. ErrExpired is told apart so the gateway can say so.
var (
	ErrToken   = errors.New("missing or invalid Kild tool cache token")
	ErrExpired = errors.New("the Kild tool cache token expired")
)

// Mint signs c with key (HMAC-SHA256). Stateless: changing the key
// (toolcache.token.key) revokes every token at once.
func Mint(key []byte, c Claims) string {
	if c.Nonce == "" {
		var n [9]byte
		_, _ = rand.Read(n[:])
		c.Nonce = b64.EncodeToString(n[:])
	}
	raw, _ := json.Marshal(c)
	body := b64.EncodeToString(raw)
	return tokenPrefix + body + "." + b64.EncodeToString(mac(key, body))
}

func mac(key []byte, body string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(tokenPrefix + body))
	return m.Sum(nil)
}

// Verify checks a token's signature and expiry (with leeway for clock skew
// between the machine that minted it and this one) and returns its claims.
func Verify(key []byte, tok string, now time.Time, leeway time.Duration) (Claims, error) {
	var c Claims
	rest, ok := strings.CutPrefix(strings.TrimSpace(tok), tokenPrefix)
	if !ok || len(key) == 0 {
		return c, ErrToken
	}
	body, sig, ok := strings.Cut(rest, ".")
	if !ok {
		return c, ErrToken
	}
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(key, body)) {
		return c, ErrToken
	}
	raw, err := b64.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Workspace == "" || c.Project == "" || len(c.Read) == 0 {
		return Claims{}, ErrToken
	}
	if now.After(time.Unix(c.Expires, 0).Add(leeway)) {
		return c, ErrExpired
	}
	return c, nil
}

// Fingerprint is a short, stable id of a token for logs and rate limits
// (never the token itself).
func Fingerprint(tok string) string {
	s := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(s[:8])
}
