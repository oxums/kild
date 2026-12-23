package pgha

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"
)

// Every shape of a group has an authority of its own. Voters, members and
// proxies believe only certificates it signed, so a member of an older shape,
// or of another group, is a stranger to them.

const (
	caLife   = 20 * 365 * 24 * time.Hour
	backdate = 5 * time.Minute // a small clock difference between two machines never matters
)

func serial() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)) }

func newAuthority(name string, now time.Time) (cert, key []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	n, err := serial()
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: "Kild group " + name}, NotBefore: now.Add(-backdate), NotAfter: now.Add(caLife),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(k)
	return pemOf("CERTIFICATE", der), pemOf("PRIVATE KEY", pk), err
}

func pemOf(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}

// leaf signs a certificate for a part: it is a server to the others and a client of them.
func (k *keys) leaf(name string, now time.Time, life time.Duration) (cert, key []byte, err error) {
	ca, err := tls.X509KeyPair(k.CA, k.CAKey)
	if err != nil {
		return nil, nil, fmt.Errorf("read the group's authority: %w", err)
	}
	root, err := x509.ParseCertificate(ca.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	pk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	n, err := serial()
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-backdate), NotAfter: now.Add(life),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames: []string{host(name), name, "localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, root, &pk.PublicKey, ca.PrivateKey)
	if err != nil {
		return nil, nil, err
	}
	raw, err := x509.MarshalPKCS8PrivateKey(pk)
	return pemOf("CERTIFICATE", der), pemOf("PRIVATE KEY", raw), err
}

// client is how Kild itself talks to member name. The certificate is made for
// the moment and written nowhere.
func (k *keys) client(name string, now time.Time) (*tls.Config, error) {
	c, key, err := k.leaf("kild", now, time.Hour)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(c, key)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(k.CA) {
		return nil, errors.New("the group's authority can't be read")
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: roots, ServerName: host(name), MinVersion: tls.VersionTLS12}, nil
}

// renewAt is when certificates that end at until are made again.
func renewAt(until time.Time, life time.Duration) time.Time { return until.Add(-life / 3) }

// certWarning is how long before the end people are told that a renewal did not work.
const certWarning = 7 * 24 * time.Hour
