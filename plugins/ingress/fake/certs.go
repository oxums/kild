package fake

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"time"

	"connectrpc.com/connect"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Certificates between machines (D356), pretended: a host whose certificate
// "was issued" is exported with a real self-signed one, renewed when a third of
// certHours is left, so the core's side can be tested with what it will parse.
// What the core sent (failover, challenge_upstream, certificates) is in the
// saved snapshot, routes.json in the state directory.

// fromCore reports whether rt's certificates are the core's to send.
func fromCore(s *ingressv1.RouteSnapshot, rt *ingressv1.HttpRoute) bool {
	t := rt.GetTls()
	return t.GetMode() != ingressv1.TlsMode_TLS_MODE_OFF &&
		(s.GetChallengeUpstream() != "" || t.GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED && t.GetCertificatePem() == "" && t.GetCertificateRef() == "")
}

func sent(s *ingressv1.RouteSnapshot, host string) bool {
	for _, c := range s.GetCertificates() {
		if rules.Covers(c.Hosts, host) && c.CertificatePem != "" && c.PrivateKeyPem != "" {
			return true
		}
	}
	return false
}

func (r *router) ExportCertificates(_ context.Context, req *connect.Request[ingressv1.ExportCertificatesRequest]) (*connect.Response[ingressv1.ExportCertificatesResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	ready := map[string]*ingressv1.TlsPolicy{} // host → its route's policy
	for i, st := range r.statuses(now) {
		if i < len(r.snapshot.HttpRoutes) && st.CertificateReady && !fromCore(r.snapshot, r.snapshot.HttpRoutes[i]) {
			for _, h := range r.snapshot.HttpRoutes[i].Hosts {
				ready[strings.ToLower(h)] = r.snapshot.HttpRoutes[i].GetTls()
			}
		}
	}
	res := &ingressv1.ExportCertificatesResponse{}
	seen := map[string]bool{}
	for _, h := range req.Msg.Hosts {
		h = strings.ToLower(h)
		t, ok := ready[h]
		if !ok {
			continue
		}
		c := &ingressv1.HostCertificate{Hosts: []string{h}, CertificatePem: t.GetCertificatePem(), PrivateKeyPem: t.GetPrivateKeyPem()}
		if c.CertificatePem == "" {
			life := time.Duration(max(r.cfg.Get().CertHours, 0.001) * float64(time.Hour))
			if c = r.issued[h]; c == nil || now.Add(life/3).UnixMilli() > c.NotAfterMs {
				var err error
				if c, err = selfSigned(h, now, life); err != nil {
					return nil, connect.NewError(connect.CodeInternal, err)
				}
				r.issued[h] = c
			}
		}
		if !seen[c.CertificatePem] {
			seen[c.CertificatePem] = true
			res.Certificates = append(res.Certificates, c)
		}
	}
	return connect.NewResponse(res), nil
}

func selfSigned(host string, now time.Time, life time.Duration) (*ingressv1.HostCertificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "Kild fake router"}, DNSNames: []string{host},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(life).Truncate(time.Second), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	kd, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &ingressv1.HostCertificate{Hosts: []string{host}, NotAfterMs: tpl.NotAfter.UnixMilli(),
		CertificatePem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		PrivateKeyPem:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))}, nil
}
