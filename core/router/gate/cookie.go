package gate

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// Signed cookies (D197): clearance after a challenge, and later the access
// session and share-link pass, all through this one helper. A value is
//
//	base64url(payload) "." expiry (unix seconds) "." key id "." base64url(HMAC-SHA256)
//
// where the MAC covers the key id, the expiry and the payload. Keys are per
// project (sealed in the core, sent to routers inside gate_json); a router
// accepts every key it was given, so during a rotation cookies signed with
// the previous key stay valid until they expire. The compare is constant time
// (hmac.Equal). Designed after Cloudflare Access's signed CF_Authorization
// cookie, checked at the edge without asking the origin
// (https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/authorization-cookie/validating-json/).

// Key is one signing key.
type Key struct {
	ID     string `json:"id"`
	Secret []byte `json:"secret"` // base64 in JSON
}

// NewKey makes a random 32-byte key.
func NewKey(id string) Key {
	k := Key{ID: id, Secret: make([]byte, 32)}
	_, _ = rand.Read(k.Secret)
	return k
}

func mac(k Key, exp, payload string) string {
	m := hmac.New(sha256.New, k.Secret)
	m.Write([]byte(k.ID + "." + exp + "." + payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Sign signs payload with k until exp.
func Sign(k Key, payload string, exp time.Time) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(payload))
	e := strconv.FormatInt(exp.Unix(), 10)
	return p + "." + e + "." + k.ID + "." + mac(k, e, p)
}

// Verify returns the payload of a value signed by one of keys and not
// expired at now, and the key that signed it.
func Verify(keys []Key, v string, now time.Time) (string, Key, bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 4 {
		return "", Key{}, false
	}
	p, e, id, sig := parts[0], parts[1], parts[2], parts[3]
	exp, err := strconv.ParseInt(e, 10, 64)
	if err != nil || now.Unix() >= exp {
		return "", Key{}, false
	}
	for _, k := range keys {
		if k.ID == id && len(k.Secret) > 0 && hmac.Equal([]byte(mac(k, e, p)), []byte(sig)) {
			raw, err := base64.RawURLEncoding.DecodeString(p)
			if err != nil {
				return "", Key{}, false
			}
			return string(raw), k, true
		}
	}
	return "", Key{}, false
}

// AddressTag is a short, keyed digest of a client address for a cookie
// payload: it binds a cookie to the address without writing the address
// into the browser.
func AddressTag(k Key, ip string) string {
	m := hmac.New(sha256.New, k.Secret)
	m.Write([]byte("addr." + ip))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:12])
}
