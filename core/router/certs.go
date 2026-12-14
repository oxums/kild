package router

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Uploaded certificates (bring your own certificate). Checks follow what
// Cloudflare and Fly.io run on a custom certificate upload
// (https://developers.cloudflare.com/ssl/edge-certificates/custom-certificates/troubleshooting,
// https://fly.io/docs/networking/custom-domain-api/): PEM full chain leaf
// first, the key matches the leaf, the chain links up, not expired, names in
// the SANs. As on Fly.io, an uploaded certificate is preferred for the hosts it
// covers and automatic issuance is the fallback once it is deleted.

// CertInfo is what Kild shows about a certificate.
type CertInfo struct {
	Hosts       []string  `json:"hosts" doc:"The names it covers (SANs), wildcards included."`
	Subject     string    `json:"subject"`
	Issuer      string    `json:"issuer"`
	NotBefore   time.Time `json:"notBefore"`
	NotAfter    time.Time `json:"notAfter"`
	Fingerprint string    `json:"fingerprint" doc:"SHA-256 of the leaf, hex."`
	KeyType     string    `json:"keyType"`
	SelfSigned  bool      `json:"selfSigned"`
	Trusted     bool      `json:"trusted" doc:"Browsers would trust it (verified against this server's system roots)."`
	ChainLength int       `json:"chainLength"`
}

// ParseBundle validates a certificate chain and key in PEM. hosts, when
// given, must all be covered. Problems a user can live with (not publicly
// trusted, root included in the chain) come back as warnings.
func ParseBundle(certPEM, keyPEM string, hosts []string, now time.Time) (*CertInfo, []string, error) {
	var chain []*x509.Certificate
	rest := []byte(strings.TrimSpace(certPEM))
	for len(rest) > 0 {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return nil, nil, fmt.Errorf("the certificate field holds a %q block; paste only CERTIFICATE blocks there (the key goes in the key field)", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("certificate %d of the chain cannot be read (%v); export it again as PEM", len(chain)+1, err)
		}
		chain = append(chain, c)
	}
	if len(chain) == 0 {
		return nil, nil, errors.New("no certificate found: paste the PEM text starting with -----BEGIN CERTIFICATE-----, your certificate first, then its intermediates (the full chain)")
	}
	kb, _ := pem.Decode([]byte(strings.TrimSpace(keyPEM)))
	switch {
	case kb == nil:
		return nil, nil, errors.New("no private key found: paste the PEM text starting with -----BEGIN PRIVATE KEY----- (or RSA/EC PRIVATE KEY)")
	case strings.Contains(kb.Type, "ENCRYPTED") || kb.Headers["Proc-Type"] != "":
		return nil, nil, errors.New("the private key is encrypted; decrypt it first, e.g. openssl pkey -in key.pem -out plain.pem")
	case !strings.HasSuffix(kb.Type, "PRIVATE KEY"):
		return nil, nil, fmt.Errorf("the key field holds a %q block, not a private key", kb.Type)
	}
	leaf := chain[0]
	if leaf.IsCA && len(chain) > 1 && !chain[len(chain)-1].IsCA {
		return nil, nil, errors.New("the chain starts with a CA certificate; put your own certificate first, then the intermediates")
	}
	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		return nil, nil, fmt.Errorf("the private key does not belong to the certificate (%v); upload the key the certificate was issued for", err)
	}
	var warns []string
	for i := 0; i+1 < len(chain); i++ {
		if err := chain[i].CheckSignatureFrom(chain[i+1]); err != nil {
			return nil, nil, fmt.Errorf("certificate %d is not signed by certificate %d: the chain is out of order or has the wrong intermediate. Order it leaf first, then each issuer", i+1, i+2)
		}
	}
	if n := len(chain); n > 1 && chain[n-1].CheckSignatureFrom(chain[n-1]) == nil {
		warns = append(warns, "the chain includes the root certificate; that works, but clients already have it, so you can leave it out")
	}
	switch {
	case now.After(leaf.NotAfter):
		return nil, nil, fmt.Errorf("the certificate expired on %s; renew it with its issuer and upload the new one", leaf.NotAfter.Format(time.DateOnly))
	case now.Before(leaf.NotBefore):
		warns = append(warns, fmt.Sprintf("the certificate is valid only from %s; until then clients will reject it", leaf.NotBefore.Format(time.RFC3339)))
	}
	if len(leaf.DNSNames) == 0 {
		return nil, nil, errors.New("the certificate names no hosts in Subject Alternative Names, which browsers require; reissue it with the domain names as SANs")
	}
	for _, h := range hosts {
		if !Covers(leaf.DNSNames, h) {
			return nil, nil, fmt.Errorf("the certificate does not cover %s (it covers %s); reissue it with that name or use it for other domains", h, strings.Join(leaf.DNSNames, ", "))
		}
	}
	kt, err := keyType(leaf.PublicKey)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(leaf.Raw)
	info := &CertInfo{Hosts: leaf.DNSNames, Subject: leaf.Subject.String(), Issuer: leaf.Issuer.String(), NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter,
		Fingerprint: hex.EncodeToString(sum[:]), KeyType: kt, SelfSigned: selfSigned(leaf), ChainLength: len(chain)}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Intermediates: inter, CurrentTime: now}); err == nil {
		info.Trusted = true
	} else {
		warns = append(warns, "browsers will not trust this certificate ("+err.Error()+"). That is expected for a Cloudflare origin certificate behind the Cloudflare proxy; otherwise add the missing intermediates")
	}
	return info, warns, nil
}

func keyType(k any) (string, error) {
	switch k := k.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return "", fmt.Errorf("the RSA key has %d bits; use at least 2048", k.N.BitLen())
		}
		return fmt.Sprintf("RSA %d", k.N.BitLen()), nil
	case *ecdsa.PublicKey:
		return "ECDSA " + k.Curve.Params().Name, nil
	case ed25519.PublicKey:
		return "Ed25519", nil
	}
	return "", errors.New("unsupported key type; use RSA (2048+), ECDSA or Ed25519")
}

// selfSigned: issued by itself. CheckSignatureFrom would also demand CA:TRUE,
// which many self-signed server certificates lack.
func selfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil
}

// Covers reports whether a certificate's names cover host (a wildcard covers
// exactly one label).
func Covers(names []string, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, n := range names {
		n = strings.ToLower(n)
		if n == host {
			return true
		}
		if strings.HasPrefix(n, "*.") && !strings.HasPrefix(host, "*.") {
			if _, rest, ok := strings.Cut(host, "."); ok && rest == n[2:] {
				return true
			}
		}
	}
	return false
}

// NewCSR makes a key and a certificate signing request for hosts. The key
// type is "ecdsa" (P-256, default) or "rsa" (2048).
func NewCSR(hosts []string, kind string) (keyPEM, csrPEM string, err error) {
	if len(hosts) == 0 {
		return "", "", errors.New("name at least one host for the request")
	}
	var key crypto.Signer
	switch kind {
	case "", "ecdsa":
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "rsa":
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	default:
		return "", "", fmt.Errorf("key type %q: use ecdsa or rsa", kind)
	}
	if err != nil {
		return "", "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: hosts[0]}, DNSNames: hosts}, key)
	if err != nil {
		return "", "", fmt.Errorf("create the signing request: %w", err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), nil
}
