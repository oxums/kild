package templates_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/templates"
)

// TestGenerate (D81): x-kild.generate makes values that agree with each
// other: a JWT signed with the generated secret, a key set and its public half.
func TestGenerate(t *testing.T) {
	src := `services:
  app:
    image: nginx
    environment:
      SECRET: ${JWT_SECRET}
      ANON: ${ANON_KEY}
      JWKS: ${JWKS_KEY}
      JWKS_PUBLIC: ${JWKS_PUBLIC_KEY}
x-kild:
  version: 1
  generate:
    - { name: JWT_SECRET, secret: 40 }
    - name: ANON_KEY
      jwt: { key: JWT_SECRET, claims: { role: anon, iss: supabase }, ttl: 87600h }
    - { name: JWKS_KEY, jwks: RS256 }
    - { name: JWKS_PUBLIC_KEY, publicOf: JWKS_KEY }
`
	tp, err := templates.Load([]byte(src), "gen")
	if err != nil {
		t.Fatal(err)
	}
	p, err := templates.Render(tp, templates.RenderInput{})
	if err != nil {
		t.Fatal(err)
	}
	v := p.Resources[0].Variables
	if len(v["SECRET"]) != 40 {
		t.Fatalf("secret: %q", v["SECRET"])
	}
	parts := strings.Split(v["ANON"], ".")
	if len(parts) != 3 {
		t.Fatalf("jwt: %q", v["ANON"])
	}
	mac := hmac.New(sha256.New, []byte(v["SECRET"]))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if base64.RawURLEncoding.EncodeToString(mac.Sum(nil)) != parts[2] {
		t.Error("jwt is not signed with the generated secret")
	}
	body, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(body, &claims); err != nil || claims["role"] != "anon" || claims["iss"] != "supabase" || claims["exp"] == nil || claims["iat"] == nil {
		t.Errorf("claims: %s (%v)", body, err)
	}
	var priv, pub struct{ Keys []map[string]string }
	if err := json.Unmarshal([]byte(v["JWKS"]), &priv); err != nil || len(priv.Keys) != 1 || priv.Keys[0]["d"] == "" || priv.Keys[0]["alg"] != "RS256" {
		t.Fatalf("jwks: %s (%v)", v["JWKS"], err)
	}
	if err := json.Unmarshal([]byte(v["JWKS_PUBLIC"]), &pub); err != nil || len(pub.Keys) != 1 || pub.Keys[0]["d"] != "" || pub.Keys[0]["n"] != priv.Keys[0]["n"] || pub.Keys[0]["kid"] != priv.Keys[0]["kid"] {
		t.Errorf("public half: %s (%v)", v["JWKS_PUBLIC"], err)
	}

	for gen, want := range map[string]string{
		"- { name: X, secret: 4 }":                                                "secret is a length from 8 to 4096",
		"- { name: X, secret: 8, jwks: RS256 }":                                   "exactly one of",
		"- { name: X, jwt: { key: NOPE } }":                                       "jwt.key must name a secret generated before it",
		"- { name: X, jwks: ES256 }":                                              "only RS256",
		"- { name: X, publicOf: Y }":                                              "publicOf must name a jwks",
		"- { name: VERSION, secret: 8 }":                                          "already an input",
		"- { name: 1X, secret: 8 }":                                               "not a valid name",
		"- { name: S, secret: 8 }\n    - { name: X, jwt: { key: S, ttl: soon } }": "write a duration",
	} {
		src := "services:\n  app: { image: nginx }\nx-kild:\n  version: 1\n  inputs: [{ name: VERSION, default: \"1\" }]\n  generate:\n    " + gen + "\n"
		if _, err := templates.Load([]byte(src), "bad"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", gen, err, want)
		}
	}
}

// TestDomainPublicPort (D82): a tcp/udp domain may ask for a fixed public
// port (WebRTC advertises it); an http one can't.
func TestDomainPublicPort(t *testing.T) {
	src := `services:
  app:
    image: nginx
    x-kild:
      domains:
        - port: 80
        - kind: udp
          port: ${PORT}
          publicPort: ${PORT}
x-kild:
  version: 1
  inputs: [{ name: PORT, type: number, default: "7882" }]
`
	tp, err := templates.Load([]byte(src), "pp")
	if err != nil {
		t.Fatal(err)
	}
	p, err := templates.Render(tp, templates.RenderInput{Values: map[string]string{"PORT": "50000"}})
	if err != nil {
		t.Fatal(err)
	}
	d := p.Resources[0].Domains
	if len(d) != 2 || d[1].Kind != "udp" || d[1].Port != 50000 || d[1].PublicPort != 50000 || d[0].PublicPort != 0 {
		t.Errorf("domains: %+v", d)
	}
	bad := strings.Replace(src, "        - port: 80\n", "        - { port: 80, publicPort: 8080 }\n", 1)
	if err := loadAndRender(bad); err == nil || !strings.Contains(err.Error(), "only tcp and udp ports have one") {
		t.Errorf("http publicPort: %v", err)
	}
}

// loadAndRender is the first error of loading or rendering src with its defaults.
func loadAndRender(src string) error {
	tp, err := templates.Load([]byte(src), "x")
	if err != nil {
		return err
	}
	_, err = templates.Render(tp, templates.RenderInput{})
	return err
}
