package tmpl

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/internal/state"
)

// certs gives every TLS host certificate files the router reads:
//   - provided: the uploaded certificate;
//   - auto: ACME (HTTP-01, answered by the decision service behind the
//     router's port 80) through CertMagic, the library Caddy uses, with a
//     self-signed stand-in until the real one arrives so the router can start;
//   - self-signed for internal names, wildcards and the "self-signed" mode.
type certs struct {
	dir      string
	log      *slog.Logger
	changed  func() // a certificate file changed: render and reload
	internal []string

	mu     sync.Mutex
	mode   string // "acme" | "self-signed"
	magic  *certmagic.Config
	issuer *certmagic.ACMEIssuer
	ready  map[string]string // host → "" when its real certificate is in place, else why not
	ca     string
	email  string
}

func newCerts(dir string, log *slog.Logger, changed func()) *certs {
	return &certs{dir: dir, log: log, changed: changed, ready: map[string]string{}}
}

// configure sets the mode; a new CA or e-mail makes a new ACME client.
func (c *certs) configure(mode, ca, email string, internal []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mode, c.internal = mode, internal
	if mode != "acme" || c.magic != nil && c.ca == ca && c.email == email {
		return
	}
	c.ca, c.email = ca, email
	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil }})
	cfg = certmagic.New(cache, certmagic.Config{Storage: &certmagic.FileStorage{Path: filepath.Join(c.dir, "acme")},
		OnEvent: func(_ context.Context, event string, data map[string]any) error {
			if event == "cert_obtained" {
				if host, _ := data["identifier"].(string); host != "" {
					go c.load(host)
				}
			}
			return nil
		}})
	c.issuer = certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: ca, Email: email, Agreed: true, DisableTLSALPNChallenge: true})
	cfg.Issuers = []certmagic.Issuer{c.issuer}
	c.magic = cfg
}

// HandleChallenge answers ACME HTTP-01 challenges the router forwards.
func (c *certs) HandleChallenge(w http.ResponseWriter, r *http.Request) bool {
	c.mu.Lock()
	iss := c.issuer
	c.mu.Unlock()
	return iss != nil && iss.HandleHTTPChallenge(w, r)
}

func safe(host string) string { return strings.ReplaceAll(strings.ToLower(host), "*", "_wildcard") }

func (c *certs) isInternal(host string) bool {
	for _, s := range c.internal {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// files returns the certificate and key files for host on rt, writing them first.
func (c *certs) files(rt *ingressv1.HttpRoute, host string) (string, string) {
	if t := rt.GetTls(); t.GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED {
		name := safe(ident("p_", rt.Id))
		crt, key := filepath.Join(c.dir, name+".crt"), filepath.Join(c.dir, name+".key")
		_ = writeIfChanged(crt, []byte(t.CertificatePem))
		_ = writeIfChanged(key, []byte(t.PrivateKeyPem))
		c.setReady(host, "")
		return crt, key
	}
	crt, key := filepath.Join(c.dir, safe(host)+".crt"), filepath.Join(c.dir, safe(host)+".key")
	if _, err := os.Stat(crt); err != nil {
		if err := selfSigned(host, crt, key); err != nil {
			c.log.Warn("could not write a stand-in certificate", "host", host, "err", err)
		}
	}
	c.mu.Lock()
	mode := c.mode
	c.mu.Unlock()
	switch {
	case mode != "acme" || c.isInternal(host):
		c.setReady(host, "")
	case strings.HasPrefix(host, "*."):
		c.setReady(host, "a wildcard certificate needs ACME DNS-01, which this router does not do yet: list the names one by one, upload a certificate, or put a tunnel (n/cf) in front")
	default:
		c.manage(host)
	}
	return crt, key
}

func (c *certs) setReady(host, why string) {
	c.mu.Lock()
	c.ready[host] = why
	c.mu.Unlock()
}

// Ready says whether host has its real certificate, and if not, why.
func (c *certs) Ready(host string) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	why, ok := c.ready[host]
	if !ok {
		return false, "issuing the certificate"
	}
	return why == "", why
}

func (c *certs) manage(host string) {
	c.mu.Lock()
	if _, known := c.ready[host]; known {
		c.mu.Unlock()
		return
	}
	c.ready[host] = "issuing the certificate (ACME HTTP-01: the name must point at this host and port 80 must be reachable)"
	magic := c.magic
	c.mu.Unlock()
	if c.load(host) {
		return
	}
	if err := magic.ManageAsync(context.Background(), []string{host}); err != nil {
		c.setReady(host, "certificate: "+err.Error())
	}
}

// load copies host's certificate from ACME storage to the router's files.
func (c *certs) load(host string) bool {
	c.mu.Lock()
	magic, iss := c.magic, c.issuer
	c.mu.Unlock()
	if magic == nil {
		return false
	}
	ctx := context.Background()
	crt, err1 := magic.Storage.Load(ctx, certmagic.StorageKeys.SiteCert(iss.IssuerKey(), host))
	key, err2 := magic.Storage.Load(ctx, certmagic.StorageKeys.SitePrivateKey(iss.IssuerKey(), host))
	if err1 != nil || err2 != nil {
		return false
	}
	a := writeIfChanged(filepath.Join(c.dir, safe(host)+".key"), key)
	b := writeIfChanged(filepath.Join(c.dir, safe(host)+".crt"), crt)
	c.setReady(host, "")
	if (a || b) && c.changed != nil {
		c.changed()
	}
	return true
}

// writeIfChanged writes data atomically when it differs; it reports a change.
func writeIfChanged(path string, data []byte) bool {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return false
	}
	return state.Rename(tmp, path) == nil
}

func selfSigned(host, crtPath, keyPath string) error {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host, Organization: []string{"Kild (stand-in)"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), DNSNames: []string{host},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		return err
	}
	kd, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return err
	}
	writeIfChanged(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	writeIfChanged(crtPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return nil
}
