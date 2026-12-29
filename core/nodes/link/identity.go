package link

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Identity is what makes a machine a node: written by `kild agent join`, read
// by the agent. It is one file, so a renewal replaces the key and its
// certificate together or not at all.
type Identity struct {
	NodeID      string    `json:"nodeId"`
	Name        string    `json:"name"`
	Servers     []string  `json:"servers"` // where the server is, in order; Way says which of them are dialled
	Via         string    `json:"via,omitempty"`
	Root        []byte    `json:"root"`        // DER
	Certificate []byte    `json:"certificate"` // DER
	Key         []byte    `json:"key"`         // PKCS #8, never leaves this machine
	JoinedAt    time.Time `json:"joinedAt"`
	// HTTPS_PROXY and NO_PROXY as they were when this machine joined: the agent is a
	// service and does not see that shell. A proxy may hold a password, so it is here.
	Proxy   string `json:"proxy,omitempty"`
	NoProxy string `json:"noProxy,omitempty"`
}

// Way is how this machine connects (ViaTCP, ViaHTTP). One that joined before there
// was a choice goes on with TCP.
func (id *Identity) Way() string { return cmp.Or(id.Via, ViaTCP) }

// IdentityPath is the identity file under an agent's state directory.
func IdentityPath(stateDir string) string { return filepath.Join(stateDir, "node", "identity.json") }

// LoadIdentity reads the identity file; nil without an error when this machine
// is not a node.
func LoadIdentity(path string) (*Identity, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read this machine's node identity: %w (run as root)", err)
	}
	id := &Identity{}
	if err := json.Unmarshal(b, id); err != nil || id.NodeID == "" || len(id.Root) == 0 {
		return nil, fmt.Errorf("the node identity in %s is damaged. Join again with a new command from Settings, Nodes: kild agent join <token> --server <address> --replace", path)
	}
	return id, nil
}

// TempIdentity names the files an identity is written to before it is one.
const TempIdentity = "identity-*"

// Save writes the identity root-only and in one step.
func (id *Identity) Save(path string) error {
	return id.Replace(path, func() error { return nil })
}

// Replace is Save, unless still says no when all is written: another process
// may have deleted or changed the file meanwhile.
// shortcut: a change between that look and the rename, some microseconds, is lost; use a lock file if that ever happens.
func (id *Identity) Replace(path string, still func() error) error {
	b, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, TempIdentity) // 0600
	if err != nil {
		return fmt.Errorf("save this machine's node identity: %w", err)
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		if gone := still(); gone != nil {
			_ = os.Remove(f.Name())
			return gone
		}
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return fmt.Errorf("save this machine's node identity in %s: %w (is the disk full?)", path, err)
	}
	if d, err := os.Open(dir); err == nil { // so the rename survives a power cut; not every system can
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// TLS is the certificate the node shows.
func (id *Identity) TLS() (*tls.Certificate, error) {
	key, err := x509.ParsePKCS8PrivateKey(id.Key)
	if err != nil {
		return nil, fmt.Errorf("read this node's key: %w", err)
	}
	leaf, err := x509.ParseCertificate(id.Certificate)
	if err != nil {
		return nil, fmt.Errorf("read this node's certificate: %w", err)
	}
	return &tls.Certificate{Certificate: [][]byte{id.Certificate}, PrivateKey: key, Leaf: leaf}, nil
}

// NewRequest makes a key and a signing request for it. The request carries no
// name: the server decides who a node is.
func NewRequest() (key, csr []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if key, err = x509.MarshalPKCS8PrivateKey(k); err != nil {
		return nil, nil, err
	}
	csr, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	return key, csr, err
}
