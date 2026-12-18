package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// TestLocalCA: the local CA's root downloads without sign-in once a router
// has one; before that the answer is a 404 that says why and what to do.
func TestLocalCA(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	anon := h.client()
	if p := anon.fails(http.StatusNotFound, "no_local_ca", http.MethodGet, "/v1/ingress/local-ca.crt", nil); !strings.Contains(p.Detail, "n/caddy") {
		t.Errorf("404 without the fix: %q", p.Detail)
	}

	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Local CA"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	root := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	cfg, _ := json.Marshal(map[string]any{"certSeconds": 0, "accessLogsPerMinute": 0, "localCaPem": root, "privateSuffixes": []string{".localhost"}})
	ctx := store.WithActor(context.Background(), "system")
	snap, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "n/fake", Name: "router", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.SetDefaultComponentInstance(ctx, "n", snap.ID); err != nil {
		t.Fatal(err)
	}

	var res *http.Response
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		res = anon.do(http.MethodGet, "/v1/ingress/local-ca.crt", nil, nil)
		if res.StatusCode == http.StatusOK || time.Now().After(end) {
			break
		}
	}
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != root || !strings.Contains(res.Header.Get("Content-Disposition"), "kild-local-ca.crt") {
		t.Fatalf("download: %d %q %v", res.StatusCode, body, res.Header)
	}
	var v struct {
		Available        bool     `json:"available"`
		CertificateURL   string   `json:"certificateUrl"`
		InternalSuffixes []string `json:"internalSuffixes"`
		SHA256           string   `json:"sha256"`
	}
	owner.ok(http.MethodGet, "/v1/ingress/local-ca", nil, &v)
	if !v.Available || v.CertificateURL != "/v1/ingress/local-ca.crt" || len(v.InternalSuffixes) != 1 || len(v.SHA256) != 95 {
		t.Errorf("local CA view %+v", v)
	}
	anon.fails(http.StatusUnauthorized, "", http.MethodGet, "/v1/ingress/local-ca", nil)
}
