package link

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// A join token is kjn1_<SHA-256 of the root certificate>_<token id>_<secret>.
// The hash comes first in the exchange too: the node compares it with the root
// the server shows before it sends the secret, the order k3s uses
// (docs.k3s.io/cli/token), so nobody in between ever sees a usable secret.
const (
	tokenPrefix = "kjn1_"
	hashLen     = 2 * sha256.Size
	idLen       = 26 // a ULID, as domain.NewID makes after the prefix
	secretLen   = 64 // 32 random bytes as hex
	tokenLen    = len(tokenPrefix) + hashLen + 1 + idLen + 1 + secretLen
)

// Token is a parsed join token.
type Token struct {
	RootHash string // hex SHA-256 of the root certificate's DER
	ID       string
	Secret   string
}

func (t Token) String() string { return tokenPrefix + t.RootHash + "_" + t.ID + "_" + t.Secret }

// Hash is the hex SHA-256 of b: how a root certificate is pinned and a secret stored.
func Hash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// ParseToken reads a join token. Every part is required and has a fixed length,
// so a token that lost its end or its hash is refused here, never trusted with
// less checking (k3s falls back to an unpinned connection for a short token).
func ParseToken(s string) (Token, error) {
	s = strings.TrimSpace(s)
	again := "Copy the whole command again from Settings, Nodes, Add a node, or make a new one on the server with: kild nodes add"
	if !strings.HasPrefix(s, tokenPrefix) {
		return Token{}, fmt.Errorf("this is not a Kild join token: one starts with %s. %s", tokenPrefix, again)
	}
	if len(s) != tokenLen {
		what := "was cut short"
		if len(s) > tokenLen {
			what = "has extra characters"
		}
		return Token{}, fmt.Errorf("the join token %s: it has %d characters instead of %d. %s", what, len(s), tokenLen, again)
	}
	p := strings.Split(s[len(tokenPrefix):], "_")
	if len(p) != 3 || !isHex(p[0], hashLen) || !isID(p[1]) || !isHex(p[2], secretLen) {
		return Token{}, fmt.Errorf("the join token is damaged: a character changed while copying. %s", again)
	}
	return Token{RootHash: p[0], ID: p[1], Secret: p[2]}, nil
}

func isHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}

func isID(s string) bool {
	return len(s) == idLen && strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyz") == ""
}
