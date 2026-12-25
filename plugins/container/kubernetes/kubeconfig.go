package kubernetes

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// A kubeconfig is a program's input that can run programs: an exec entry names
// a command, an auth provider is one, and tokenFile, client-key and the like
// read files of the machine that uses it. Kild gets it from a form, so none of
// that is followed. The connection is built by hand from the fields below and
// from nothing else, which also holds for a field a later client-go adds.

const maxKubeconfig = 256 << 10

const tokenFix = "Make a service account with a token of its own and paste a kubeconfig that has the token in it: the guide \"Kubernetes\" has the commands."

var yamlLine = regexp.MustCompile(`line \d+`)

// connection is what a kubeconfig says, checked.
type connection struct {
	rest    *rest.Config
	from    string // what to call it in messages
	expires time.Time
	secrets []string // what must never be in a message
}

// connect reads the kubeconfig setting; empty means the service account of the pod Kild runs in.
func (c Config) connection() (*connection, error) {
	if strings.TrimSpace(c.Kubeconfig) == "" {
		rc, err := rest.InClusterConfig()
		if err != nil {
			return nil, errors.New("no kubeconfig is set, and Kild does not run in a cluster whose service account it could use. " +
				"Paste a kubeconfig in Settings → Components → Kubernetes. To see the one kubectl uses: kubectl config view --raw --minify --flatten")
		}
		out := &connection{rest: rc, from: "the service account Kild runs in"}
		c.tune(rc)
		return out, nil
	}
	out, err := readKubeconfig(c.Kubeconfig, c.Context)
	if err != nil {
		return nil, err
	}
	c.tune(out.rest)
	return out, nil
}

func (c Config) tune(rc *rest.Config) {
	rc.QPS, rc.Burst = float32(c.QPS), c.QPS*2
	rc.UserAgent = "kild"
}

func readKubeconfig(raw, name string) (*connection, error) {
	if len(raw) > maxKubeconfig {
		return nil, fmt.Errorf("the kubeconfig is %d KiB, and %d KiB is the most Kild reads. Paste one cluster only: kubectl config view --raw --minify --flatten", len(raw)>>10, maxKubeconfig>>10)
	}
	doc, err := clientcmd.Load([]byte(raw))
	if err != nil { // the decoder quotes what it could not read, which may be the token
		at := yamlLine.FindString(err.Error())
		if at != "" {
			at = " (" + at + ")"
		}
		return nil, fmt.Errorf("this is not a kubeconfig%s. Paste the whole output of: kubectl config view --raw --minify --flatten", at)
	}
	if name == "" {
		name = doc.CurrentContext
	}
	if name == "" && len(doc.Contexts) == 1 {
		for k := range doc.Contexts {
			name = k
		}
	}
	kc := doc.Contexts[name]
	if kc == nil {
		return nil, fmt.Errorf("the kubeconfig has no context %q. It has: %s. Set Context to one of them", name, strings.Join(keys(doc.Contexts), ", "))
	}
	cl, u := doc.Clusters[kc.Cluster], doc.AuthInfos[kc.AuthInfo]
	if cl == nil || u == nil {
		return nil, fmt.Errorf("the context %q names a cluster or a user the kubeconfig does not have. Paste the whole output of: kubectl config view --raw --minify --flatten", name)
	}
	if err := fence(cl, u); err != nil {
		return nil, err
	}
	srv, err := url.Parse(cl.Server)
	if err != nil || srv.Host == "" {
		return nil, errors.New("the kubeconfig's server is not an address like https://1.2.3.4:6443")
	}
	if srv.Scheme != "https" || srv.User != nil {
		return nil, errors.New("the kubeconfig's server must be an https:// address without a user name in it: anything else would send the cluster's credentials unprotected")
	}
	rc := &rest.Config{Host: cl.Server, TLSClientConfig: rest.TLSClientConfig{ServerName: cl.TLSServerName, CAData: cl.CertificateAuthorityData,
		CertData: u.ClientCertificateData, KeyData: u.ClientKeyData}, BearerToken: u.Token, Username: u.Username, Password: u.Password,
		Impersonate: rest.ImpersonationConfig{UserName: u.Impersonate, UID: u.ImpersonateUID, Groups: u.ImpersonateGroups, Extra: u.ImpersonateUserExtra}}
	out := &connection{rest: rc, from: "the context " + name}
	for _, s := range []string{u.Token, u.Password, string(u.ClientKeyData), base64.StdEncoding.EncodeToString(u.ClientKeyData)} {
		if s != "" {
			out.secrets = append(out.secrets, s)
		}
	}
	if u.Token == "" && u.Password == "" && len(u.ClientKeyData) == 0 {
		return nil, fmt.Errorf("the user of the context %q has no token and no certificate, so the cluster would not know Kild. %s", name, tokenFix)
	}
	if len(u.ClientCertificateData) > 0 {
		if _, err := tls.X509KeyPair(u.ClientCertificateData, u.ClientKeyData); err != nil {
			return nil, errors.New("the kubeconfig's client certificate and key do not belong together. Paste the whole output of: kubectl config view --raw --minify --flatten")
		}
	}
	if len(cl.CertificateAuthorityData) > 0 && !x509.NewCertPool().AppendCertsFromPEM(cl.CertificateAuthorityData) {
		return nil, errors.New("the kubeconfig's certificate-authority-data holds no certificate. Paste the whole output of: kubectl config view --raw --minify --flatten")
	}
	if cl.ProxyURL != "" {
		p, err := url.Parse(cl.ProxyURL)
		if err != nil || !slices.Contains([]string{"http", "https", "socks5"}, p.Scheme) {
			return nil, errors.New("the kubeconfig's proxy-url must be an http://, https:// or socks5:// address")
		}
		if pw, ok := p.User.Password(); ok {
			out.secrets = append(out.secrets, pw)
		}
		rc.Proxy = http.ProxyURL(p)
	}
	out.expires = expiry(u)
	return out, nil
}

// fence refuses what would run a program, read a file of this machine, or trust anybody.
func fence(cl *clientcmdapi.Cluster, u *clientcmdapi.AuthInfo) error {
	switch {
	case u.Exec != nil:
		return fmt.Errorf("the kubeconfig gets its token by running a program (exec: %s), and Kild runs no program a pasted text names: it would run on this server. "+
			"Kubeconfigs of EKS, GKE and AKS do that. %s", clip(u.Exec.Command, 60), tokenFix)
	case u.AuthProvider != nil:
		return fmt.Errorf("the kubeconfig gets its token from an auth provider (%s), which Kild does not run. %s", clip(u.AuthProvider.Name, 60), tokenFix)
	}
	for _, f := range []struct{ field, path string }{{"tokenFile", u.TokenFile}, {"client-certificate", u.ClientCertificate}, {"client-key", u.ClientKey}, {"certificate-authority", cl.CertificateAuthority}} {
		if f.path != "" {
			return fmt.Errorf("the kubeconfig points to a file (%s), and Kild reads no file of this server a pasted text names. "+
				"Paste the output of this command instead, which has the content in it: kubectl config view --raw --minify --flatten", f.field)
		}
	}
	if cl.InsecureSkipTLSVerify {
		return errors.New("the kubeconfig turns certificate checks off (insecure-skip-tls-verify), so anybody between Kild and the cluster could take its credentials. " +
			"Replace that line with certificate-authority-data: the cluster's own certificate, base64. On most clusters it is the ca.crt of: kubectl get configmap kube-root-ca.crt -n default -o yaml")
	}
	return nil
}

// expiry is when the credentials end, zero when they do not say.
func expiry(u *clientcmdapi.AuthInfo) (t time.Time) {
	if parts := strings.Split(u.Token, "."); len(parts) == 3 {
		var claims struct {
			Exp int64 `json:"exp"`
		}
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil && json.Unmarshal(b, &claims) == nil && claims.Exp > 0 {
			t = time.Unix(claims.Exp, 0)
		}
	}
	if b, _ := pem.Decode(u.ClientCertificateData); b != nil && u.Token == "" {
		if cert, err := x509.ParseCertificate(b.Bytes); err == nil {
			t = cert.NotAfter
		}
	}
	return t
}

// clean takes the credentials out of a message. Kubernetes' own errors do not have them; this is for the one that would.
func (c *connection) clean(s string) string {
	for _, x := range c.secrets {
		s = strings.ReplaceAll(s, x, "[hidden]")
	}
	return s
}

func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// inCluster reports whether Kild itself runs in a pod.
func inCluster() bool { return os.Getenv("KUBERNETES_SERVICE_HOST") != "" }
