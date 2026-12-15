package templates

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"time"
)

// Generated is one value of x-kild.generate (D81): made once when the template
// is rendered, before interpolation, and used as ${NAME} like an input. It is
// for values that must agree with each other, which ${{ secret() }} (one value
// at a time) can't make: a JWT signed with a generated secret (Supabase's anon
// and service keys), an RSA key set and its public half (LobeHub's JWKS_KEY).
// Exactly one of Secret, JWT, JWKS or PublicOf is set.
type Generated struct {
	Name string `yaml:"name" json:"name"`
	// Secret is a random string of this many characters from Alphabet (default letters and digits).
	Secret   int    `yaml:"secret" json:"secret,omitempty"`
	Alphabet string `yaml:"alphabet" json:"alphabet,omitempty"`
	// JWT is an HS256 token signed with an earlier generated value.
	JWT *GeneratedJWT `yaml:"jwt" json:"jwt,omitempty"`
	// JWKS "RS256" is a JSON Web Key Set holding one new RSA private key.
	JWKS string `yaml:"jwks" json:"jwks,omitempty"`
	// PublicOf is the public half of an earlier jwks value.
	PublicOf string `yaml:"publicOf" json:"publicOf,omitempty"`
}

// GeneratedJWT is an HS256 token: Claims plus iat (now) and, with TTL, exp.
type GeneratedJWT struct {
	Key    string         `yaml:"key" json:"key"`
	Claims map[string]any `yaml:"claims" json:"claims,omitempty"`
	TTL    string         `yaml:"ttl" json:"ttl,omitempty"`
}

// checkGenerate refuses a generate list that can't work, naming the entry.
func checkGenerate(gs []Generated, inputs []Input) error {
	seen := map[string]string{} // name → kind
	for _, in := range inputs {
		seen[in.Name] = "input"
	}
	for i, g := range gs {
		at := fmt.Sprintf("x-kild.generate[%d]", i)
		if !validName(g.Name) {
			return fmt.Errorf("%s: %q is not a valid name (letters, digits and _)", at, g.Name)
		}
		if seen[g.Name] != "" {
			return fmt.Errorf("%s: %s is already an %s; give it another name", at, g.Name, seen[g.Name])
		}
		n := 0
		for _, set := range []bool{g.Secret != 0, g.JWT != nil, g.JWKS != "", g.PublicOf != ""} {
			if set {
				n++
			}
		}
		if n != 1 {
			return fmt.Errorf("%s (%s): give exactly one of secret, jwt, jwks or publicOf", at, g.Name)
		}
		kind := "secret"
		switch {
		case g.Secret != 0:
			if g.Secret < 8 || g.Secret > 4096 {
				return fmt.Errorf("%s (%s): secret is a length from 8 to 4096", at, g.Name)
			}
			if g.Alphabet != "" && len([]rune(g.Alphabet)) < 2 {
				return fmt.Errorf("%s (%s): the alphabet needs at least 2 characters", at, g.Name)
			}
		case g.JWT != nil:
			kind = "jwt"
			if seen[g.JWT.Key] != "secret" {
				return fmt.Errorf("%s (%s): jwt.key must name a secret generated before it, not %q", at, g.Name, g.JWT.Key)
			}
			if g.JWT.TTL != "" {
				if d, err := time.ParseDuration(g.JWT.TTL); err != nil || d <= 0 {
					return fmt.Errorf("%s (%s): jwt.ttl %q: write a duration like 87600h", at, g.Name, g.JWT.TTL)
				}
			}
		case g.JWKS != "":
			kind = "jwks"
			if g.JWKS != "RS256" {
				return fmt.Errorf("%s (%s): jwks %q: only RS256 is supported", at, g.Name, g.JWKS)
			}
		default:
			kind = "public"
			if seen[g.PublicOf] != "jwks" {
				return fmt.Errorf("%s (%s): publicOf must name a jwks generated before it, not %q", at, g.Name, g.PublicOf)
			}
		}
		seen[g.Name] = kind
	}
	return nil
}

// generate makes every value, in order (each may use the ones before it).
func generate(gs []Generated) (map[string]string, error) {
	out := make(map[string]string, len(gs))
	keys := map[string]*rsa.PrivateKey{}
	for _, g := range gs {
		switch {
		case g.Secret != 0:
			alpha := []rune(g.Alphabet)
			if len(alpha) == 0 {
				alpha = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
			}
			s := make([]rune, g.Secret)
			for i := range s {
				n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alpha))))
				if err != nil {
					return nil, err
				}
				s[i] = alpha[n.Int64()]
			}
			out[g.Name] = string(s)
		case g.JWT != nil:
			claims := map[string]any{"iat": time.Now().Unix()}
			for k, v := range g.JWT.Claims {
				claims[k] = v
			}
			if g.JWT.TTL != "" {
				d, _ := time.ParseDuration(g.JWT.TTL) // checked by checkGenerate
				claims["exp"] = time.Now().Add(d).Unix()
			}
			payload, err := json.Marshal(claims)
			if err != nil {
				return nil, fmt.Errorf("x-kild.generate %s: %w", g.Name, err)
			}
			out[g.Name] = signHS256(out[g.JWT.Key], string(payload)) // dokploy.go
		case g.JWKS != "":
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				return nil, err
			}
			keys[g.Name] = k
			out[g.Name] = jwks(k, true)
		default:
			out[g.Name] = jwks(keys[g.PublicOf], false)
		}
	}
	return out, nil
}

var b64 = base64.RawURLEncoding

// jwks is RFC 7517's key set for k: the private key's fields too when private.
func jwks(k *rsa.PrivateKey, private bool) string {
	n := func(i *big.Int) string { return b64.EncodeToString(i.Bytes()) }
	pub := k.PublicKey
	sum := sha256.Sum256(pub.N.Bytes())
	key := map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": b64.EncodeToString(sum[:8]),
		"n": n(pub.N), "e": n(big.NewInt(int64(pub.E)))}
	if private {
		k.Precompute()
		key["d"], key["p"], key["q"] = n(k.D), n(k.Primes[0]), n(k.Primes[1])
		key["dp"], key["dq"], key["qi"] = n(k.Precomputed.Dp), n(k.Precomputed.Dq), n(k.Precomputed.Qinv)
	}
	b, _ := json.Marshal(map[string]any{"keys": []any{key}})
	return string(b)
}
