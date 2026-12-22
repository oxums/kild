package nodes

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// backdate is how long before now certificates start, so a small clock
// difference between two machines never matters.
const backdate = 5 * time.Minute

// authority is the installation's own certificate authority: one root, made
// when the first node is added. Its key is sealed with the master key and lives
// in the database, so a rotated master key or a restored installation keeps it
// and nodes reconnect without joining again.
type authority struct {
	root *x509.Certificate
	key  *ecdsa.PrivateKey

	mu     sync.Mutex
	server *tls.Certificate // what the listener shows; memory only, renewed as it ages
}

type authorityDoc struct {
	Root []byte `json:"root"` // DER
	Key  string `json:"key"`  // PKCS #8, sealed for the instance
}

const authorityID = "root"

func authorityAD(root []byte) string { return "cluster-authority:" + link.Hash(root) }

// loadAuthority reads the authority; nil when no node was ever added.
func loadAuthority(ctx context.Context, st store.Store) (*authority, error) {
	r, err := st.GetRecord(ctx, kindAuthority, authorityID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d authorityDoc
	if err := json.Unmarshal(r.Data, &d); err != nil {
		return nil, fmt.Errorf("read the cluster authority: %w", err)
	}
	root, err := x509.ParseCertificate(d.Root)
	if err != nil {
		return nil, fmt.Errorf("read the cluster authority's certificate: %w", err)
	}
	b, err := st.Sealer().Open(ctx, st, authorityAD(d.Root), d.Key)
	if err != nil {
		return nil, fmt.Errorf("open the cluster authority's key with the master key: %w. Restore the master key this database was written with (kild import, or the recovery key)", err)
	}
	k, err := x509.ParsePKCS8PrivateKey(b)
	if err != nil {
		return nil, fmt.Errorf("read the cluster authority's key: %w", err)
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || !key.PublicKey.Equal(root.PublicKey) {
		return nil, errors.New("the cluster authority's key does not belong to its certificate. Restore the database from a backup")
	}
	return &authority{root: root, key: key}, nil
}

// createAuthority makes and saves the root, unless one that still works is
// there: every node trusts that one alone.
func createAuthority(ctx context.Context, st store.Store, now time.Time, life time.Duration) (*authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := newSerial(now, nil)
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "Kild cluster authority"},
		NotBefore: now.AddDate(-1, 0, 0), // nodes trust it by its hash; made while this clock was ahead, it must work once the clock is right
		NotAfter:  now.Add(life),
		KeyUsage:  x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	sealed, err := st.Sealer().Seal(ctx, st, secrets.Instance, authorityAD(der), pk)
	if err != nil {
		return nil, fmt.Errorf("seal the cluster authority's key: %w", err)
	}
	data, _ := json.Marshal(authorityDoc{Root: der, Key: sealed})
	if r, err := st.GetRecord(ctx, kindAuthority, authorityID); err == nil {
		var d authorityDoc
		if err := json.Unmarshal(r.Data, &d); err != nil {
			return nil, fmt.Errorf("a cluster authority exists and is unreadable, so no new one is made: %w", err)
		}
		if old, err := x509.ParseCertificate(d.Root); err != nil || now.Before(old.NotAfter) {
			return nil, errors.New("a cluster authority exists that this Kild did not load. Restart Kild")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err := st.PutRecord(ctx, &store.Record{Kind: kindAuthority, ID: authorityID, Scope: "instance", Data: data}); err != nil {
		return nil, err
	}
	root, err := x509.ParseCertificate(der)
	return &authority{root: root, key: key}, err
}

// newSerial is the time in the high 64 bits and randomness in the low: a later
// certificate always has the higher number, which is how an old copy of a
// node's certificate (a cloned disk, a restored backup) is told from the
// current one without a list of revoked ones. floor is the node's current serial.
func newSerial(now time.Time, floor *big.Int) (*big.Int, error) {
	var b [16]byte
	if _, err := rand.Read(b[8:]); err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint64(b[:8], uint64(now.UnixNano())) //nolint:gosec // after 1970
	s := new(big.Int).SetBytes(b[:])
	if floor != nil && s.Cmp(floor) <= 0 { // the server's clock went back
		s.Add(floor, big.NewInt(1))
	}
	return s, nil
}

// nodeURI is the name in a node's certificate.
func nodeURI(id string) *url.URL { return &url.URL{Scheme: "kild", Host: "node", Path: "/" + id} }

// maxRequest is far above a P-256 signing request's 200 bytes.
const maxRequest = 1 << 10

// readRequest reads a signing request. The kind of key is checked before the
// signature: checking one by a huge RSA key takes seconds.
func readRequest(der []byte) (*x509.CertificateRequest, error) {
	if len(der) > maxRequest {
		return nil, errors.New("the signing request is too large")
	}
	req, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, fmt.Errorf("the signing request is unreadable: %w", err)
	}
	if k, ok := req.PublicKey.(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P256() {
		return nil, errors.New("the signing request needs an ECDSA P-256 key")
	}
	if err := req.CheckSignature(); err != nil {
		return nil, fmt.Errorf("the signing request is not signed by its own key: %w", err)
	}
	return req, nil
}

// issueNode signs a certificate for a node. Only the public key of its request
// is used: name, use and dates are the server's to decide.
func (a *authority) issueNode(id string, req *x509.CertificateRequest, floor *big.Int, now time.Time, life time.Duration) ([]byte, *big.Int, error) {
	serial, err := newSerial(now, floor)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: id}, URIs: []*url.URL{nodeURI(id)},
		NotBefore: now.Add(-backdate), NotAfter: earliest(now.Add(life), a.root.NotAfter),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true,
	}, a.root, req.PublicKey, a.key)
	return der, serial, err
}

// serverCertificate is what the listener shows, with the root behind it so a
// joining node can compare its hash.
func (a *authority) serverCertificate(now time.Time, life time.Duration) (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.server; c != nil && now.Before(c.Leaf.NotBefore.Add(c.Leaf.NotAfter.Sub(c.Leaf.NotBefore)/2)) && !now.Before(c.Leaf.NotBefore) {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := newSerial(now, nil)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: link.ServerName}, DNSNames: []string{link.ServerName},
		NotBefore: now.Add(-backdate), NotAfter: earliest(now.Add(life), a.root.NotAfter),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}, a.root, &key.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	a.server = &tls.Certificate{Certificate: [][]byte{der, a.root.Raw}, PrivateKey: key, Leaf: leaf}
	return a.server, nil
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// identify reads which node a client certificate names. The handshake proved
// that the caller holds its key; the chain, the use and the name are checked
// here. expired is how long ago it ran out, 0 while it is valid.
func (a *authority) identify(certs []*x509.Certificate, now time.Time) (id string, serial *big.Int, expired time.Duration, err error) {
	if len(certs) == 0 {
		return "", nil, 0, errors.New("no node certificate was shown")
	}
	leaf := certs[0]
	roots := x509.NewCertPool()
	roots.AddCert(a.root)
	at := now
	if now.After(leaf.NotAfter) {
		expired, at = now.Sub(leaf.NotAfter), leaf.NotAfter
	} else if now.Before(leaf.NotBefore) { // this server's clock went back; its number says which certificate counts, not its dates
		at = leaf.NotBefore
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return "", nil, 0, fmt.Errorf("the certificate was not issued by this server's authority: %w", err)
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].Scheme != "kild" || leaf.URIs[0].Host != "node" {
		return "", nil, 0, errors.New("the certificate names no node")
	}
	id = strings.TrimPrefix(leaf.URIs[0].Path, "/")
	if !strings.HasPrefix(id, IDPrefix+"_") {
		return "", nil, 0, errors.New("the certificate names no node")
	}
	return id, leaf.SerialNumber, expired, nil
}
