package wasm

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

const (
	target     = "0a1b"
	fuelTarget = "fuel.2c3d"
)

func newSharing(t *testing.T, over string) *bench {
	t.Helper()
	b := &bench{T: t, state: t.TempDir(), bin: t.TempDir()}
	fakeBinary(t, b.bin)
	b.mode(fakeMode{Targets: []string{target, fuelTarget}})
	b.open(over)
	b.eventually("the runner's targets", func() bool { return b.caps().CompiledTarget != "" })
	return b
}

// signedBy makes compiled code of a component's as Kild's server does.
func signedBy(key ed25519.PrivateKey, component *functionv1.Artifact, code string) *functionv1.Compiled {
	art := component1(code)
	return &functionv1.Compiled{Digest: art.Digest, Size: art.Size, Target: target, PublicKey: key.Public().(ed25519.PublicKey),
		Signature: ed25519.Sign(key, fmt.Appendf(nil, "kild-wasm-compiled-v1\n%s\n%s\n%s\n%d", component.Digest, target, art.Digest, art.Size))}
}

func component1(code string) *functionv1.Artifact {
	art := component(code)
	art.MediaType = compiledType
	return art
}

func (b *bench) compile(art *functionv1.Artifact, target string) (string, error) {
	st, err := b.c.CompileArtifact(b.Context(), connect.NewRequest(&functionv1.CompileArtifactRequest{Artifact: art, Target: target}))
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()
	var out []byte
	for st.Receive() {
		out = append(out, st.Msg().Chunk...)
	}
	return string(out), st.Err()
}

func TestCompileForOthers(t *testing.T) {
	b := newSharing(t, "")
	if c := b.caps(); c.CompiledTarget != target || c.CompiledFuelTarget != fuelTarget {
		t.Errorf("capabilities %v", c)
	}
	_, err := b.compile(component("x"), target)
	wantErr(t, err, connect.CodeNotFound, "PutArtifact")
	big := strings.Repeat("x", 600<<10)
	for _, code := range []string{"x", big, "bomb"} {
		if err := b.upload(component(code), code); err != nil {
			t.Fatal(err)
		}
	}
	for _, to := range []string{target, fuelTarget} {
		if got, err := b.compile(component(big), to); err != nil || got != big+" for "+to {
			t.Errorf("compiled for %s: %d bytes, %v", to, len(got), err)
		}
	}
	_, err = b.compile(component("x"), "other")
	wantErr(t, err, connect.CodeFailedPrecondition, "another processor")
	_, err = b.compile(component("bomb"), target)
	wantErr(t, err, connect.CodeFailedPrecondition, "out of memory", "compileMemoryBytes")
	_, err = b.compile(component1("x"), target)
	wantErr(t, err, connect.CodeInvalidArgument, "compiled code")
	// Somebody in the runner process put another component in this one's place:
	// its code must not come out as this one's.
	if err := os.WriteFile(b.r.arts.path(component("x").Digest), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.compile(component("x"), target)
	wantErr(t, err, connect.CodeNotFound, "changed")
	if b.r.arts.has(component("x")) {
		t.Error("the changed component is still there")
	}
	if strings.Contains(b.journal(), "leaked") {
		t.Error("the server's variables reached the compiler")
	}

	with := newSharing(t, `{"fuelDefault":1000}`)
	if c := with.caps(); c.CompiledTarget != fuelTarget {
		t.Errorf("every function counts fuel, and the target is %q", c.CompiledTarget)
	}
}

// The runner takes what the server signed, says when it lacks it, and does
// without anything that is not right.
func TestSharedCacheOnRunner(t *testing.T) {
	b := newSharing(t, "")
	_, key, _ := ed25519.GenerateKey(nil)
	m := manifestOf("f", "1", "x")
	c := signedBy(key, m.Artifact, "native x")
	m.Artifact.Compiled = c
	res, err := b.tryDeploy(m)
	if err != nil || !res.MissingArtifact {
		t.Fatalf("deploy without the component: %v, %v", res, err)
	}
	if err := b.upload(component("x"), "x"); err != nil {
		t.Fatal(err)
	}
	if res, err = b.tryDeploy(m); err != nil || !res.MissingCompiled || res.Deployment != nil || b.state1("f") != nil {
		t.Fatalf("deploy without its compiled code: %v, %v; want missing_compiled and no change", res, err)
	}
	if err := b.upload(component1("native x"), "native x"); err != nil {
		t.Fatal(err)
	}
	if res, err = b.tryDeploy(m); err != nil || res.Deployment.GetState() != "running" || !strings.Contains(b.journal(), "shared f") {
		t.Fatalf("deploy with it: %v, %v\n%s", res, err, b.journal())
	}
	b.r.sweep()
	if !slices.Contains(b.stored(), strings.TrimPrefix(c.Digest, "sha256:")) {
		t.Error("the compiled code of a function that runs was swept")
	}

	// Changed on this disk: not used, thrown away, and the function runs.
	m = manifestOf("g", "1", "x")
	m.Artifact.Compiled = c
	if err := os.WriteFile(b.r.arts.path(c.Digest), []byte("nativE x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err = b.tryDeploy(m); err != nil || res.Deployment.GetState() != "running" {
		t.Fatalf("deploy with changed code: %v, %v", res, err)
	}
	if b.r.arts.has(blob(c)) || strings.Contains(b.journal(), "shared g") {
		t.Error("changed code was used or is still there")
	}
	// No signature, or larger than the cache: as if nothing came.
	for id, change := range map[string]func(*functionv1.Compiled){
		"unsigned": func(c *functionv1.Compiled) { c.Signature = nil },
		"no key":   func(c *functionv1.Compiled) { c.PublicKey = nil },
		"digest":   func(c *functionv1.Compiled) { c.Digest = "sha256:../../x" },
		"size":     func(c *functionv1.Compiled) { c.Size = 1 << 60 },
	} {
		m := manifestOf(id, "1", "x")
		m.Artifact.Compiled = signedBy(key, m.Artifact, "native x")
		change(m.Artifact.Compiled)
		if res, err := b.tryDeploy(m); err != nil || res.Deployment.GetState() != "running" || strings.Contains(b.journal(), "shared "+id) {
			t.Errorf("%s: %v, %v", id, res, err)
		}
	}
	if !bytes.Contains(b.log.all, []byte("is not usable")) {
		t.Error("the log does not say why code was ignored")
	}
}

// Kild's server is away and the runner starts again: it loads its functions
// from its own disk, and compiles where the compiled code is gone.
func TestSharedCacheServerDown(t *testing.T) {
	b := newSharing(t, "")
	_, key, _ := ed25519.GenerateKey(nil)
	for _, id := range []string{"kept", "gone"} {
		m := manifestOf(id, "1", id)
		m.Artifact.Compiled = signedBy(key, m.Artifact, "native "+id)
		for _, up := range []struct {
			art  *functionv1.Artifact
			code string
		}{{component(id), id}, {component1("native " + id), "native " + id}} {
			if err := b.upload(up.art, up.code); err != nil {
				t.Fatal(err)
			}
		}
		if res, err := b.tryDeploy(m); err != nil || res.Deployment.GetState() != "running" {
			t.Fatalf("deploy: %v, %v", res, err)
		}
	}
	b.r.close()
	b.r.log.Info("restart")
	if err := os.Remove(b.r.arts.path(component1("native gone").Digest)); err != nil {
		t.Fatal(err)
	}
	before := len(b.journal())
	b.open("")
	for _, id := range []string{"kept", "gone"} {
		b.eventually(id+" runs again", func() bool { return b.state1(id).GetState() == "running" })
	}
	if since := b.journal()[before:]; !strings.Contains(since, "shared kept") || strings.Contains(since, "shared gone") {
		t.Errorf("after the restart:\n%s", since)
	}
}
