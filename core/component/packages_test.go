package component_test

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/plugins/container/fake"
)

// buildHello builds the drop-in test component (testdata/e-hello).
func buildHello(t *testing.T) []byte {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a binary")
	}
	bin := filepath.Join(t.TempDir(), "e-hello")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/lu2000luk/kild/core/component/testdata/e-hello").CombinedOutput(); err != nil {
		t.Fatalf("build e-hello: %v\n%s", err, out)
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// helloBin is the binary's path in the package: Windows builds need their extension.
var helloBin = map[bool]string{true: "bin/e-hello.exe", false: "bin/e-hello"}[runtime.GOOS == "windows"]

func helloManifest() component.PackageManifest {
	m := component.PackageManifest{ID: "e/hello", Kind: "egress", Version: "1.0.0", Publisher: "Tests",
		Contracts: map[string]string{"component": "1", "egress": ">=1.0 <2"}}
	m.Run.Mode = component.ModeProcess
	m.Run.Binaries = map[string]string{component.Platform(): helloBin}
	return m
}

func pack(t *testing.T, m component.PackageManifest, bin []byte, signer *component.MinisignSigner) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := component.Pack(&b, m, []component.PackFile{{Path: helloBin, Data: bin, Mode: 0o755}}, signer); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func drop(t *testing.T, h *component.Host, name string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(h.PackagesDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.PackagesDir(), name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pkgSettings(t *testing.T, over map[string]any) *config.Resolver {
	return fastSettings(t, over)
}

// The exit criterion's first half (docs/15 P3): a package dropped into the
// folder loads, runs, and a crash of it is restarted while the host and the
// other components keep serving.
func TestDropInPackageLoadsAndSurvivesACrash(t *testing.T) {
	bin := buildHello(t)
	signer, err := component.NewMinisignSigner()
	if err != nil {
		t.Fatal(err)
	}
	h, _ := newHost(t, nil, pkgSettings(t, map[string]any{"component.packages.trusted_keys": signer.Key.String()}), "")
	other := create(t, h, cfg("")) // a built-in that must not notice anything

	drop(t, h, "hello-1.0.0.kpkg", pack(t, helloManifest(), bin, signer))
	st := h.LoadPackages(context.Background())
	if len(st) != 1 || st[0].State != component.PackageLoaded {
		t.Fatalf("package not loaded: %+v", st)
	}
	if st[0].Tier != component.TierVerified || st[0].Signer != "trusted" || st[0].KeyID != signer.Key.KeyID() {
		t.Errorf("tier %s signer %q key %s, want verified/trusted/%s", st[0].Tier, st[0].Signer, st[0].KeyID, signer.Key.KeyID())
	}
	info, err := h.Describe(context.Background(), "e/hello")
	if err != nil || info.Tier != component.TierVerified || info.Package == nil || info.Package.File != "hello-1.0.0.kpkg" {
		t.Fatalf("describe: %+v %v", info, err)
	}

	s, err := h.Create(context.Background(), component.CreateRequest{Component: "e/hello", Name: "Hello"})
	if err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "serving", serving)
	if s.Mode != component.ModeProcess || s.PID == 0 {
		t.Errorf("mode %s pid %d", s.Mode, s.PID)
	}
	if err := h.Kill(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	s = waitFor(t, h, s.ID, "restarted after the crash", func(s component.Snapshot) bool { return serving(s) && s.Restarts >= 1 })
	if !strings.Contains(s.LastError, "package hello-1.0.0.kpkg") {
		t.Errorf("crash reason does not say which package: %q", s.LastError)
	}
	if o, _ := h.Get(other.ID); !serving(o) || o.Restarts != 0 {
		t.Errorf("the built-in was disturbed: %+v", o)
	}

	// Removing the file of a package in use is refused; once its instance is gone it goes.
	if err := h.RemovePackage(context.Background(), "hello-1.0.0.kpkg"); err == nil {
		t.Fatal("removed a package that an instance uses")
	}
	if err := h.Delete(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.RemovePackage(context.Background(), "hello-1.0.0.kpkg"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Describe(context.Background(), "e/hello"); err == nil {
		t.Error("e/hello is still registered after its package was removed")
	}
}

func TestDropInPackageRefusals(t *testing.T) {
	bin := buildHello(t)
	signer, _ := component.NewMinisignSigner()
	stranger, _ := component.NewMinisignSigner()
	h, _ := newHost(t, nil, pkgSettings(t, map[string]any{"component.packages.trusted_keys": signer.Key.String()}), "")

	tampered := func() []byte {
		m := helloManifest()
		m.Format = component.PackageFormat
		mb, _ := yaml.Marshal(m)
		sums := component.Sums([]component.PackFile{{Path: component.ManifestFile, Data: mb}, {Path: helloBin, Data: bin}})
		return rawTar(t, map[string][]byte{component.ManifestFile: mb, helloBin: append(bytes.Clone(bin), 0), // changed after signing
			component.SumsFile: sums, component.SumsSigFile: signer.Sign(sums, "x")})
	}
	wrongPlatform := helloManifest()
	wrongPlatform.Run.Binaries = map[string]string{"plan9/mips": helloBin}
	futureContract := helloManifest()
	futureContract.Contracts["egress"] = ">=2"
	builtin := helloManifest()
	builtin.ID = fake.ID
	builtin.Kind = "container"
	builtin.Contracts = map[string]string{"container": "1"}
	escape := helloManifest()
	escape.Run.Binaries = map[string]string{component.Platform(): "../../evil" + filepath.Ext(helloBin)}
	noExt := helloManifest()
	noExt.Run.Binaries["windows/arm64"] = "bin/e-hello-arm64"
	otherID := helloManifest()
	otherID.ID = "e/other"
	python := func(version string) component.PackageManifest {
		m := helloManifest()
		m.Run.Python = version
		return m
	}

	cases := []struct {
		file string
		data []byte
		want string
	}{
		{"unsigned.kpkg", pack(t, helloManifest(), bin, nil), "not signed"},
		{"stranger.kpkg", pack(t, helloManifest(), bin, stranger), "does not trust"},
		{"tampered.kpkg", tampered(), "does not match its SHA256SUMS"},
		{"platform.kpkg", pack(t, wrongPlatform, bin, signer), "no build for this host"},
		{"contract.kpkg", pack(t, futureContract, bin, signer), "needs egress contract >=2"},
		{"builtin.kpkg", pack(t, builtin, bin, signer), "built into Kild"},
		{"escape.kpkg", pack(t, escape, bin, signer), "leaves the package directory"},
		{"otherid.kpkg", pack(t, otherID, bin, signer), "says id e/other but the component reports e/hello"},
		{"noext.kpkg", pack(t, noExt, bin, signer), "Windows builds must end in .exe"},
		{"nopython.kpkg", pack(t, python("3.80"), bin, signer), "Python 3.80"}, // no such Python yet
		{"badpython.kpkg", pack(t, python("3"), bin, signer), `like "3.11"`},
		{"garbage.kpkg", []byte("not a tar at all, just text"), "not a valid package"},
	}
	for _, c := range cases {
		drop(t, h, c.file, c.data)
	}
	got := map[string]component.PackageStatus{}
	for _, p := range h.LoadPackages(context.Background()) {
		got[p.File] = p
	}
	for _, c := range cases {
		p := got[c.file]
		if p.State != component.PackageRejected || !strings.Contains(p.Error, c.want) {
			t.Errorf("%s: state %s error %q, want rejected with %q", c.file, p.State, p.Error, c.want)
		}
	}
	if _, err := h.Describe(context.Background(), "e/hello"); err == nil {
		t.Error("a refused package registered e/hello")
	}
	// Nothing half-unpacked is left behind.
	ents, _ := os.ReadDir(filepath.Join(filepath.Dir(h.PackagesDir()), "packages"))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover %s", e.Name())
		}
	}
}

func TestUnsignedPackageLoadsAsCommunityWhenAllowed(t *testing.T) {
	bin := buildHello(t)
	h, _ := newHost(t, nil, pkgSettings(t, map[string]any{"component.packages.allow_unsigned": true}), "")
	st, err := h.AddPackage(context.Background(), "hello.kpkg", bytes.NewReader(pack(t, helloManifest(), bin, nil)), false)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != component.PackageLoaded || st.Tier != component.TierCommunity {
		t.Fatalf("%+v", st)
	}
	// A second file with the same id is refused, naming the first.
	st2, err := h.AddPackage(context.Background(), "hello-copy.kpkg", bytes.NewReader(pack(t, helloManifest(), bin, nil)), false)
	if err != nil || st2.State != component.PackageRejected || !strings.Contains(st2.Error, "hello.kpkg") {
		t.Fatalf("duplicate: %+v %v", st2, err)
	}
	if _, err := h.AddPackage(context.Background(), "hello.kpkg", bytes.NewReader([]byte("x")), false); err == nil {
		t.Error("an existing file was overwritten without replace")
	}
}

// rawTar writes files into a tar as they are (no sums computed), to build broken packages.
func rawTar(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestMinisignRoundTrip(t *testing.T) {
	s, err := component.NewMinisignSigner()
	if err != nil {
		t.Fatal(err)
	}
	k, err := component.ParseMinisignKey("untrusted comment: minisign public key\n" + s.Key.String() + "\n")
	if err != nil {
		t.Fatal(err)
	}
	sig := s.Sign([]byte("hello"), "trusted")
	if got, tc, err := component.VerifyMinisign([]component.MinisignKey{k}, []byte("hello"), sig); err != nil || tc != "trusted" || got.KeyID() != s.Key.KeyID() {
		t.Fatalf("verify: %v %q", err, tc)
	}
	if _, _, err := component.VerifyMinisign([]component.MinisignKey{k}, []byte("hellO"), sig); err == nil {
		t.Error("a changed message verified")
	}
	forged := bytes.Replace(sig, []byte("trusted comment: trusted"), []byte("trusted comment: forged!"), 1)
	if _, _, err := component.VerifyMinisign([]component.MinisignKey{k}, []byte("hello"), forged); err == nil {
		t.Error("a changed trusted comment verified")
	}
}
