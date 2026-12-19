package sshgw

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/terminal"
)

type fakeBackend struct {
	known ssh.PublicKey
	base  string
}

var ada = &auth.Principal{User: &domain.User{ID: "usr_ada", Name: "Ada"}}

func (f *fakeBackend) LoginToken(_ context.Context, token, _ string) (*auth.Principal, error) {
	if token == "kild_pat_ok" {
		return ada, nil
	}
	return nil, auth.ErrUnauthenticated
}

func (f *fakeBackend) LoginKey(_ context.Context, key ssh.PublicKey) (*auth.Principal, error) {
	if f.known != nil && ssh.FingerprintSHA256(key) == ssh.FingerprintSHA256(f.known) {
		return ada, nil
	}
	return nil, ErrUnknownKey
}

func (f *fakeBackend) DashboardURL(context.Context) string { return f.base }
func (f *fakeBackend) Resolve(context.Context, *auth.Principal, string) (*Target, error) {
	return nil, errors.New("no such service")
}
func (f *fakeBackend) Workload(context.Context, *Target) (*terminal.Workload, error) {
	return nil, errors.New("no")
}
func (f *fakeBackend) Files(context.Context, *auth.Principal, *Target) (*filebrowser.Target, bool, error) {
	return nil, false, errors.New("no")
}
func (f *fakeBackend) Audit(context.Context, *auth.Principal, *Target, string, map[string]any) {}

func newSigner(t *testing.T) ssh.Signer {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// dial runs one handshake against the gateway and returns the banners the client saw.
func dial(t *testing.T, cfg *config.Resolver, be *fakeBackend, auths ...ssh.AuthMethod) ([]string, error) {
	t.Helper()
	g, err := New(Options{Config: cfg, DataDir: t.TempDir(), Backend: be})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0") // net.Pipe deadlocks: both sides send their version first
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if srv, err := ln.Accept(); err == nil {
			g.serve(ctx, srv)
		}
	}()
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var banners []string
	cc := &ssh.ClientConfig{User: "web.production", Auth: auths, HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		BannerCallback: func(m string) error { mu.Lock(); banners = append(banners, m); mu.Unlock(); return nil }}
	conn, _, _, err := ssh.NewClientConn(cli, "kild", cc)
	if err == nil {
		_ = conn.Close()
	}
	_ = cli.Close()
	<-done
	mu.Lock()
	defer mu.Unlock()
	return banners, err
}

func TestUnknownKeyBanner(t *testing.T) {
	unknown1, unknown2, known := newSigner(t), newSigner(t), newSigner(t)
	newCfg := func(kv map[string]any) *config.Resolver {
		cfg := config.NewResolver(config.NewMemStore(), nil)
		for k, v := range kv {
			if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
				t.Fatal(err)
			}
		}
		return cfg
	}
	be := &fakeBackend{known: known.PublicKey(), base: "https://kild.example.com"}

	// Two unknown keys, then a token as the password: one banner for the first key, and the password still works.
	banners, err := dial(t, newCfg(nil), be, ssh.PublicKeys(unknown1, unknown2), ssh.Password("kild_pat_ok"))
	if err != nil {
		t.Fatalf("token login after the banner: %v", err)
	}
	if len(banners) != 1 {
		t.Fatalf("want one banner per connection, got %d: %q", len(banners), banners)
	}
	b := banners[0]
	for _, want := range []string{ssh.FingerprintSHA256(unknown1.PublicKey()),
		"https://kild.example.com/ssh/authorize?pub=" + base64.RawURLEncoding.EncodeToString(unknown1.PublicKey().Marshal()),
		"connect again", "token as the password"} {
		if !strings.Contains(b, want) {
			t.Errorf("banner lacks %q:\n%s", want, b)
		}
	}

	// A registered key signs in with no banner.
	if banners, err := dial(t, newCfg(nil), be, ssh.PublicKeys(known)); err != nil || len(banners) != 0 {
		t.Fatalf("known key: %v, banners %q", err, banners)
	}

	// Tokens off and no dashboard address: the banner gives the key line instead, the sign-in fails.
	banners, err = dial(t, newCfg(map[string]any{"sshgw.auth.tokens": false}), &fakeBackend{}, ssh.PublicKeys(unknown1))
	if err == nil || len(banners) != 1 {
		t.Fatalf("tokens off: %v, banners %q", err, banners)
	}
	if strings.Contains(banners[0], "password") || !strings.Contains(banners[0], strings.TrimSpace(string(ssh.MarshalAuthorizedKey(unknown1.PublicKey())))) {
		t.Errorf("fallback banner:\n%s", banners[0])
	}

	// Turned off: no banner, plain failure.
	if banners, err := dial(t, newCfg(map[string]any{"sshgw.unknown_key_banner": false}), be, ssh.PublicKeys(unknown1)); err == nil || len(banners) != 0 {
		t.Fatalf("banner off: %v, banners %q", err, banners)
	}
}
