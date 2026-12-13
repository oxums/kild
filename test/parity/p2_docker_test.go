package parity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// c/docker against a fake Docker Engine API on a mutually authenticated TLS
// socket (tcp:// needs client certificates). No real daemon is involved.

type pemPair struct{ cert, key string }

func issue(t *testing.T, tmpl *x509.Certificate, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, pemPair) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	crt, _ := x509.ParseCertificate(der)
	kb, _ := x509.MarshalECPrivateKey(key)
	return crt, key, pemPair{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))}
}

// fakeDocker starts a TLS Docker API fake requiring a client certificate and
// returns its tcp:// endpoint, the CA and a client certificate.
func fakeDocker(t *testing.T) (endpoint string, ca, client pemPair) {
	t.Helper()
	now := time.Now()
	caCrt, caKey, ca := issue(t, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "parity docker CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	_, _, server := issue(t, &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, caCrt, caKey)
	_, _, client = issue(t, &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "kild"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, caCrt, caKey)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.47")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/version"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Version": "27.3.1", "ApiVersion": "1.47", "MinAPIVersion": "1.24", "Os": "linux", "Arch": "amd64",
				"Components": []map[string]any{{"Name": "Engine", "Version": "27.3.1"}}})
		case strings.HasSuffix(r.URL.Path, "/info"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Architecture": "x86_64", "KernelVersion": "6.8.0", "OperatingSystem": "Parity Linux", "OSType": "linux",
				"CgroupVersion": "2", "CgroupDriver": "systemd", "NCPU": 4, "MemTotal": 8 << 30, "MemoryLimit": true, "CpuCfsQuota": true, "PidsLimit": true,
				"Runtimes": map[string]any{"runc": map[string]any{}}, "SecurityOptions": []string{"name=seccomp,profile=builtin"}})
		case strings.HasSuffix(r.URL.Path, "/containers/json"), strings.HasSuffix(r.URL.Path, "/networks"), strings.HasSuffix(r.URL.Path, "/volumes"):
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not faked"}`))
		}
	}))
	pool := x509.NewCertPool()
	pool.AddCert(caCrt)
	cert, err := tls.X509KeyPair([]byte(server.cert), []byte(server.key))
	if err != nil {
		t.Fatal(err)
	}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return "tcp://" + strings.TrimPrefix(srv.URL, "https://"), ca, client
}

func TestDockerBackend(t *testing.T) {
	c := item(t, "docker.backend")
	var cat []struct {
		Info struct{ ID, Kind string } `json:"info"`
	}
	c.ok(t, "GET", "/v1/components/catalog", nil, &cat)
	if !strings.Contains(toJSON(cat), `"c/docker"`) {
		t.Fatal("c/docker is not in the component catalog")
	}
	ep, ca, cl := fakeDocker(t)
	cfg := map[string]any{"apiVersion": "1.41", "endpoint": ep, "tlsCA": ca.cert, "tlsCert": cl.cert, "tlsKey": cl.key}
	id := newComponent(t, c, "c/docker", "parity-docker", cfg)

	var res struct {
		OK      bool
		Message string
	}
	c.ok(t, "POST", "/v1/components/"+id+"/test", map[string]any{"config": cfg}, &res)
	if !res.OK || !strings.Contains(res.Message, "27.3.1") {
		t.Errorf("testing the connection to the daemon: ok %v, %q (want docker 27.3.1)", res.OK, res.Message)
	}
	// A plain TCP socket without client certificates is refused, with the fix.
	c.ok(t, "POST", "/v1/components/"+id+"/test", map[string]any{"config": map[string]any{"apiVersion": "1.41", "endpoint": ep}}, &res)
	if res.OK || !strings.Contains(res.Message, "TLS client certificate") {
		t.Errorf("a tcp:// endpoint without client certificates: ok %v, %q", res.OK, res.Message)
	}
	// Nothing listens: says so.
	c.ok(t, "POST", "/v1/components/"+id+"/test", map[string]any{"config": map[string]any{"apiVersion": "1.41", "endpoint": "tcp://127.0.0.1:1", "tlsCert": cl.cert, "tlsKey": cl.key}}, &res)
	if res.OK || res.Message == "" {
		t.Errorf("an endpoint nothing listens on tested ok %v, %q", res.OK, res.Message)
	}
}
